package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/josharsh/ownserve/internal/cloudflare"
	"github.com/josharsh/ownserve/internal/detect"
	"github.com/josharsh/ownserve/internal/dns"
	"github.com/josharsh/ownserve/internal/paths"
	"github.com/josharsh/ownserve/internal/relay"
	"github.com/josharsh/ownserve/internal/runner"
	"github.com/josharsh/ownserve/internal/tunnel"
)

// launch starts serving one deployment: a file handler for static sites,
// or a supervised process plus a proxy to it for server apps.
func launch(dir string, plan detect.Plan, staticDir string, logw io.Writer) (http.Handler, *runner.Proc, error) {
	if plan.Start == "" {
		return runner.StaticHandler(filepath.Join(dir, staticDir)), nil, nil
	}
	port, err := runner.FreePort()
	if err != nil {
		return nil, nil, err
	}
	return runner.ProxyTo(port), runner.StartProc(dir, plan.Start, port, logw), nil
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

func (d *daemon) openPublic(a *App, logw io.Writer) link {
	switch a.Via {
	case "domain":
		return d.watchDomain(a.Name, a.Host)
	case "relay":
		return d.watchRelay(a.Host)
	}
	return tunnel.Start(a.Public, a.ProxyPort, logw)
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
		c, _ := cloudflare.LoadConnection()
		err = cloudflare.AddRecord(c.TunnelID, pub.Host)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusFailedDependency)
		return
	}

	// The random suffix keeps two deploys in the same second from sharing a directory.
	id := fmt.Sprintf("%s-%04x", time.Now().UTC().Format("20060102-150405"), rand.Intn(1<<16))
	dir := filepath.Join(paths.AppDir(name), "deployments", id)
	if err := runner.Untar(r.Body, dir); err != nil {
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
		res = DeployResult{Error: err.Error()}
	}
	// The last line of the stream is the machine-readable result.
	raw, _ := json.Marshal(res)
	fmt.Fprintf(w, "@ownserve %s\n", raw)
}

// pickTunnel settles how an app is reached: the flags, else what it already uses, else
// the connected domain, else a free Cloudflare URL. An address without --via goes
// through Cloudflare if a domain is connected there, else through the user's relay.
// isNew is false if nothing changes.
func (d *daemon) pickTunnel(name, via, address string) (pub tunnel.Public, isNew bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	app := d.apps[name]
	conn, connected := cloudflare.LoadConnection()
	_, hasRelay := relay.Load()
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
	install, ok := tunnel.Install[via]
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
		if _, err := exec.LookPath(tunnel.Command(tunnel.Public{Via: via}, 0).Args[0]); err != nil {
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
			if pub.Host, err = cloudflare.HostFor(address, conn.Domain); err != nil {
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
		if pub.FunnelPort, err = tunnel.FreeFunnelPort(taken); err != nil {
			return pub, false, err
		}
	}
	return pub, app == nil || app.Public != pub, nil
}

// deploy builds the uploaded source, starts it next to the live deployment, and
// only then switches traffic over. A failed deploy leaves the old one serving.
func (d *daemon) deploy(name, id, dir string, pub tunnel.Public, out io.Writer, logw io.Writer) (DeployResult, error) {
	plan, err := detect.Detect(dir)
	if err != nil {
		return DeployResult{}, err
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
			return DeployResult{}, fmt.Errorf("`%s` failed (%v)", step, err)
		}
	}

	staticDir := ""
	if plan.Start == "" {
		for _, c := range plan.StaticDirs {
			if paths.Exists(filepath.Join(dir, c, "index.html")) {
				staticDir = c
				break
			}
		}
		if staticDir == "" {
			return DeployResult{}, fmt.Errorf("build finished but no index.html was found in any of %v", plan.StaticDirs)
		}
	}

	handler, p, err := launch(dir, plan, staticDir, logw)
	if err != nil {
		return DeployResult{}, err
	}
	if p != nil {
		fmt.Fprintf(out, "$ %s\n", plan.Start)
		if !runner.WaitPort(p.Port, 60*time.Second) {
			p.Stop()
			return DeployResult{}, fmt.Errorf("the app did not start listening on $PORT within 60s — check `ownserve logs %s`", name)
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
				p.Stop()
			}
			return DeployResult{}, err
		}
		d.apps[name] = app
	} else if app.Public != pub {
		app.tunnel.Stop()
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
		old.Stop()
	}
	if entries, err := os.ReadDir(filepath.Dir(dir)); err == nil {
		for _, e := range entries {
			if e.Name() != id {
				os.RemoveAll(filepath.Join(filepath.Dir(dir), e.Name()))
			}
		}
	}

	res := DeployResult{Local: fmt.Sprintf("http://localhost:%d", port), Framework: plan.Framework}
	if u, _ := t.Status(); u == "" {
		msg := "Waiting for the public URL to go live..."
		if pub.Via == "cloudflare" {
			msg = "Waiting for the public URL to go live (free Cloudflare tunnels take 1 to 4 minutes)..."
		}
		if r, _ := relay.Load(); pub.Via == "relay" && !dns.PointsTo(pub.Host, r.Address) {
			msg = "To put it online, " + recordHelp(pub.Host, r.Address) + "\nWaiting up to 5 minutes for the record..."
		}
		fmt.Fprintln(out, msg)
	}
	for deadline := time.Now().Add(6 * time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if res.URL, res.Problem = t.Status(); res.URL != "" || res.Problem != "" {
			break
		}
	}
	return res, nil
}
