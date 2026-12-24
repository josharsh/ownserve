package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/josharsh/ownserve/internal/daemon"
	"github.com/josharsh/ownserve/internal/runner"
)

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
	go func() { pw.CloseWithError(runner.TarDir(abs, pw)) }()
	resp, err := daemon.API("POST", "/deploy?name="+url.QueryEscape(name)+"&via="+url.QueryEscape(via)+"&domain="+url.QueryEscape(address), pr)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var res daemon.DeployResult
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
