package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Own-domain hosting: one named Cloudflare tunnel per device, shared by all its apps.
//
//	visitor -> Cloudflare (HTTPS) -> tunnel -> routeDomain (picks the app by Host) -> app
//
// The device only dials out, so nothing is opened on the router. Every app gets its own
// DNS record, so several devices can share a domain and no other name is taken over.

// Connection is written by `ownserve connect` and read by the daemon.
type Connection struct {
	Domain   string `json:"domain"`
	TunnelID string `json:"tunnelID"`
}

func domainDir() string { return filepath.Join(home, "cloudflare") }

func loadConnection() (c Connection, ok bool) {
	raw, err := os.ReadFile(filepath.Join(domainDir(), "connection.json"))
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return Connection{}, false
	}
	return c, true
}

// namedTunnel builds a `cloudflared tunnel` command that uses ownserve's own login and
// config, ignoring whatever the user already has in ~/.cloudflared.
func namedTunnel(args ...string) *exec.Cmd {
	dir := domainDir()
	base := []string{"tunnel", "--no-autoupdate",
		"--config", filepath.Join(dir, "config.yml"),
		"--origincert", filepath.Join(dir, ".cloudflared", "cert.pem")}
	cmd := exec.Command("cloudflared", append(base, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+dir)
	return cmd
}

func credentialsFile() string { return filepath.Join(domainDir(), "tunnel.json") }

// hostFor checks that Cloudflare's free certificate covers the address: it includes the
// domain itself and one level below it, but not a.b.example.com.
func hostFor(want, domain string) (string, error) {
	want = strings.ToLower(want)
	if want == domain {
		return want, nil
	}
	label, ok := strings.CutSuffix(want, "."+domain)
	if !ok {
		return "", fmt.Errorf("%s is not part of %s, the domain this device is connected to", want, domain)
	}
	if !validName.MatchString(label) {
		return "", fmt.Errorf("%s won't work: use %s or a single name in front of it, like app.%s", want, domain, domain)
	}
	return want, nil
}

var routedHost = regexp.MustCompile(`(\S+) (?:which will route to this tunnel|is already configured to route to your tunnel)`)

// routeResult interprets the output of `cloudflared tunnel route dns`.
func routeResult(host, out string, err error) error {
	if strings.Contains(out, "already exists") {
		return fmt.Errorf("%s already has a DNS record, and ownserve won't replace it. Delete it in Cloudflare's DNS settings, or pick another address with --domain", host)
	}
	if err != nil {
		return fmt.Errorf("Cloudflare did not accept %s: %s", host, strings.TrimSpace(out))
	}
	// A login for another domain makes cloudflared append that domain to the name.
	if m := routedHost.FindStringSubmatch(out); m != nil && m[1] != host {
		return fmt.Errorf("a different domain was chosen on the Cloudflare page, so the record was created as %s. Delete that record, then run `ownserve disconnect` and `ownserve connect` again", m[1])
	}
	return nil
}

func addRecord(tunnelID, host string) error {
	out, err := namedTunnel("route", "dns", tunnelID, host).CombinedOutput()
	return routeResult(host, string(out), err)
}

// ---- daemon side ----

const checkPath = "/.well-known/ownserve"

// routeHost sends a request that arrived for an address on the user's domain (through
// Cloudflare's tunnel or through their relay) to the app that owns the address.
func (d *daemon) routeHost(via string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { d.route(via, w, r) }
}

func (d *daemon) route(via string, w http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	d.mu.Lock()
	var app *App
	for _, a := range d.apps {
		if a.Via == via && a.Host == host {
			app = a
		}
	}
	d.mu.Unlock()
	switch {
	case app == nil:
		http.Error(w, "Nothing is deployed at this address.", http.StatusNotFound)
	case r.URL.Path == checkPath:
		io.WriteString(w, app.Name)
	default:
		(*app.handler.Load()).ServeHTTP(w, r)
	}
}

// syncEdge runs the shared tunnel only while some app needs it. Called with d.mu held.
func (d *daemon) syncEdge() error {
	needed := false
	for _, a := range d.apps {
		needed = needed || a.Via == "domain"
	}
	if needed && d.edge == nil {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		d.edgeFront = &http.Server{Handler: d.routeHost("domain")}
		go d.edgeFront.Serve(ln)
		d.edge = startTunnel(Public{Via: "domain"}, ln.Addr().(*net.TCPAddr).Port, os.Stderr)
	}
	if !needed && d.edge != nil {
		d.edge.stop()
		d.edgeFront.Close()
		d.edge, d.edgeFront = nil, nil
	}
	return nil
}

// watchDomain reports an app as public once its own address answers from the internet.
func (d *daemon) watchDomain(name, host string) *tunnel {
	t := &tunnel{via: "domain"}
	go func() {
		started := time.Now()
		for {
			d.mu.Lock()
			edge := d.edge
			d.mu.Unlock()
			connected := false
			if edge != nil {
				u, _ := edge.status()
				connected = u != ""
			}

			t.mu.Lock()
			live, stopped := t.url != "", t.stopped
			t.mu.Unlock()
			if stopped {
				return
			}

			var err error
			if !connected {
				live, err = false, errors.New("the tunnel to Cloudflare is not connected — see ~/.ownserve/daemon.log")
			} else if !live {
				err = checkPublic(host, name)
				live = err == nil
			}

			t.mu.Lock()
			if live {
				t.url, t.problem = "https://"+host, ""
			} else {
				t.url = ""
				// The first minutes are normal: a new domain still has to get its certificate.
				if time.Since(started) > 2*time.Minute {
					t.problem = err.Error()
				}
			}
			t.mu.Unlock()
			time.Sleep(2 * time.Second)
		}
	}()
	return t
}

// checkPublic fetches the app through the internet, resolving the name with Cloudflare's
// resolver so that checking too early doesn't poison this machine's DNS cache.
func checkPublic(host, name string) error {
	ip := publicIP(host)
	if ip == "" {
		return fmt.Errorf("%s has no DNS record yet", host)
	}
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip, "443"))
		},
	}}
	resp, err := c.Get("https://" + host + checkPath)
	if err != nil {
		return fmt.Errorf("%s does not answer over HTTPS yet: %v", host, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	if resp.StatusCode != http.StatusOK || string(body) != name {
		return fmt.Errorf("%s answers, but not from this device (HTTP %d)", host, resp.StatusCode)
	}
	return nil
}

// ---- ownserve connect / disconnect ----

type dnsAnswer struct {
	Status int
	Answer []struct {
		Type int
		Data string
	}
}

var (
	resolvers    = []string{"https://1.1.1.1/dns-query", "https://8.8.8.8/resolve"}
	lastResolver atomic.Int32
)

// lookup asks a public resolver over HTTPS: Cloudflare's, or Google's when that one
// can't be reached (some networks block 1.1.1.1). Both give the same JSON.
func lookup(recordType, name string) (a dnsAnswer, err error) {
	query := "?type=" + recordType + "&name=" + url.QueryEscape(name)
	first := int(lastResolver.Load())
	for i := range resolvers {
		n := (first + i) % len(resolvers)
		var req *http.Request
		if req, err = http.NewRequest("GET", resolvers[n]+query, nil); err != nil {
			return a, err
		}
		req.Header.Set("Accept", "application/dns-json")
		var resp *http.Response
		if resp, err = dohClient.Do(req); err != nil {
			continue
		}
		err = json.NewDecoder(resp.Body).Decode(&a)
		resp.Body.Close()
		if err == nil {
			lastResolver.Store(int32(n)) // start here next time instead of timing out again
			return a, nil
		}
	}
	return a, err
}

func publicIP(host string) string {
	a, _ := lookup("A", host)
	for _, r := range a.Answer {
		if r.Type == 1 {
			return r.Data
		}
	}
	return ""
}

func onCloudflare(a dnsAnswer) (yes bool, nameservers []string) {
	for _, r := range a.Answer {
		if r.Type == 2 {
			ns := strings.ToLower(strings.TrimSuffix(r.Data, "."))
			nameservers = append(nameservers, ns)
			yes = yes || strings.HasSuffix(ns, ".ns.cloudflare.com")
		}
	}
	return yes, nameservers
}

const moveToCloudflare = `%[1]s is not on Cloudflare yet (its DNS is at %[2]s).
You keep the domain where you bought it; only its DNS moves. This is free and done once:

  1. Go to https://dash.cloudflare.com, add %[1]s and pick the Free plan.
     Check that Cloudflare copied your existing records, especially the MX ones for email.
  2. Cloudflare shows two nameservers. Where you bought the domain, replace the current
     nameservers with those two. (GoDaddy: the domain's DNS page > Nameservers > Change.)
     If DNSSEC is on there, turn it off first.
  3. Wait for Cloudflare's email saying the domain is active, then run this again:

     ownserve connect %[1]s
`

func cmdConnect(args []string) error {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: ownserve connect yourdomain.com")
	}
	domain := strings.ToLower(args[0])
	domain = strings.TrimPrefix(strings.TrimPrefix(domain, "https://"), "http://")
	domain = strings.TrimSuffix(domain, "/")
	if c, ok := loadConnection(); ok {
		if c.Domain == domain {
			fmt.Printf("Already connected to %s.\n", domain)
			return nil
		}
		return fmt.Errorf("this device is already connected to %s — run `ownserve disconnect` first", c.Domain)
	}
	if _, err := exec.LookPath("cloudflared"); err != nil {
		return errors.New(tunnelInstall["domain"])
	}

	answer, err := lookup("NS", domain)
	if err != nil {
		return fmt.Errorf("could not look up %s: %w", domain, err)
	}
	ok, nameservers := onCloudflare(answer)
	if len(nameservers) == 0 {
		// Probably a subdomain: look for the domain it belongs to.
		for parent := domain; strings.Count(parent, ".") > 1; {
			_, parent, _ = strings.Cut(parent, ".")
			if a, err := lookup("NS", parent); err == nil {
				if _, ns := onCloudflare(a); len(ns) > 0 {
					return fmt.Errorf("connect the main domain, then choose the subdomain when you deploy:\n\n  ownserve connect %s\n  ownserve deploy --domain %s", parent, domain)
				}
			}
		}
		return fmt.Errorf("%s is not registered — check the spelling, or wait a little if you just bought it", domain)
	}
	if !ok {
		fmt.Printf(moveToCloudflare, domain, strings.Join(nameservers, ", "))
		return errors.New("not connected yet")
	}

	dir := domainDir()
	os.RemoveAll(dir) // left over from an attempt that didn't finish
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), []byte("no-autoupdate: true\n"), 0o600); err != nil {
		return err
	}
	fmt.Printf("Opening Cloudflare in your browser. Choose %s and click Authorize.\n\n", color("1", domain))
	login := exec.Command("cloudflared", "tunnel", "login")
	login.Env = append(os.Environ(), "HOME="+dir)
	login.Stdout, login.Stderr = os.Stdout, os.Stderr
	if err := login.Run(); err != nil || !exists(filepath.Join(dir, ".cloudflared", "cert.pem")) {
		return errors.New("the Cloudflare login did not finish — run the command again")
	}

	host, _ := os.Hostname()
	suffix := make([]byte, 2)
	rand.Read(suffix)
	tunnelName := "ownserve-" + slug(strings.TrimSuffix(host, ".local")) + "-" + hex.EncodeToString(suffix)
	if out, err := namedTunnel("create", "--credentials-file", credentialsFile(), tunnelName).CombinedOutput(); err != nil {
		return fmt.Errorf("could not create the tunnel: %s", strings.TrimSpace(string(out)))
	}
	raw, err := os.ReadFile(credentialsFile())
	if err != nil {
		return err
	}
	c := Connection{Domain: domain}
	if err := json.Unmarshal(raw, &c); err != nil || c.TunnelID == "" {
		return errors.New("cloudflared did not return a tunnel ID")
	}
	saved, _ := json.Marshal(c)
	if err := os.WriteFile(filepath.Join(dir, "connection.json"), saved, 0o600); err != nil {
		return err
	}
	fmt.Printf("\n%s Connected to %s. New apps now deploy to <app>.%s\n", color("32", "✓"), color("1", domain), domain)
	fmt.Println("  Move an existing app with: ownserve deploy --via domain")
	return nil
}

func cmdDisconnect() error {
	c, ok := loadConnection()
	if !ok {
		fmt.Println("No domain is connected.")
		return nil
	}
	if err := ensureDaemon(); err != nil {
		return err
	}
	resp, err := api("GET", "/apps", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var apps []appInfo
	if err := json.NewDecoder(bufio.NewReader(resp.Body)).Decode(&apps); err != nil {
		return err
	}
	for _, a := range apps {
		if a.Via == "domain" {
			return fmt.Errorf("%s still uses %s — remove it with `ownserve rm %s` or redeploy it with another --via", a.Name, c.Domain, a.Name)
		}
	}
	if out, err := namedTunnel("delete", c.TunnelID).CombinedOutput(); err != nil {
		fmt.Printf("Could not delete the tunnel in your Cloudflare account, so remove it there by hand:\n%s\n", strings.TrimSpace(string(out)))
	}
	if err := os.RemoveAll(domainDir()); err != nil {
		return err
	}
	fmt.Printf("Disconnected from %s. DNS records of old apps stay in Cloudflare until you delete them.\n", c.Domain)
	return nil
}
