package cli

import (
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/josharsh/ownserve/internal/daemon"
	"github.com/josharsh/ownserve/internal/paths"
)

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
	if err := os.MkdirAll(paths.Home, 0o755); err != nil {
		return err
	}
	logPath := html.EscapeString(filepath.Join(paths.Home, "daemon.log"))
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
	if daemon.Alive() {
		if resp, err := daemon.API("POST", "/stop", nil); err == nil {
			resp.Body.Close()
		}
		for i := 0; i < 50 && daemon.Alive(); i++ {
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
