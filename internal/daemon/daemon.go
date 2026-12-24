// Package daemon is the long-running process that owns the deployed apps: it builds
// each deployment, runs it, swaps traffic to it and keeps its public address alive.
package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/josharsh/ownserve/internal/detect"
	"github.com/josharsh/ownserve/internal/paths"
	"github.com/josharsh/ownserve/internal/relay"
	"github.com/josharsh/ownserve/internal/runner"
	"github.com/josharsh/ownserve/internal/tunnel"
	"golang.org/x/crypto/acme/autocert"
)

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

var validHost = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)

// App is one deployed project. Exported fields are persisted to state.json.
//
// Traffic path: tunnel program -> 127.0.0.1:ProxyPort (stable for the app's life)
// -> handler (swapped atomically on each deploy) -> static files or the app process.
type App struct {
	Name       string      `json:"name"`
	ProxyPort  int         `json:"proxyPort"`
	Deployment string      `json:"deployment"`
	Plan       detect.Plan `json:"plan"`
	StaticDir  string      `json:"staticDir,omitempty"`
	tunnel.Public

	handler atomic.Pointer[http.Handler]
	proc    *runner.Proc
	tunnel  link
	front   *http.Server
}

type daemon struct {
	mu        sync.Mutex // guards apps, logs, awake and every App's fields
	deploying sync.Mutex // one deploy or removal at a time
	apps      map[string]*App
	logs      map[string]*os.File
	awake     *exec.Cmd
	edge      *tunnel.Tunnel // shared by every app on the user's domain, nil when there are none
	edgeFront *http.Server

	relay      *relay.Client // connection to the user's own server, nil when no app uses it
	relayFront *http.Server
	certs      *autocert.Manager
}

type DeployResult struct {
	URL       string `json:"url,omitempty"`
	Local     string `json:"local,omitempty"`
	Framework string `json:"framework,omitempty"`
	Problem   string `json:"problem,omitempty"` // running locally, but the tunnel failed
	Error     string `json:"error,omitempty"`
}

type AppInfo struct {
	Name      string `json:"name"`
	Framework string `json:"framework"`
	Status    string `json:"status"`
	Via       string `json:"via"`
	URL       string `json:"url"`
	Problem   string `json:"problem"`
	Local     string `json:"local"`
}

// flushWriter pushes each chunk of build output to the CLI immediately, and never
// reports an error so a disconnected CLI can't stall or kill the build.
type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	f.w.Write(p)
	f.w.(http.Flusher).Flush()
	return len(p), nil
}

func Run() error {
	if err := os.MkdirAll(paths.Home, 0o755); err != nil {
		return err
	}
	if Alive() {
		return errors.New("daemon is already running")
	}
	os.Remove(paths.SockPath())
	ln, err := net.Listen("unix", paths.SockPath())
	if err != nil {
		return err
	}
	os.Chmod(paths.SockPath(), 0o600)

	d := &daemon{apps: map[string]*App{}, logs: map[string]*os.File{}}
	d.restore()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		d.shutdown()
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/deploy", d.handleDeploy)
	mux.HandleFunc("/apps", d.handleApps)
	mux.HandleFunc("/rm", d.handleRm)
	mux.HandleFunc("/logs", d.handleLogs)
	mux.HandleFunc("/stop", func(w http.ResponseWriter, r *http.Request) {
		go d.shutdown()
	})
	return http.Serve(ln, mux)
}

func (d *daemon) shutdown() {
	d.mu.Lock()
	for _, a := range d.apps {
		if a.proc != nil {
			a.proc.Stop()
		}
		a.tunnel.Stop()
	}
	if d.edge != nil {
		d.edge.Stop()
	}
	if d.awake != nil {
		d.awake.Process.Kill()
	}
	os.Remove(paths.SockPath())
	os.Exit(0)
}

func (d *daemon) logFile(name string) *os.File {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f := d.logs[name]; f != nil {
		return f
	}
	os.MkdirAll(paths.AppDir(name), 0o755)
	f, err := os.OpenFile(filepath.Join(paths.AppDir(name), "log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		panic(err) // ~/.ownserve is not writable; nothing can work
	}
	d.logs[name] = f
	return f
}

// save and syncAwake are called with d.mu held.
func (d *daemon) save() {
	apps := make([]*App, 0, len(d.apps))
	for _, a := range d.apps {
		apps = append(apps, a)
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
	raw, _ := json.MarshalIndent(apps, "", "  ")
	os.WriteFile(paths.StatePath(), raw, 0o644)
}

// syncAwake keeps a Mac from idle-sleeping while it is hosting something.
// (A closed lid still sleeps the machine; that needs `pmset disablesleep`.)
func (d *daemon) syncAwake() {
	if runtime.GOOS != "darwin" {
		return
	}
	if len(d.apps) > 0 && d.awake == nil {
		cmd := exec.Command("caffeinate", "-is", "-w", strconv.Itoa(os.Getpid()))
		if cmd.Start() == nil {
			d.awake = cmd
		}
	}
	if len(d.apps) == 0 && d.awake != nil {
		d.awake.Process.Kill()
		d.awake.Wait()
		d.awake = nil
	}
}

func (d *daemon) restore() {
	raw, err := os.ReadFile(paths.StatePath())
	if err != nil {
		return
	}
	var apps []*App
	if err := json.Unmarshal(raw, &apps); err != nil {
		fmt.Fprintln(os.Stderr, "state.json is corrupt, starting with no apps:", err)
		return
	}
	for _, a := range apps {
		if a.Via == "" { // saved before --via existed
			a.Via = "cloudflare"
		}
		logw := d.logFile(a.Name)
		dir := filepath.Join(paths.AppDir(a.Name), "deployments", a.Deployment)
		h, p, err := launch(dir, a.Plan, a.StaticDir, logw)
		if err == nil {
			a.handler.Store(&h)
			a.proc = p
			err = d.openFront(a, logw)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "could not restore %s: %v\n", a.Name, err)
			continue
		}
		d.apps[a.Name] = a
	}
	d.mu.Lock()
	d.save()
	d.syncAwake()
	if err := d.syncEdge(); err != nil {
		fmt.Fprintln(os.Stderr, "could not start the domain tunnel:", err)
	}
	d.syncRelay()
	d.mu.Unlock()
}

func (d *daemon) handleApps(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	infos := make([]AppInfo, 0, len(d.apps))
	for _, a := range d.apps {
		status := "running"
		if a.proc != nil && !runner.PortOpen(a.proc.Port) {
			status = "down (restarting)"
		}
		publicURL, problem := a.tunnel.Status()
		infos = append(infos, AppInfo{
			Name:      a.Name,
			Framework: a.Plan.Framework,
			Status:    status,
			Via:       a.Via,
			URL:       publicURL,
			Problem:   problem,
			Local:     fmt.Sprintf("http://localhost:%d", a.ProxyPort),
		})
	}
	d.mu.Unlock()
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	json.NewEncoder(w).Encode(infos)
}

func (d *daemon) handleRm(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	d.deploying.Lock()
	defer d.deploying.Unlock()
	d.mu.Lock()
	a := d.apps[name]
	if a == nil {
		d.mu.Unlock()
		http.Error(w, "no app named "+name, http.StatusNotFound)
		return
	}
	if a.proc != nil {
		a.proc.Stop()
	}
	a.tunnel.Stop()
	a.front.Close()
	if f := d.logs[name]; f != nil {
		f.Close()
		delete(d.logs, name)
	}
	delete(d.apps, name)
	d.syncEdge()
	d.syncRelay()
	d.save()
	d.syncAwake()
	d.mu.Unlock()
	os.RemoveAll(paths.AppDir(name))
}

func (d *daemon) handleLogs(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !validName.MatchString(name) {
		http.Error(w, "invalid app name", http.StatusBadRequest)
		return
	}
	f, err := os.Open(filepath.Join(paths.AppDir(name), "log"))
	if err != nil {
		http.Error(w, "no logs for "+name, http.StatusNotFound)
		return
	}
	defer f.Close()

	// Start from the last ~16 KB, at a line boundary.
	const tail = 16 << 10
	if st, _ := f.Stat(); st != nil && st.Size() > tail {
		start := st.Size() - tail
		f.Seek(start, io.SeekStart)
		partial, _ := bufio.NewReader(f).ReadString('\n')
		f.Seek(start+int64(len(partial)), io.SeekStart)
	}
	io.Copy(w, f)
	w.(http.Flusher).Flush()
	if r.URL.Query().Get("follow") == "" {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
			// The file offset stays at the old end, so this copies only what was appended.
			if n, _ := io.Copy(w, f); n > 0 {
				w.(http.Flusher).Flush()
			}
		}
	}
}

// link is the public side of an app: a tunnel program, or a watch on an address that
// the daemon serves itself.
type link interface {
	Status() (publicURL, problem string)
	Stop()
}

// watch is a link whose state the daemon works out by checking the address.
type watch struct {
	mu      sync.Mutex
	url     string // empty until visitors can reach the address
	problem string
	stopped bool
}

func (w *watch) Status() (publicURL, problem string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.url, w.problem
}

func (w *watch) Stop() {
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
}
