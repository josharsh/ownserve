package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

const usage = `ownserve — deploy to hardware you already own

  ownserve [deploy] [dir] [--name app] build and run a project on this machine, with a public HTTPS URL
      --domain app.yourdomain.com      the address to use, on your own domain
      --via relay|domain|cloudflare|tailscale|ngrok
                                       how the app is made public (remembered per app)
  ownserve relay setup root@server-ip  use your own domain through your own server (any Linux VPS):
                                       the server only passes traffic on, apps stay on this machine
  ownserve relay rm                    uninstall the relay from the server and forget it
  ownserve connect yourdomain.com      use your own domain through Cloudflare instead (no server,
                                       but the domain's DNS moves to Cloudflare)
  ownserve disconnect                  stop using Cloudflare for that domain
  ownserve ls                          list deployed apps
  ownserve logs <app> [-f]             show build and runtime logs
  ownserve rm <app>                    stop an app and delete it
  ownserve stop                        stop the daemon and every app
  ownserve autostart on|off            start ownserve (and your apps) at login
`

func main() {
	args := os.Args[1:]
	cmd := "deploy"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "deploy":
		err = cmdDeploy(args)
	case "connect":
		err = cmdConnect(args)
	case "disconnect":
		err = cmdDisconnect()
	case "relay":
		err = cmdRelay(args)
	case "ls":
		err = cmdLs()
	case "logs":
		err = cmdLogs(args)
	case "rm":
		err = cmdRm(args)
	case "stop":
		err = cmdStop()
	case "autostart":
		err = cmdAutostart(args)
	case "daemon":
		err = runDaemon()
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "ownserve: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ownserve:", err)
		os.Exit(1)
	}
}

// ---- talking to the daemon (HTTP over a unix socket) ----

var client = &http.Client{Transport: &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sockPath())
	},
}}

func api(method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, "http://ownserve"+path, body)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, errors.New(strings.TrimSpace(string(msg)))
	}
	return resp, nil
}

func daemonAlive() bool {
	resp, err := api("GET", "/apps", nil)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

func waitDaemon() error {
	for i := 0; i < 50; i++ {
		if daemonAlive() {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("the daemon did not start — see %s", filepath.Join(home, "daemon.log"))
}

// ensureDaemon starts the daemon in the background if it isn't running.
func ensureDaemon() error {
	if daemonAlive() {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(home, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "daemon")
	cmd.Stdout, cmd.Stderr = logf, logf
	// New session: the daemon outlives this terminal.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return waitDaemon()
}

// ---- commands ----

var isTTY = func() bool {
	st, err := os.Stdout.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}()

func color(code, s string) string {
	if !isTTY {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	s = strings.Trim(notSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if s == "" {
		return "app"
	}
	return s
}

func cmdDeploy(args []string) error {
	dir, name, via, address := ".", "", "", ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--name" && i+1 < len(args):
			i++
			name = args[i]
		case args[i] == "--via" && i+1 < len(args):
			i++
			via = args[i]
		case args[i] == "--domain" && i+1 < len(args):
			i++
			address = args[i]
		case strings.HasPrefix(args[i], "-"):
			return fmt.Errorf("unknown flag %s", args[i])
		default:
			dir = args[i]
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if name == "" {
		name = slug(filepath.Base(abs))
	}
	if err := ensureDaemon(); err != nil {
		return err
	}

	host, _ := os.Hostname()
	fmt.Printf("Deploying %s to %s\n", color("1", name), strings.TrimSuffix(host, ".local"))
	start := time.Now()

	// Stream the project to the daemon as a tarball while it is being read from disk.
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(tarDir(abs, pw)) }()
	resp, err := api("POST", "/deploy?name="+url.QueryEscape(name)+"&via="+url.QueryEscape(via)+"&domain="+url.QueryEscape(address), pr)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var res deployResult
	done := false
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		if rest, ok := strings.CutPrefix(line, "@ownserve "); ok {
			if err := json.Unmarshal([]byte(rest), &res); err != nil {
				return err
			}
			done = true
			continue
		}
		fmt.Println(color("2", "  "+line))
	}
	if !done {
		return errors.New("lost the connection to the daemon mid-deploy")
	}
	if res.Error != "" {
		return errors.New(res.Error)
	}

	state := "is live"
	if res.URL == "" {
		state = "is running, but not public yet"
	}
	fmt.Printf("\n%s %s %s %s\n\n", color("32", "✓"), color("1", name), state, color("2", fmt.Sprintf("(%s, %s)", res.Framework, time.Since(start).Round(time.Second))))
	if res.URL != "" {
		fmt.Printf("  Public  %s\n", color("1", res.URL))
	} else if res.Problem != "" {
		fmt.Printf("  Public  failed — %s\n", res.Problem)
	} else {
		fmt.Printf("  Public  pending — run `ownserve ls` in a minute to get the URL\n")
	}
	fmt.Printf("  Local   %s\n", res.Local)
	return nil
}

func cmdLs() error {
	if err := ensureDaemon(); err != nil {
		return err
	}
	resp, err := api("GET", "/apps", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var apps []appInfo
	if err := json.NewDecoder(resp.Body).Decode(&apps); err != nil {
		return err
	}
	if len(apps) == 0 {
		fmt.Println("No apps yet. Run `ownserve deploy` in a project folder.")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "NAME\tFRAMEWORK\tSTATUS\tVIA\tPUBLIC\tLOCAL")
	for _, a := range apps {
		public := a.URL
		if public == "" {
			public = "(connecting)"
			if a.Problem != "" {
				public = "(failed, see ownserve logs " + a.Name + ")"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", a.Name, a.Framework, a.Status, a.Via, public, a.Local)
	}
	return tw.Flush()
}

func cmdLogs(args []string) error {
	name, follow := "", ""
	for _, a := range args {
		if a == "-f" {
			follow = "&follow=1"
		} else {
			name = a
		}
	}
	if name == "" {
		return errors.New("usage: ownserve logs <app> [-f]")
	}
	if err := ensureDaemon(); err != nil {
		return err
	}
	resp, err := api("GET", "/logs?name="+url.QueryEscape(name)+follow, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}

func cmdRm(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: ownserve rm <app>")
	}
	if err := ensureDaemon(); err != nil {
		return err
	}
	resp, err := api("POST", "/rm?name="+url.QueryEscape(args[0]), nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	fmt.Printf("Removed %s\n", args[0])
	return nil
}

func cmdStop() error {
	if !daemonAlive() {
		fmt.Println("ownserve is not running.")
		return nil
	}
	if resp, err := api("POST", "/stop", nil); err == nil {
		resp.Body.Close()
	}
	for i := 0; i < 50 && daemonAlive(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Println("Stopped. Your apps come back on the next ownserve command.")
	return nil
}

// ---- start at login (macOS launchd) ----

const launchLabel = "ownserve.daemon"

const launchPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>%s</string>
	<key>ProgramArguments</key><array><string>%s</string><string>daemon</string></array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>EnvironmentVariables</key><dict><key>PATH</key><string>%s</string></dict>
	<key>StandardOutPath</key><string>%s</string>
	<key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`

func cmdAutostart(args []string) error {
	if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
		return errors.New("usage: ownserve autostart on|off")
	}
	if runtime.GOOS != "darwin" {
		return errors.New("autostart is only implemented for macOS so far")
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	plist := filepath.Join(userHome, "Library", "LaunchAgents", launchLabel+".plist")
	domain := fmt.Sprintf("gui/%d", os.Getuid())

	if args[0] == "off" {
		// bootout sends SIGTERM, which the daemon handles by stopping every app.
		exec.Command("launchctl", "bootout", domain+"/"+launchLabel).Run()
		if err := os.Remove(plist); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Println("Autostart is off, and ownserve is stopped.")
		return nil
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	logPath := html.EscapeString(filepath.Join(home, "daemon.log"))
	// launchd starts jobs with a bare PATH, so node/pnpm/cloudflared would not be found
	// unless the PATH from this shell is written into the job.
	body := fmt.Sprintf(launchPlist, launchLabel, html.EscapeString(exe), html.EscapeString(os.Getenv("PATH")), logPath, logPath)
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(plist, []byte(body), 0o644); err != nil {
		return err
	}

	// Hand the daemon over to launchd: stop a manually started one, replace any old job.
	if daemonAlive() {
		if resp, err := api("POST", "/stop", nil); err == nil {
			resp.Body.Close()
		}
		for i := 0; i < 50 && daemonAlive(); i++ {
			time.Sleep(100 * time.Millisecond)
		}
	}
	exec.Command("launchctl", "bootout", domain+"/"+launchLabel).Run()
	if out, err := exec.Command("launchctl", "bootstrap", domain, plist).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap failed: %s", strings.TrimSpace(string(out)))
	}
	if err := waitDaemon(); err != nil {
		return err
	}
	fmt.Printf("Autostart is on: ownserve and your apps start at login.\n  binary  %s\n", exe)
	return nil
}
