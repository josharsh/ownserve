package runner

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

func FreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func PortOpen(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", port), 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func WaitPort(port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if PortOpen(port) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

type Proc struct {
	Port    int
	mu      sync.Mutex
	cmd     *exec.Cmd
	stopped bool
}

// StartProc runs command with $PORT set and restarts it whenever it exits, until stop().
func StartProc(dir, command string, port int, logw io.Writer) *Proc {
	p := &Proc{Port: port}
	go func() {
		for {
			cmd := exec.Command("sh", "-c", command)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), fmt.Sprintf("PORT=%d", port), "NODE_ENV=production")
			cmd.Stdout, cmd.Stderr = logw, logw
			// Own process group, so stop() can kill npm *and* the node child it spawned.
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

			p.mu.Lock()
			if p.stopped {
				p.mu.Unlock()
				return
			}
			err := cmd.Start()
			p.cmd = cmd
			p.mu.Unlock()
			if err == nil {
				err = cmd.Wait()
			}

			p.mu.Lock()
			stopped := p.stopped
			p.mu.Unlock()
			if stopped {
				return
			}
			fmt.Fprintf(logw, "[ownserve] process exited (%v), restarting in 2s\n", err)
			time.Sleep(2 * time.Second)
		}
	}()
	return p
}

func (p *Proc) Stop() {
	p.mu.Lock()
	p.stopped = true
	cmd := p.cmd
	p.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	pgid := cmd.Process.Pid
	syscall.Kill(-pgid, syscall.SIGTERM) // negative pid = the whole process group
	time.AfterFunc(5*time.Second, func() { syscall.Kill(-pgid, syscall.SIGKILL) })
}
