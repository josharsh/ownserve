// Package cloudflare puts apps on the user's own domain through one named Cloudflare
// tunnel per device, shared by all its apps.
//
//	visitor -> Cloudflare (HTTPS) -> tunnel -> daemon (picks the app by Host) -> app
//
// The device only dials out, so nothing is opened on the router. Every app gets its own
// DNS record, so several devices can share a domain and no other name is taken over.
// The login and config live in ~/.ownserve/cloudflare, apart from the user's own.
package cloudflare

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/josharsh/ownserve/internal/dns"
	"github.com/josharsh/ownserve/internal/paths"
)

// Connection is written by `ownserve connect` and read by the daemon.
type Connection struct {
	Domain   string `json:"domain"`
	TunnelID string `json:"tunnelID"`
}

func Dir() string { return filepath.Join(paths.Home, "cloudflare") }

func LoadConnection() (c Connection, ok bool) {
	raw, err := os.ReadFile(filepath.Join(Dir(), "connection.json"))
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return Connection{}, false
	}
	return c, true
}

// NamedTunnel builds a `cloudflared tunnel` command that uses ownserve's own login and
// config, ignoring whatever the user already has in ~/.cloudflared.
func NamedTunnel(args ...string) *exec.Cmd {
	dir := Dir()
	base := []string{"tunnel", "--no-autoupdate",
		"--config", filepath.Join(dir, "config.yml"),
		"--origincert", filepath.Join(dir, ".cloudflared", "cert.pem")}
	cmd := exec.Command("cloudflared", append(base, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+dir)
	return cmd
}

func CredentialsFile() string { return filepath.Join(Dir(), "tunnel.json") }

var validLabel = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// HostFor checks that Cloudflare's free certificate covers the address: it includes the
// domain itself and one level below it, but not a.b.example.com.
func HostFor(want, domain string) (string, error) {
	want = strings.ToLower(want)
	if want == domain {
		return want, nil
	}
	label, ok := strings.CutSuffix(want, "."+domain)
	if !ok {
		return "", fmt.Errorf("%s is not part of %s, the domain this device is connected to", want, domain)
	}
	if !validLabel.MatchString(label) {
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

func AddRecord(tunnelID, host string) error {
	out, err := NamedTunnel("route", "dns", tunnelID, host).CombinedOutput()
	return routeResult(host, string(out), err)
}

func OnCloudflare(a dns.Answer) (yes bool, nameservers []string) {
	for _, r := range a.Answer {
		if r.Type == 2 {
			ns := strings.ToLower(strings.TrimSuffix(r.Data, "."))
			nameservers = append(nameservers, ns)
			yes = yes || strings.HasSuffix(ns, ".ns.cloudflare.com")
		}
	}
	return yes, nameservers
}
