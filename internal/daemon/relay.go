package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/josharsh/ownserve/internal/dns"
	"github.com/josharsh/ownserve/internal/paths"
	"github.com/josharsh/ownserve/internal/relay"
	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

// certManager gets and renews a Let's Encrypt certificate for each relay address.
// Let's Encrypt checks an address by connecting to it on port 443, which arrives here
// through the relay like any visitor, so the server needs no part in it.
func (d *daemon) certManager() *autocert.Manager {
	m := &autocert.Manager{
		Prompt: autocert.AcceptTOS,
		Cache:  autocert.DirCache(filepath.Join(paths.Home, "certs")),
		HostPolicy: func(_ context.Context, host string) error {
			d.mu.Lock()
			defer d.mu.Unlock()
			for _, a := range d.apps {
				if a.Via == "relay" && a.Host == host {
					return nil
				}
			}
			return fmt.Errorf("%s is not hosted here", host)
		},
	}
	// For Let's Encrypt's staging service or a test authority.
	if u := os.Getenv("OWNSERVE_ACME_URL"); u != "" {
		m.Client = &acme.Client{DirectoryURL: u}
		if ca, err := os.ReadFile(os.Getenv("OWNSERVE_ACME_CA")); err == nil {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(ca)
			m.Client.HTTPClient = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
		}
	}
	return m
}

// syncRelay keeps the connection to the relay only while some app uses it, and tells
// the relay which addresses belong to this device. Called with d.mu held.
func (d *daemon) syncRelay() {
	var hosts []string
	for _, a := range d.apps {
		if a.Via == "relay" {
			hosts = append(hosts, a.Host)
		}
	}
	if len(hosts) > 0 && d.relay == nil {
		cfg, ok := relay.Load()
		if !ok {
			return // watchRelay reports it
		}
		d.relay = relay.Connect(cfg)
		d.certs = d.certManager()
		d.relayFront = &http.Server{
			Handler:           d.routeHost("relay"),
			TLSConfig:         d.certs.TLSConfig(),
			ReadHeaderTimeout: 10 * time.Second,
			ErrorLog:          log.New(io.Discard, "", 0), // scanners fail handshakes all day
		}
		// Empty file names: the certificates come from TLSConfig.
		go d.relayFront.ServeTLS(d.relay, "", "")
	}
	if d.relay != nil {
		d.relay.SetHosts(hosts)
	}
	if len(hosts) == 0 && d.relay != nil {
		d.relayFront.Close()
		d.relay.Close()
		d.relay, d.relayFront, d.certs = nil, nil, nil
	}
}

func recordHelp(host, ip string) string {
	return fmt.Sprintf("add this record where you bought the domain:  A  %s  →  %s", host, ip)
}

// watchRelay reports an app as public once the relay is connected, the address points
// at the relay, and its certificate is issued.
func (d *daemon) watchRelay(host string) *watch {
	t := &watch{}
	go func() {
		started := time.Now()
		certified := false
		var lastTry time.Time
		certProblem := ""
		for ; ; time.Sleep(3 * time.Second) {
			t.mu.Lock()
			stopped := t.stopped
			t.mu.Unlock()
			if stopped {
				return
			}
			d.mu.Lock()
			rc, certs := d.relay, d.certs
			d.mu.Unlock()

			// grace is how long a problem may last before it is shown as a failure.
			problem, grace := "", 20*time.Second
			switch cfg, ok := relay.Load(); {
			case !ok:
				problem, grace = "no relay is set up — run: ownserve relay setup root@your-server-ip", 0
			case rc == nil:
				problem = "connecting to your relay at " + cfg.Address
			case rc.Status(host) != "":
				problem = rc.Status(host)
			case certified:
			case !dns.PointsTo(host, cfg.Address):
				// Time to add the record and for it to spread.
				problem, grace = host+" does not point to your relay yet — "+recordHelp(host, cfg.Address), 5*time.Minute
			case time.Since(lastTry) > 15*time.Minute: // Let's Encrypt allows 5 failures an hour
				lastTry = time.Now()
				// Ask as a modern browser would, so this is the certificate visitors get.
				hello := &tls.ClientHelloInfo{ServerName: host, CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256}}
				if _, err := certs.GetCertificate(hello); err != nil {
					certProblem = fmt.Sprintf("could not get a certificate for %s (trying again in 15 minutes): %v", host, err)
					fmt.Fprintln(os.Stderr, certProblem)
				} else {
					certified, certProblem = true, ""
				}
				problem, grace = certProblem, 0
			default:
				problem, grace = certProblem, 0
			}

			t.mu.Lock()
			if problem == "" {
				t.url, t.problem = "https://"+host, ""
			} else {
				t.url = ""
				if time.Since(started) > grace {
					t.problem = problem
				}
			}
			t.mu.Unlock()
		}
	}()
	return t
}
