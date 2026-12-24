package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

var home = func() string {
	// No home directory is fine for `ownserve relay run` under systemd, which never uses it.
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".ownserve")
}()

func sockPath() string          { return filepath.Join(home, "ownserve.sock") }
func statePath() string         { return filepath.Join(home, "state.json") }
func appDir(name string) string { return filepath.Join(home, "apps", name) }

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
var validHost = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)

// App is one deployed project. Exported fields are persisted to state.json.
//
// Traffic path: tunnel program -> 127.0.0.1:ProxyPort (stable for the app's life)
// -> handler (swapped atomically on each deploy) -> static files or the app process.
type App struct {
	Name       string `json:"name"`
	ProxyPort  int    `json:"proxyPort"`
	Deployment string `json:"deployment"`
	Plan       Plan   `json:"plan"`
	StaticDir  string `json:"staticDir,omitempty"`
	Public

	handler atomic.Pointer[http.Handler]
	proc    *proc
	tunnel  *tunnel
	front   *http.Server
}

type daemon struct {
	mu        sync.Mutex // guards apps, logs, awake and every App's fields
	deploying sync.Mutex // one deploy or removal at a time
	apps      map[string]*App
	logs      map[string]*os.File
	awake     *exec.Cmd
	edge      *tunnel // shared by every app on the user's domain, nil when there are none
	edgeFront *http.Server

	relay      *relayClient // connection to the user's own server, nil when no app uses it
	relayFront *http.Server
	certs      *autocert.Manager
}

type deployResult struct {
	URL       string `json:"url,omitempty"`
	Local     string `json:"local,omitempty"`
	Framework string `json:"framework,omitempty"`
	Problem   string `json:"problem,omitempty"` // running locally, but the tunnel failed
	Error     string `json:"error,omitempty"`
}

type appInfo struct {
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

func runDaemon() error {
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	if daemonAlive() {
		return errors.New("daemon is already running")
	}
	os.Remove(sockPath())
	ln, err := net.Listen("unix", sockPath())
	if err != nil {
		return err
	}
	os.Chmod(sockPath(), 0o600)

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
			a.proc.stop()
		}
		a.tunnel.stop()
	}
	if d.edge != nil {
		d.edge.stop()
	}
	if d.awake != nil {
		d.awake.Process.Kill()
	}
	os.Remove(sockPath())
	os.Exit(0)
}

func (d *daemon) logFile(name string) *os.File {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f := d.logs[name]; f != nil {
		return f
	}
	os.MkdirAll(appDir(name), 0o755)
	f, err := os.OpenFile(filepath.Join(appDir(name), "log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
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
	os.WriteFile(statePath(), raw, 0o644)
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

// launch starts serving one deployment: a file handler for static sites,
// or a supervised process plus a proxy to it for server apps.
func launch(dir string, plan Plan, staticDir string, logw io.Writer) (http.Handler, *proc, error) {
	if plan.Start == "" {
		return staticHandler(filepath.Join(dir, staticDir)), nil, nil
	}
	port, err := freePort()
	if err != nil {
		return nil, nil, err
	}
	return proxyTo(port), startProc(dir, plan.Start, port, logw), nil
}

// openFront gives an app its stable local port and its public tunnel.
func (d *daemon) openFront(a *App, logw io.Writer) error {
	// ProxyPort is 0 on a first deploy, which asks the OS for any free port.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", a.ProxyPort))
	if err != nil {
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return err
		}
	}
	a.ProxyPort = ln.Addr().(*net.TCPAddr).Port
	a.front = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*a.handler.Load()).ServeHTTP(w, r)
	})}
	go a.front.Serve(ln)
	a.tunnel = d.openPublic(a, logw)
	return nil
}

func (d *daemon) openPublic(a *App, logw io.Writer) *tunnel {
	switch a.Via {
	case "domain":
		return d.watchDomain(a.Name, a.Host)
	case "relay":
		return d.watchRelay(a.Host)
	}
	return startTunnel(a.Public, a.ProxyPort, logw)
}

func (d *daemon) restore() {
	raw, err := os.ReadFile(statePath())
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
		dir := filepath.Join(appDir(a.Name), "deployments", a.Deployment)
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

func (d *daemon) handleDeploy(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !validName.MatchString(name) {
		http.Error(w, "invalid app name: use lowercase letters, digits and dashes", http.StatusBadRequest)
		return
	}
	d.deploying.Lock()
	defer d.deploying.Unlock()

	// Everything about the tunnel is settled before the build, so a bad choice fails fast.
	pub, isNew, err := d.pickTunnel(name, r.URL.Query().Get("via"), r.URL.Query().Get("domain"))
	if err == nil && isNew && pub.Via == "domain" {
		c, _ := loadConnection()
		err = addRecord(c.TunnelID, pub.Host)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusFailedDependency)
		return
	}

	// The random suffix keeps two deploys in the same second from sharing a directory.
	id := fmt.Sprintf("%s-%04x", time.Now().UTC().Format("20060102-150405"), rand.Intn(1<<16))
	dir := filepath.Join(appDir(name), "deployments", id)
	if err := untar(r.Body, dir); err != nil {
		os.RemoveAll(dir)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	logw := d.logFile(name)
	fmt.Fprintf(logw, "[ownserve] deployment %s\n", id)
	res, err := d.deploy(name, id, dir, pub, io.MultiWriter(flushWriter{w}, logw), logw)
	if err != nil {
		os.RemoveAll(dir)
		fmt.Fprintf(logw, "[ownserve] deployment %s failed: %v\n", id, err)
		res = deployResult{Error: err.Error()}
	}
	// The last line of the stream is the machine-readable result.
	raw, _ := json.Marshal(res)
	fmt.Fprintf(w, "@ownserve %s\n", raw)
}

// pickTunnel settles how an app is reached: the flags, else what it already uses, else
// the connected domain, else a free Cloudflare URL. An address without --via goes
// through Cloudflare if a domain is connected there, else through the user's relay.
// isNew is false if nothing changes.
func (d *daemon) pickTunnel(name, via, address string) (pub Public, isNew bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	app := d.apps[name]
	conn, connected := loadConnection()
	_, hasRelay := loadRelay()
	if via == "" {
		switch {
		case address != "" && hasRelay && (!connected || (app != nil && app.Via == "relay")):
			via = "relay"
		case address != "":
			via = "domain"
		case app != nil:
			via = app.Via
		case connected:
			via = "domain"
		default:
			via = "cloudflare"
		}
	}
	install, ok := tunnelInstall[via]
	if !ok {
		return pub, false, fmt.Errorf("unknown --via %q: use domain, relay, cloudflare, tailscale or ngrok", via)
	}
	if address != "" && via != "domain" && via != "relay" {
		return pub, false, fmt.Errorf("--domain can't be combined with --via %s", via)
	}
	if via == "domain" && !connected {
		return pub, false, errors.New("no domain is set up. With your own server: ownserve relay setup root@your-server-ip. With Cloudflare: ownserve connect yourdomain.com")
	}
	if via == "relay" && !hasRelay {
		return pub, false, errors.New("no relay is set up — run: ownserve relay setup root@your-server-ip")
	}
	if install != "" { // the relay needs no extra program
		if _, err := exec.LookPath(tunnelCommand(Public{Via: via}, 0).Args[0]); err != nil {
			return pub, false, errors.New(install)
		}
	}
	if app != nil && app.Via == via && address == "" {
		return app.Public, false, nil
	}

	pub.Via = via
	switch via {
	case "domain", "relay":
		if via == "relay" {
			pub.Host = strings.ToLower(address)
			if !validHost.MatchString(pub.Host) {
				return pub, false, errors.New("choose the app's address on your domain: ownserve deploy --domain app.yourdomain.com")
			}
		} else {
			if address == "" {
				address = name + "." + conn.Domain
			}
			if pub.Host, err = hostFor(address, conn.Domain); err != nil {
				return pub, false, err
			}
		}
		for _, a := range d.apps {
			if a.Name != name && a.Host == pub.Host {
				return pub, false, fmt.Errorf("%s is already used by %s", pub.Host, a.Name)
			}
		}
	case "tailscale":
		taken := map[int]bool{}
		for _, a := range d.apps {
			taken[a.FunnelPort] = true
		}
		if pub.FunnelPort, err = freeFunnelPort(taken); err != nil {
			return pub, false, err
		}
	}
	return pub, app == nil || app.Public != pub, nil
}

// deploy builds the uploaded source, starts it next to the live deployment, and
// only then switches traffic over. A failed deploy leaves the old one serving.
func (d *daemon) deploy(name, id, dir string, pub Public, out io.Writer, logw io.Writer) (deployResult, error) {
	plan, err := Detect(dir)
	if err != nil {
		return deployResult{}, err
	}
	fmt.Fprintf(out, "Detected %s\n", plan.Framework)
	for _, step := range []string{plan.Install, plan.Build} {
		if step == "" {
			continue
		}
		fmt.Fprintf(out, "$ %s\n", step)
		cmd := exec.Command("sh", "-c", step)
		cmd.Dir = dir
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Run(); err != nil {
			return deployResult{}, fmt.Errorf("`%s` failed (%v)", step, err)
		}
	}

	staticDir := ""
	if plan.Start == "" {
		for _, c := range plan.StaticDirs {
			if exists(filepath.Join(dir, c, "index.html")) {
				staticDir = c
				break
			}
		}
		if staticDir == "" {
			return deployResult{}, fmt.Errorf("build finished but no index.html was found in any of %v", plan.StaticDirs)
		}
	}

	handler, p, err := launch(dir, plan, staticDir, logw)
	if err != nil {
		return deployResult{}, err
	}
	if p != nil {
		fmt.Fprintf(out, "$ %s\n", plan.Start)
		if !waitPort(p.port, 60*time.Second) {
			p.stop()
			return deployResult{}, fmt.Errorf("the app did not start listening on $PORT within 60s — check `ownserve logs %s`", name)
		}
	}

	d.mu.Lock()
	app := d.apps[name]
	if app == nil {
		app = &App{Name: name, Public: pub}
		app.handler.Store(&handler)
		if err := d.openFront(app, logw); err != nil {
			d.mu.Unlock()
			if p != nil {
				p.stop()
			}
			return deployResult{}, err
		}
		d.apps[name] = app
	} else if app.Public != pub {
		app.tunnel.stop()
		app.Public = pub
		app.tunnel = d.openPublic(app, logw)
	}
	if err := d.syncEdge(); err != nil {
		fmt.Fprintln(out, "could not start the domain tunnel:", err)
	}
	d.syncRelay()
	old := app.proc
	app.handler.Store(&handler)
	app.proc, app.Deployment, app.Plan, app.StaticDir = p, id, plan, staticDir
	d.save()
	d.syncAwake()
	t, port := app.tunnel, app.ProxyPort
	d.mu.Unlock()

	if old != nil {
		old.stop()
	}
	if entries, err := os.ReadDir(filepath.Dir(dir)); err == nil {
		for _, e := range entries {
			if e.Name() != id {
				os.RemoveAll(filepath.Join(filepath.Dir(dir), e.Name()))
			}
		}
	}

	res := deployResult{Local: fmt.Sprintf("http://localhost:%d", port), Framework: plan.Framework}
	if u, _ := t.status(); u == "" {
		msg := "Waiting for the public URL to go live..."
		if pub.Via == "cloudflare" {
			msg = "Waiting for the public URL to go live (free Cloudflare tunnels take 1 to 4 minutes)..."
		}
		if r, _ := loadRelay(); pub.Via == "relay" && !pointsTo(pub.Host, r.Address) {
			msg = "To put it online, " + recordHelp(pub.Host, r.Address) + "\nWaiting up to 5 minutes for the record..."
		}
		fmt.Fprintln(out, msg)
	}
	for deadline := time.Now().Add(6 * time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if res.URL, res.Problem = t.status(); res.URL != "" || res.Problem != "" {
			break
		}
	}
	return res, nil
}

func (d *daemon) handleApps(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	infos := make([]appInfo, 0, len(d.apps))
	for _, a := range d.apps {
		status := "running"
		if a.proc != nil && !portOpen(a.proc.port) {
			status = "down (restarting)"
		}
		publicURL, problem := a.tunnel.status()
		infos = append(infos, appInfo{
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
		a.proc.stop()
	}
	a.tunnel.stop()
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
	os.RemoveAll(appDir(name))
}

func (d *daemon) handleLogs(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !validName.MatchString(name) {
		http.Error(w, "invalid app name", http.StatusBadRequest)
		return
	}
	f, err := os.Open(filepath.Join(appDir(name), "log"))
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
