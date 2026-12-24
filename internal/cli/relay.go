package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/josharsh/ownserve/internal/daemon"
	"github.com/josharsh/ownserve/internal/paths"
	"github.com/josharsh/ownserve/internal/relay"
)

const relayUnit = `[Unit]
Description=ownserve relay
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/ownserve relay run
Restart=always
RestartSec=2
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true

[Install]
WantedBy=multi-user.target
`

// Commands on the server run as root, directly or through sudo without a password
// (the upload uses the connection's input, so sudo could not ask for one).
const asRoot = `SUDO=; [ "$(id -u)" = 0 ] || SUDO="sudo -n"; `

const relayInstall = asRoot + `set -e
$SUDO mkdir -p /etc/ownserve
$SUDO chmod 700 /etc/ownserve
$SUDO tar -xzf - -C /etc/ownserve
$SUDO mv /etc/ownserve/ownserve /usr/local/bin/ownserve
$SUDO mv /etc/ownserve/ownserve-relay.service /etc/systemd/system/ownserve-relay.service
$SUDO systemctl daemon-reload
$SUDO systemctl enable ownserve-relay >/dev/null 2>&1
$SUDO systemctl restart ownserve-relay
sleep 1
$SUDO systemctl is-active --quiet ownserve-relay || { $SUDO journalctl -u ownserve-relay -n 15 --no-pager >&2; exit 1; }
`

const relayUninstall = asRoot + `$SUDO systemctl disable --now ownserve-relay >/dev/null 2>&1
$SUDO rm -rf /etc/systemd/system/ownserve-relay.service /etc/ownserve /usr/local/bin/ownserve
$SUDO systemctl daemon-reload
`

func cmdRelay(args []string) error {
	switch {
	case len(args) == 2 && args[0] == "setup":
		return relaySetup(args[1])
	case len(args) == 1 && args[0] == "rm":
		return relayRemove()
	case len(args) == 1 && args[0] == "run":
		return relay.Run("/etc/ownserve")
	}
	return errors.New("usage: ownserve relay setup root@your-server-ip | ownserve relay rm")
}

var sshHost = regexp.MustCompile(`^(?:ssh://)?(?:[^@]+@)?\[?([^\]:/]+)\]?(?::\d+)?/?$`)

func onServer(dest, script string, stdin io.Reader) ([]byte, error) {
	cmd := exec.Command("ssh", dest, script)
	cmd.Stdin, cmd.Stderr = stdin, os.Stderr
	return cmd.Output()
}

func relaySetup(dest string) error {
	m := sshHost.FindStringSubmatch(dest)
	if m == nil {
		return errors.New("usage: ownserve relay setup root@your-server-ip")
	}
	address := ""
	ips, _ := net.LookupIP(m[1])
	for _, ip := range ips {
		if ip.To4() != nil {
			address = ip.String()
			break
		}
	}
	if address == "" {
		return fmt.Errorf("could not find the public IPv4 address of %s — use the server's IP, like root@203.0.113.7", m[1])
	}

	fmt.Printf("Connecting to %s\n", dest)
	// Another device may have set this server up already; then its key is reused.
	out, err := onServer(dest, asRoot+`uname -sm; $SUDO cat /etc/ownserve/relay.token /etc/ownserve/relay.crt 2>/dev/null; true`, nil)
	if err != nil {
		return fmt.Errorf("could not log in with `ssh %s`", dest)
	}
	system, existing, _ := strings.Cut(string(out), "\n")
	arch := map[string]string{"Linux x86_64": "amd64", "Linux aarch64": "arm64"}[strings.TrimSpace(system)]
	if arch == "" {
		return fmt.Errorf("the relay needs a Linux server (x86_64 or arm64); this one is %q", strings.TrimSpace(system))
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != arch {
		exe = filepath.Join(filepath.Dir(exe), "ownserve-linux-"+arch)
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		return fmt.Errorf("the Linux build of ownserve for the server is missing (%s)", exe)
	}

	r := relay.Config{Address: address, SSH: dest, Device: relay.RandomHex(8)}
	if old, ok := relay.Load(); ok && old.Address == address {
		r.Device = old.Device
	}
	files := map[string][]byte{"ownserve": binary, "ownserve-relay.service": []byte(relayUnit)}
	if token, cert, found := strings.Cut(existing, "\n"); found && strings.Contains(cert, "BEGIN CERTIFICATE") {
		r.Token, r.Cert = strings.TrimSpace(token), cert
	} else {
		certPEM, keyPEM, err := relay.NewCert()
		if err != nil {
			return err
		}
		r.Token, r.Cert = relay.RandomHex(24), string(certPEM)
		files["relay.crt"], files["relay.key"], files["relay.token"] = certPEM, keyPEM, []byte(r.Token+"\n")
	}

	var upload bytes.Buffer
	gz := gzip.NewWriter(&upload)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		mode := int64(0o600)
		if name == "ownserve" {
			mode = 0o755
		}
		tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), ModTime: time.Now().Add(-time.Hour)})
		tw.Write(data)
	}
	tw.Close()
	gz.Close()
	fmt.Println("Installing the relay")
	if _, err := onServer(dest, relayInstall, &upload); err != nil {
		return errors.New("the relay did not start. It needs root (or sudo without a password), systemd, and ports 80 and 443 free on the server")
	}

	if err := os.MkdirAll(paths.Home, 0o755); err != nil {
		return err
	}
	saved, _ := json.MarshalIndent(r, "", "  ")
	if err := os.WriteFile(relay.Path(), saved, 0o600); err != nil {
		return err
	}
	c, err := r.Dial()
	if err != nil {
		return fmt.Errorf("the relay is running, but %s:443 can't be reached from here — open ports 80 and 443 in the server's firewall, then run this again (%v)", address, err)
	}
	c.Close()

	fmt.Printf("\n%s Your relay is running on %s\n\n", color("32", "✓"), color("1", address))
	fmt.Printf("  Where you bought your domain, point an address at it:\n")
	fmt.Printf("    A   app   →   %s      (or  A   *   →   %s  once, for every app)\n\n", address, address)
	fmt.Printf("  Then deploy to it:\n    ownserve deploy --domain app.yourdomain.com\n\n")
	fmt.Println(color("2", "  HTTPS certificates come from Let's Encrypt, under its subscriber agreement."))
	return nil
}

func relayRemove() error {
	r, ok := relay.Load()
	if !ok {
		fmt.Println("No relay is set up.")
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
	if err := json.NewDecoder(resp.Body).Decode(&apps); err != nil {
		return err
	}
	for _, a := range apps {
		if a.Via == "relay" {
			return fmt.Errorf("%s still uses the relay — remove it with `ownserve rm %s` or redeploy it with another --via", a.Name, a.Name)
		}
	}
	if _, err := onServer(r.SSH, relayUninstall, nil); err != nil {
		fmt.Printf("Could not reach %s, so the relay is still installed there.\n", r.SSH)
	}
	if err := os.Remove(relay.Path()); err != nil {
		return err
	}
	fmt.Printf("Removed the relay on %s. DNS records pointing at it stay until you delete them.\n", r.Address)
	return nil
}
