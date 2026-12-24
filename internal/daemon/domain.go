package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/josharsh/ownserve/internal/dns"
	"github.com/josharsh/ownserve/internal/tunnel"
)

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
		d.edge = tunnel.Start(tunnel.Public{Via: "domain"}, ln.Addr().(*net.TCPAddr).Port, os.Stderr)
	}
	if !needed && d.edge != nil {
		d.edge.Stop()
		d.edgeFront.Close()
		d.edge, d.edgeFront = nil, nil
	}
	return nil
}

// watchDomain reports an app as public once its own address answers from the internet.
func (d *daemon) watchDomain(name, host string) *watch {
	t := &watch{}
	go func() {
		started := time.Now()
		for {
			d.mu.Lock()
			edge := d.edge
			d.mu.Unlock()
			connected := false
			if edge != nil {
				u, _ := edge.Status()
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
	ip := dns.PublicIP(host)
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
