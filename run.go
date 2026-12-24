package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---- source upload ----

var skipDirs = map[string]bool{"node_modules": true, ".git": true, ".next": true}

// tarDir streams dir as a .tar.gz. Symlinks and other special files are left out.
func tarDir(dir string, w io.Writer) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			if skipDirs[e.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !e.Type().IsRegular() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if err := tw.WriteHeader(&tar.Header{
			Name: filepath.ToSlash(rel),
			Mode: int64(info.Mode().Perm()),
			Size: info.Size(),
		}); err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func untar(r io.Reader, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("upload is not a gzip archive: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		// IsLocal rejects absolute paths and anything that climbs out with "..".
		if !filepath.IsLocal(hdr.Name) {
			return fmt.Errorf("upload contains a path outside the project: %s", hdr.Name)
		}
		target := filepath.Join(dest, hdr.Name)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)|0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		f.Close()
		if err != nil {
			return err
		}
	}
}

// ---- serving ----

// staticHandler serves a built site: exact files, /about -> about.html,
// then the site's 404.html if it has one, otherwise index.html for route-like
// paths so single-page apps can do their own routing.
func staticHandler(root string) http.Handler {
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
		if st, err := os.Stat(full); err == nil && (!st.IsDir() || exists(filepath.Join(full, "index.html"))) {
			files.ServeHTTP(w, r)
			return
		}
		if p != "/" && exists(full+".html") {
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

// proxyTo dials "localhost" rather than 127.0.0.1 because Node may bind IPv6 only.
func proxyTo(port int) http.Handler {
	return httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: fmt.Sprintf("localhost:%d", port)})
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func portOpen(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", port), 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func waitPort(port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if portOpen(port) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

// ---- supervised app process ----

type proc struct {
	port    int
	mu      sync.Mutex
	cmd     *exec.Cmd
	stopped bool
}

// startProc runs command with $PORT set and restarts it whenever it exits, until stop().
func startProc(dir, command string, port int, logw io.Writer) *proc {
	p := &proc{port: port}
	go func() {
		for {
			cmd := exec.Command("sh", "-c", command)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), fmt.Sprintf("PORT=%d", port), "NODE_ENV=production")
			cmd.Stdout, cmd.Stderr = logw, logw
			// Own process group, so stop() can kill npm *and* the node child it spawned.
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

			p.mu.Lock()
			if p.stopped {
				p.mu.Unlock()
				return
			}
			err := cmd.Start()
			p.cmd = cmd
			p.mu.Unlock()
			if err == nil {
				err = cmd.Wait()
			}

			p.mu.Lock()
			stopped := p.stopped
			p.mu.Unlock()
			if stopped {
				return
			}
			fmt.Fprintf(logw, "[ownserve] process exited (%v), restarting in 2s\n", err)
			time.Sleep(2 * time.Second)
		}
	}()
	return p
}

func (p *proc) stop() {
	p.mu.Lock()
	p.stopped = true
	cmd := p.cmd
	p.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	pgid := cmd.Process.Pid
	syscall.Kill(-pgid, syscall.SIGTERM) // negative pid = the whole process group
	time.AfterFunc(5*time.Second, func() { syscall.Kill(-pgid, syscall.SIGKILL) })
}
