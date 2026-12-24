package runner

import (
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/josharsh/ownserve/internal/paths"
)

// StaticHandler serves a built site: exact files, /about -> about.html,
// then the site's 404.html if it has one, otherwise index.html for route-like
// paths so single-page apps can do their own routing.
func StaticHandler(root string) http.Handler {
	files := http.FileServer(http.Dir(root))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := path.Clean("/" + r.URL.Path)
		for _, seg := range strings.Split(p, "/") {
			if strings.HasPrefix(seg, ".") {
				http.NotFound(w, r)
				return
			}
		}
		full := filepath.Join(root, filepath.FromSlash(p))
		if st, err := os.Stat(full); err == nil && (!st.IsDir() || paths.Exists(filepath.Join(full, "index.html"))) {
			files.ServeHTTP(w, r)
			return
		}
		if p != "/" && paths.Exists(full+".html") {
			http.ServeFile(w, r, full+".html")
			return
		}
		if body, err := os.ReadFile(filepath.Join(root, "404.html")); err == nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			w.Write(body)
			return
		}
		if path.Ext(p) == "" {
			http.ServeFile(w, r, filepath.Join(root, "index.html"))
			return
		}
		http.NotFound(w, r)
	})
}

// ProxyTo dials "localhost" rather than 127.0.0.1 because Node may bind IPv6 only.
func ProxyTo(port int) http.Handler {
	return httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: fmt.Sprintf("localhost:%d", port)})
}
