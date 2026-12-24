package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func get(t *testing.T, root, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	staticHandler(root).ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Code, rec.Body.String()
}

func TestStaticHandlerSinglePageApp(t *testing.T) {
	root := project(t, map[string]string{
		"index.html":      "APP SHELL",
		"about.html":      "ABOUT PAGE",
		"blog/index.html": "BLOG INDEX",
		"assets/app.js":   "console.log(1)",
		"uploads/a.txt":   "no index here",
		".env":            "STRIPE_SECRET=sk_live_123",
	})
	cases := []struct {
		path string
		code int
		body string
	}{
		{"/", 200, "APP SHELL"},
		{"/about", 200, "ABOUT PAGE"},
		{"/blog/", 200, "BLOG INDEX"},
		{"/assets/app.js", 200, "console.log(1)"},
		{"/dashboard/settings", 200, "APP SHELL"}, // client-side route falls back to the shell
		{"/assets/missing.js", 404, ""},           // a missing asset must not return HTML
		{"/.env", 404, ""},
		{"/assets/../.env", 404, ""},
	}
	for _, c := range cases {
		code, body := get(t, root, c.path)
		if code != c.code {
			t.Errorf("%s: status %d, want %d", c.path, code, c.code)
		}
		if c.body != "" && body != c.body {
			t.Errorf("%s: body %q, want %q", c.path, body, c.body)
		}
		if strings.Contains(body, "sk_live") {
			t.Errorf("%s leaked the .env file", c.path)
		}
	}
	// A folder without index.html must not turn into a file listing.
	if _, body := get(t, root, "/uploads/"); strings.Contains(body, "a.txt") {
		t.Errorf("/uploads/ exposed a directory listing: %q", body)
	}
}

func TestStaticHandlerUsesSites404Page(t *testing.T) {
	root := project(t, map[string]string{"index.html": "HOME", "404.html": "CUSTOM NOT FOUND"})
	code, body := get(t, root, "/pricing")
	if code != 404 || body != "CUSTOM NOT FOUND" {
		t.Errorf("got %d %q, want 404 with the site's own page", code, body)
	}
	if code, body := get(t, root, "/"); code != 200 || body != "HOME" {
		t.Errorf("/ got %d %q", code, body)
	}
}

func TestTarRoundTripSkipsDependencies(t *testing.T) {
	src := project(t, map[string]string{
		"package.json":                `{"name":"shop"}`,
		"src/pages/index.tsx":         "export default () => <main/>",
		"node_modules/react/index.js": "module.exports = {}",
		".git/HEAD":                   "ref: refs/heads/main",
		".next/BUILD_ID":              "abc123",
		".env":                        "DATABASE_URL=postgres://localhost/shop",
	})
	var buf bytes.Buffer
	if err := tarDir(src, &buf); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "deployment")
	if err := untar(&buf, dest); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"package.json":        `{"name":"shop"}`,
		"src/pages/index.tsx": "export default () => <main/>",
		".env":                "DATABASE_URL=postgres://localhost/shop",
	} {
		got, err := os.ReadFile(filepath.Join(dest, file))
		if err != nil || string(got) != want {
			t.Errorf("%s: got %q (%v), want %q", file, got, err, want)
		}
	}
	for _, skipped := range []string{"node_modules", ".git", ".next"} {
		if exists(filepath.Join(dest, skipped)) {
			t.Errorf("%s should not have been uploaded", skipped)
		}
	}
}

func TestUntarRejectsPathsOutsideTheDeployment(t *testing.T) {
	for _, name := range []string{"../../.ssh/authorized_keys", "/etc/cron.d/job"} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 4})
		tw.Write([]byte("evil"))
		tw.Close()
		gz.Close()

		parent := t.TempDir()
		if err := untar(&buf, filepath.Join(parent, "apps", "site", "deployments", "d1")); err == nil {
			t.Errorf("%s: expected the upload to be rejected", name)
		}
		if exists(filepath.Join(parent, ".ssh")) || exists(filepath.Join(parent, "apps", ".ssh")) {
			t.Errorf("%s: a file was written outside the deployment", name)
		}
	}
}
