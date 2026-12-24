package cli

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/josharsh/ownserve/internal/cloudflare"
	"github.com/josharsh/ownserve/internal/daemon"
	"github.com/josharsh/ownserve/internal/dns"
	"github.com/josharsh/ownserve/internal/paths"
	"github.com/josharsh/ownserve/internal/tunnel"
)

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
	if c, ok := cloudflare.LoadConnection(); ok {
		if c.Domain == domain {
			fmt.Printf("Already connected to %s.\n", domain)
			return nil
		}
		return fmt.Errorf("this device is already connected to %s — run `ownserve disconnect` first", c.Domain)
	}
	if _, err := exec.LookPath("cloudflared"); err != nil {
		return errors.New(tunnel.Install["domain"])
	}

	answer, err := dns.Lookup("NS", domain)
	if err != nil {
		return fmt.Errorf("could not look up %s: %w", domain, err)
	}
	ok, nameservers := cloudflare.OnCloudflare(answer)
	if len(nameservers) == 0 {
		// Probably a subdomain: look for the domain it belongs to.
		for parent := domain; strings.Count(parent, ".") > 1; {
			_, parent, _ = strings.Cut(parent, ".")
			if a, err := dns.Lookup("NS", parent); err == nil {
				if _, ns := cloudflare.OnCloudflare(a); len(ns) > 0 {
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

	dir := cloudflare.Dir()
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
	if err := login.Run(); err != nil || !paths.Exists(filepath.Join(dir, ".cloudflared", "cert.pem")) {
		return errors.New("the Cloudflare login did not finish — run the command again")
	}

	host, _ := os.Hostname()
	suffix := make([]byte, 2)
	rand.Read(suffix)
	tunnelName := "ownserve-" + slug(strings.TrimSuffix(host, ".local")) + "-" + hex.EncodeToString(suffix)
	if out, err := cloudflare.NamedTunnel("create", "--credentials-file", cloudflare.CredentialsFile(), tunnelName).CombinedOutput(); err != nil {
		return fmt.Errorf("could not create the tunnel: %s", strings.TrimSpace(string(out)))
	}
	raw, err := os.ReadFile(cloudflare.CredentialsFile())
	if err != nil {
		return err
	}
	c := cloudflare.Connection{Domain: domain}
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
	c, ok := cloudflare.LoadConnection()
	if !ok {
		fmt.Println("No domain is connected.")
		return nil
	}
	if err := ensureDaemon(); err != nil {
		return err
	}
	resp, err := daemon.API("GET", "/apps", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var apps []daemon.AppInfo
	if err := json.NewDecoder(bufio.NewReader(resp.Body)).Decode(&apps); err != nil {
		return err
	}
	for _, a := range apps {
		if a.Via == "domain" {
			return fmt.Errorf("%s still uses %s — remove it with `ownserve rm %s` or redeploy it with another --via", a.Name, c.Domain, a.Name)
		}
	}
	if out, err := cloudflare.NamedTunnel("delete", c.TunnelID).CombinedOutput(); err != nil {
		fmt.Printf("Could not delete the tunnel in your Cloudflare account, so remove it there by hand:\n%s\n", strings.TrimSpace(string(out)))
	}
	if err := os.RemoveAll(cloudflare.Dir()); err != nil {
		return err
	}
	fmt.Printf("Disconnected from %s. DNS records of old apps stay in Cloudflare until you delete them.\n", c.Domain)
	return nil
}
