package daemon

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/josharsh/ownserve/internal/tunnel"
)

func TestRouteDomainPicksTheAppByHost(t *testing.T) {
	d := &daemon{apps: map[string]*App{}}
	for _, a := range []*App{
		{Name: "shop", Public: tunnel.Public{Via: "domain", Host: "shop.example.com"}},
		{Name: "blog", Public: tunnel.Public{Via: "domain", Host: "example.com"}},
		{Name: "private", Public: tunnel.Public{Via: "tailscale"}},
	} {
		name := a.Name
		var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "page of "+name) })
		a.handler.Store(&h)
		d.apps[name] = a
	}
	for _, c := range []struct {
		host, path string
		code       int
		body       string
	}{
		{"shop.example.com", "/", 200, "page of shop"},
		{"Example.com:443", "/about", 200, "page of blog"},
		{"shop.example.com", checkPath, 200, "shop"},
		{"private.example.com", "/", 404, "Nothing is deployed"},
		{"", "/", 404, "Nothing is deployed"},
	} {
		req := httptest.NewRequest("GET", c.path, nil)
		req.Host = c.host
		rec := httptest.NewRecorder()
		d.route("domain", rec, req)
		if rec.Code != c.code || !strings.HasPrefix(rec.Body.String(), c.body) {
			t.Errorf("%s%s: got %d %q, want %d %q", c.host, c.path, rec.Code, rec.Body.String(), c.code, c.body)
		}
	}
}
