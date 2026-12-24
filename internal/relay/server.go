package relay

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Server struct {
	tls     *tls.Config
	token   string
	mu      sync.Mutex
	hosts   map[string]*relaySession
	pending map[string]chan net.Conn // visitors waiting for their device connection
}

type relaySession struct {
	device string
	mu     sync.Mutex // one writer at a time
	conn   net.Conn
}

func (s *relaySession) send(line string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := io.WriteString(s.conn, line+"\n")
	return err
}

func NewServer(cert tls.Certificate, token string) *Server {
	return &Server{
		tls:     &tls.Config{Certificates: []tls.Certificate{cert}},
		token:   token,
		hosts:   map[string]*relaySession{},
		pending: map[string]chan net.Conn{},
	}
}

func (s *Server) Serve(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

func (s *Server) handle(c net.Conn) {
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	name, hello := peekServerName(c)
	c.SetReadDeadline(time.Time{})
	if name == Name {
		// Hand the bytes already read back to the real handshake.
		s.device(tls.Server(&replayConn{Conn: c, r: io.MultiReader(bytes.NewReader(hello), c)}, s.tls))
		return
	}
	defer c.Close()
	s.mu.Lock()
	sess := s.hosts[name]
	s.mu.Unlock()
	if sess == nil {
		return
	}

	id := RandomHex(8)
	ch := make(chan net.Conn, 1)
	s.mu.Lock()
	s.pending[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		select {
		case late := <-ch:
			late.Close()
		default:
		}
	}()
	if sess.send("open "+id+" "+c.RemoteAddr().String()) != nil {
		return
	}
	select {
	case dev := <-ch:
		defer dev.Close()
		if _, err := dev.Write(hello); err != nil {
			return
		}
		join(c, dev)
	case <-time.After(10 * time.Second):
	}
}

// peekServerName reads the visitor's first TLS message without answering it, and returns
// the hostname in it plus the bytes read. A handshake that is made to fail on purpose is
// the standard-library way to parse that message.
func peekServerName(c net.Conn) (name string, read []byte) {
	var buf bytes.Buffer
	tls.Server(peekConn{io.TeeReader(c, &buf)}, &tls.Config{
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			name = strings.ToLower(h.ServerName)
			return nil, errors.New("peek only")
		},
	}).Handshake()
	return name, buf.Bytes()
}

// peekConn lets the throwaway handshake read but never reach the visitor.
type peekConn struct{ r io.Reader }

func (p peekConn) Read(b []byte) (int, error) { return p.r.Read(b) }

func (p peekConn) Write(b []byte) (int, error) { return len(b), nil }

func (p peekConn) Close() error { return nil }

func (p peekConn) LocalAddr() net.Addr { return nil }

func (p peekConn) RemoteAddr() net.Addr { return nil }

func (p peekConn) SetDeadline(time.Time) error { return nil }

func (p peekConn) SetReadDeadline(time.Time) error { return nil }

func (p peekConn) SetWriteDeadline(time.Time) error { return nil }

type replayConn struct {
	net.Conn
	r io.Reader
}

func (c *replayConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// join copies both ways and passes on each side's end-of-stream.
func join(a, b net.Conn) {
	done := make(chan struct{}, 2)
	half := func(dst, src net.Conn) {
		io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		} else {
			dst.Close()
		}
		done <- struct{}{}
	}
	go half(a, b)
	go half(b, a)
	<-done
	<-done
}

func readLine(c net.Conn) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for len(line) < 512 {
		if _, err := c.Read(b); err != nil {
			return "", err
		}
		if b[0] == '\n' {
			return string(line), nil
		}
		line = append(line, b[0])
	}
	return "", errors.New("line too long")
}

// device handles a connection from a ownserve device: its control channel, or the answer
// to one "open".
func (s *Server) device(c net.Conn) {
	c.SetDeadline(time.Now().Add(10 * time.Second))
	line, err := readLine(c)
	f := strings.Fields(line)
	if err != nil || len(f) != 3 || subtle.ConstantTimeCompare([]byte(f[1]), []byte(s.token)) != 1 {
		io.WriteString(c, "denied\n")
		c.Close()
		return
	}
	c.SetDeadline(time.Time{})
	switch f[0] {
	case "data":
		s.mu.Lock()
		ch := s.pending[f[2]]
		if ch != nil {
			delete(s.pending, f[2])
			ch <- c // the waiting visitor closes it
		}
		s.mu.Unlock()
		if ch == nil {
			c.Close()
		}
	case "control":
		s.control(&relaySession{device: f[2], conn: c})
	default:
		c.Close()
	}
}

func (s *Server) control(sess *relaySession) {
	drop := func() {
		for h, o := range s.hosts {
			if o == sess {
				delete(s.hosts, h)
			}
		}
	}
	defer func() {
		sess.conn.Close()
		s.mu.Lock()
		drop()
		s.mu.Unlock()
	}()
	sess.send("ok")
	r := bufio.NewReader(sess.conn)
	for {
		// The device repeats its address list every 20 seconds; silence means it is gone.
		sess.conn.SetReadDeadline(time.Now().Add(time.Minute))
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "hosts" {
			continue
		}
		taken := []string{"taken"}
		s.mu.Lock()
		drop()
		for _, h := range f[1:] {
			// The same device reconnecting replaces its own stale session.
			if o := s.hosts[h]; o != nil && o.device != sess.device {
				taken = append(taken, h)
			} else {
				s.hosts[h] = sess
			}
		}
		s.mu.Unlock()
		sess.send(strings.Join(taken, " "))
	}
}

// Run is `ownserve relay run`, started by systemd on the server.
func Run(dir string) error {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "relay.crt"), filepath.Join(dir, "relay.key"))
	if err != nil {
		return err
	}
	token, err := os.ReadFile(filepath.Join(dir, "relay.token"))
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", ":443")
	if err != nil {
		return err
	}
	plain, err := net.Listen("tcp", ":80")
	if err != nil {
		return err
	}
	go (&http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusMovedPermanently)
	})}).Serve(plain)
	fmt.Println("ownserve relay listening on :443 and :80")
	return NewServer(cert, strings.TrimSpace(string(token))).Serve(ln)
}
