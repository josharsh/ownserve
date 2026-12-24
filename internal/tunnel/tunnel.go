// Package tunnel gives an app a public URL through a tunnel program: cloudflared,
// Tailscale Funnel or ngrok. Each runs as a supervised child process and its URL is
// read from its output.
package tunnel

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/josharsh/ownserve/internal/cloudflare"
	"github.com/josharsh/ownserve/internal/dns"
)

// Public is how an app is reached from the internet.
type Public struct {
	Via        string `json:"via"`                  // domain, relay, cloudflare, tailscale or ngrok
	FunnelPort int    `json:"funnelPort,omitempty"` // public port, tailscale only
	Host       string `json:"host,omitempty"`       // address on the user's domain, domain and relay only
}

// Public URLs come from a tunnel program, chosen with --via.
// Each runs as a supervised child process; the URL is read from its output.
var Install = map[string]string{
	"relay":      "", // built in: the user's own server, see relay.go
	"domain":     "cloudflared is not installed — run: brew install cloudflared",
	"cloudflare": "cloudflared is not installed — run: brew install cloudflared",
	"tailscale":  "tailscale is not installed — get it from https://tailscale.com/download",
	"ngrok":      "ngrok is not installed — run: brew install ngrok, then ngrok config add-authtoken <token>",
}

func Command(pub Public, port int) *exec.Cmd {
	target := fmt.Sprintf("http://127.0.0.1:%d", port)
	switch pub.Via {
	case "domain":
		c, _ := cloudflare.LoadConnection()
		return cloudflare.NamedTunnel("run", "--credentials-file", cloudflare.CredentialsFile(), "--url", target, c.TunnelID)
	case "tailscale":
		return exec.Command("tailscale", "funnel", fmt.Sprintf("--https=%d", pub.FunnelPort), target)
	case "ngrok":
		return exec.Command("ngrok", "http", target, "--log", "stdout", "--log-format", "json")
	}
	return exec.Command("cloudflared", "tunnel", "--no-autoupdate", "--url", target)
}

var (
	cloudflareURL = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)
	tailscaleURL  = regexp.MustCompile(`^https://[a-z0-9.-]+\.ts\.net(:\d+)?`)
	ngrokCode     = regexp.MustCompile(`ERR_NGROK_\d+`)
)

// parseTunnelLine reads one line of a tunnel program's output. It returns the public
// URL if the line announces one, and a problem if the line reports one.
func parseTunnelLine(via, line string) (publicURL, problem string) {
	line = strings.TrimSpace(line)
	switch via {
	case "domain":
		if strings.Contains(line, "Registered tunnel connection") {
			return "connected", ""
		}
		if strings.Contains(line, " ERR ") {
			return "", line
		}
	case "tailscale":
		if u := tailscaleURL.FindString(line); u != "" {
			return u, ""
		}
		// Printed, with the command left waiting, when Funnel still has to be approved.
		if strings.HasPrefix(line, "https://login.tailscale.com/") {
			return "", "Tailscale Funnel is not enabled for this machine. Enable it here: " + line
		}
		if strings.HasPrefix(strings.ToLower(line), "error") || strings.Contains(line, "sending serve config:") {
			return "", line
		}
	case "ngrok":
		var e struct{ Msg, URL, Err string }
		if json.Unmarshal([]byte(line), &e) != nil {
			return "", ""
		}
		if e.Msg == "started tunnel" {
			return e.URL, ""
		}
		if code := ngrokCode.FindString(e.Err); code != "" {
			if code == "ERR_NGROK_121" {
				return "", "the installed ngrok is too old for your account — run: ngrok update"
			}
			// First line only: later lines can repeat the user's authtoken.
			first, _, _ := strings.Cut(e.Err, "\n")
			return "", fmt.Sprintf("ngrok: %s (%s)", strings.TrimSpace(first), code)
		}
	default:
		if u := cloudflareURL.FindString(line); u != "" && u != "https://api.trycloudflare.com" {
			return u, ""
		}
		if strings.Contains(line, " ERR ") {
			return "", line
		}
	}
	return "", ""
}

// The only ports Tailscale lets Funnel use, so at most three apps per device.
var funnelPorts = []int{443, 8443, 10000}

// FreeFunnelPort skips ports other ownserve apps hold and ports the user has already
// configured with `tailscale serve` or `tailscale funnel`.
func FreeFunnelPort(taken map[int]bool) (int, error) {
	type ports struct{ TCP map[int]json.RawMessage }
	var cfg struct {
		ports
		Foreground map[string]ports // sessions started without --bg
	}
	if raw, err := exec.Command("tailscale", "serve", "status", "--json").Output(); err == nil {
		json.Unmarshal(raw, &cfg)
	}
	for _, session := range cfg.Foreground {
		for p := range session.TCP {
			taken[p] = true
		}
	}
	for _, p := range funnelPorts {
		if _, used := cfg.TCP[p]; !used && !taken[p] {
			return p, nil
		}
	}
	return 0, fmt.Errorf("Tailscale allows three public apps per device (ports 443, 8443, 10000) and all are in use — remove one or use another --via")
}

type Tunnel struct {
	via     string
	mu      sync.Mutex
	url     string // empty until the URL actually resolves for visitors
	problem string // last error from the tunnel program, cleared once a URL is live
	cmd     *exec.Cmd
	stopped bool
}

func Start(pub Public, port int, logw io.Writer) *Tunnel {
	via := pub.Via
	t := &Tunnel{via: via}
	go func() {
		delay := 5 * time.Second
		for {
			started := time.Now()
			cmd := Command(pub, port)
			// One pipe for both streams: each program picks a different one.
			out, w, err := os.Pipe()
			if err == nil {
				cmd.Stdout, cmd.Stderr = w, w
				// Own process group: on macOS `tailscale` can be a shell script wrapping the
				// real binary, and killing only the script would leave the app public.
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				t.mu.Lock()
				if t.stopped {
					t.mu.Unlock()
					return
				}
				err = cmd.Start()
				t.cmd = cmd
				t.mu.Unlock()
				w.Close()
			}

			if err == nil {
				announced := false
				sc := bufio.NewScanner(out)
				for sc.Scan() {
					u, problem := parseTunnelLine(via, sc.Text())
					if u != "" && !announced {
						announced = true
						if via == "domain" { // the shared tunnel; watchDomain checks each address
							t.mu.Lock()
							t.url = u
							t.mu.Unlock()
						} else {
							go t.publish(u, cmd, logw)
						}
					}
					if problem != "" {
						fmt.Fprintf(logw, "[%s] %s\n", via, problem)
						// cloudflared logs errors it recovers from by itself.
						if via == "tailscale" || via == "ngrok" {
							t.mu.Lock()
							t.problem = problem
							t.mu.Unlock()
						}
					}
				}
				err = cmd.Wait()
			}
			out.Close()

			t.mu.Lock()
			stopped := t.stopped
			t.url = ""
			t.mu.Unlock()
			if stopped {
				return
			}
			// Back off so repeated failures don't hammer the provider.
			if time.Since(started) > 5*time.Minute {
				delay = 5 * time.Second
			}
			fmt.Fprintf(logw, "[ownserve] %s tunnel exited (%v), retrying in %s\n", via, err, delay)
			time.Sleep(delay)
			delay = min(delay*2, time.Minute)
		}
	}()
	return t
}

// publish exposes the URL once its DNS record exists: a visitor who tries earlier gets
// a "not found" answer that their resolver then caches. Cloudflare quick tunnels
// sometimes never get a record; those are dropped so the loop requests a new one.
func (t *Tunnel) publish(u string, cmd *exec.Cmd, logw io.Writer) {
	parsed, err := url.Parse(u)
	if err != nil {
		return
	}
	deadline := time.Now().Add(5 * time.Minute)
	for dns.PublicIP(parsed.Hostname()) == "" {
		t.mu.Lock()
		current := t.cmd == cmd && !t.stopped
		t.mu.Unlock()
		if !current {
			return
		}
		if t.via == "cloudflare" && time.Now().After(deadline) {
			fmt.Fprintf(logw, "[ownserve] Cloudflare did not publish %s within 5 minutes, dropping it\n", u)
			syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			return
		}
		time.Sleep(3 * time.Second)
	}
	t.mu.Lock()
	if t.cmd == cmd && !t.stopped {
		t.url, t.problem = u, ""
	}
	t.mu.Unlock()
}

func (t *Tunnel) Status() (publicURL, problem string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.url, t.problem
}

func (t *Tunnel) Stop() {
	t.mu.Lock()
	t.stopped = true
	cmd := t.cmd
	t.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
}
