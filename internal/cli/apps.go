package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"text/tabwriter"
	"time"

	"github.com/josharsh/ownserve/internal/daemon"
)

func cmdLs() error {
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
	resp, err := daemon.API("GET", "/logs?name="+url.QueryEscape(name)+follow, nil)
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
	resp, err := daemon.API("POST", "/rm?name="+url.QueryEscape(args[0]), nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	fmt.Printf("Removed %s\n", args[0])
	return nil
}

func cmdStop() error {
	if !daemon.Alive() {
		fmt.Println("ownserve is not running.")
		return nil
	}
	if resp, err := daemon.API("POST", "/stop", nil); err == nil {
		resp.Body.Close()
	}
	for i := 0; i < 50 && daemon.Alive(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Println("Stopped. Your apps come back on the next ownserve command.")
	return nil
}
