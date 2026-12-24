// Package cli is the ownserve command line. Each command talks to the daemon over its
// Unix socket, starting it first when it is not running.
package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/josharsh/ownserve/internal/daemon"
	"github.com/josharsh/ownserve/internal/paths"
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

func Main() {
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
		err = daemon.Run()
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

func waitDaemon() error {
	for i := 0; i < 50; i++ {
		if daemon.Alive() {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("the daemon did not start — see %s", filepath.Join(paths.Home, "daemon.log"))
}

// ensureDaemon starts the daemon in the background if it isn't running.
func ensureDaemon() error {
	if daemon.Alive() {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(paths.Home, 0o755); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(paths.Home, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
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
