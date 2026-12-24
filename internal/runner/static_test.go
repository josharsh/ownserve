package runner

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func get(t *testing.T, root, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	StaticHandler(root).ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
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
