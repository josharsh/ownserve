package relay

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// Client keeps the control connection open and is the net.Listener on which
// visitors arrive.
type Client struct {
	cfg   Config
	conns chan net.Conn
	done  chan struct{}

	mu      sync.Mutex
	hosts   []string
	taken   map[string]bool // addresses another device on the relay already serves
	ctl     net.Conn
	up      bool
	problem string
}

func Connect(cfg Config) *Client {
	rc := &Client{cfg: cfg, conns: make(chan net.Conn), done: make(chan struct{})}
	go func() {
		delay := time.Second
		for {
			started := time.Now()
			err := rc.session()
			rc.mu.Lock()
			rc.up, rc.problem = false, err.Error()
			rc.mu.Unlock()
			if time.Since(started) > time.Minute {
				delay = time.Second
			}
			select {
			case <-rc.done:
				return
			case <-time.After(delay):
			}
			delay = min(delay*2, 30*time.Second)
		}
	}()
	return rc
}

func (rc *Client) session() error {
	c, err := rc.cfg.Dial()
	if err != nil {
		return fmt.Errorf("can't reach your relay at %s: %v", rc.cfg.Address, err)
	}
	defer c.Close()
	fmt.Fprintf(c, "control %s %s\n", rc.cfg.Token, rc.cfg.Device)
	r := bufio.NewReader(c)
	c.SetReadDeadline(time.Now().Add(15 * time.Second))
	if line, _ := r.ReadString('\n'); strings.TrimSpace(line) != "ok" {
		return errors.New("your relay did not accept this device's key — run `ownserve relay setup` again")
	}
	rc.mu.Lock()
	rc.ctl, rc.up, rc.problem = c, true, ""
	rc.sendHosts()
	rc.mu.Unlock()

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Second):
				rc.mu.Lock()
				rc.sendHosts()
				rc.mu.Unlock()
			}
		}
	}()
	for {
		c.SetReadDeadline(time.Now().Add(time.Minute))
		line, err := r.ReadString('\n')
		if err != nil {
			return fmt.Errorf("lost the connection to your relay at %s: %v", rc.cfg.Address, err)
		}
		f := strings.Fields(line)
		switch {
		case len(f) == 3 && f[0] == "open":
			go rc.open(f[1], f[2])
		case len(f) > 0 && f[0] == "taken":
			taken := map[string]bool{}
			for _, h := range f[1:] {
				taken[h] = true
			}
			rc.mu.Lock()
			rc.taken = taken
			rc.mu.Unlock()
		}
	}
}

// sendHosts is called with rc.mu held, which also keeps writes from interleaving.
func (rc *Client) sendHosts() {
	if rc.up {
		rc.ctl.SetWriteDeadline(time.Now().Add(10 * time.Second))
		io.WriteString(rc.ctl, "hosts "+strings.Join(rc.hosts, " ")+"\n")
	}
}

func (rc *Client) SetHosts(hosts []string) {
	rc.mu.Lock()
	rc.hosts = hosts
	rc.sendHosts()
	rc.mu.Unlock()
}

// Status reports why an address is not reachable through the relay, or "".
func (rc *Client) Status(host string) (problem string) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	switch {
	case !rc.up && rc.problem != "":
		return rc.problem
	case !rc.up:
		return "connecting to your relay at " + rc.cfg.Address
	case rc.taken[host]:
		return host + " is already served by another device on your relay"
	}
	return ""
}

func (rc *Client) open(id, visitor string) {
	c, err := rc.cfg.Dial()
	if err != nil {
		return
	}
	if _, err := fmt.Fprintf(c, "data %s %s\n", rc.cfg.Token, id); err != nil {
		c.Close()
		return
	}
	// Keep the visitor's own address, so apps and logs don't see the relay's.
	addr, _ := net.ResolveTCPAddr("tcp", visitor)
	select {
	case rc.conns <- visitorConn{c, addr}:
	case <-rc.done:
		c.Close()
	}
}

type visitorConn struct {
	net.Conn
	addr *net.TCPAddr
}

func (v visitorConn) RemoteAddr() net.Addr {
	if v.addr == nil {
		return v.Conn.RemoteAddr()
	}
	return v.addr
}

func (rc *Client) Accept() (net.Conn, error) {
	select {
	case c := <-rc.conns:
		return c, nil
	case <-rc.done:
		return nil, net.ErrClosed
	}
}

func (rc *Client) Close() error {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	select {
	case <-rc.done:
	default:
		close(rc.done)
		if rc.ctl != nil {
			rc.ctl.Close()
		}
	}
	return nil
}

func (rc *Client) Addr() net.Addr { return &net.TCPAddr{} }
