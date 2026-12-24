package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"github.com/josharsh/ownserve/internal/paths"
)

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
	if err := TarDir(src, &buf); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "deployment")
	if err := Untar(&buf, dest); err != nil {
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
		if paths.Exists(filepath.Join(dest, skipped)) {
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
		if err := Untar(&buf, filepath.Join(parent, "apps", "site", "deployments", "d1")); err == nil {
			t.Errorf("%s: expected the upload to be rejected", name)
		}
		if paths.Exists(filepath.Join(parent, ".ssh")) || paths.Exists(filepath.Join(parent, "apps", ".ssh")) {
			t.Errorf("%s: a file was written outside the deployment", name)
		}
	}
}

func project(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
