package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

// Own-server hosting: the developer's VPS is only a front door.
//
//	visitor -> VPS :443 (reads the hostname, cannot decrypt) -> device (HTTPS ends here) -> app
//
// The device dials out to the VPS and keeps a control connection open. For each visitor
// the relay sends "open <id> <visitor address>" down it; the device answers with a new
// connection that says "data <key> <id>", and the relay joins the two. The certificate
// for each address is issued to the device, so the VPS stores nothing worth stealing.

// relayName is the TLS server name a device uses to reach the relay itself.
const relayName = "relay.ownserve"

// Relay is written by `ownserve relay setup` and read by the daemon.
type Relay struct {
	Address string `json:"address"` // the server's public IP
	SSH     string `json:"ssh"`
	Token   string `json:"token"`  // shared key: proves a device may use the relay
	Cert    string `json:"cert"`   // the relay's own certificate, the only one devices trust
	Device  string `json:"device"` // lets a reconnecting device take its addresses back at once
}

func relayPath() string { return filepath.Join(home, "relay.json") }

func loadRelay() (r Relay, ok bool) {
	raw, err := os.ReadFile(relayPath())
	if err != nil || json.Unmarshal(raw, &r) != nil {
		return Relay{}, false
	}
	return r, true
}

func (r Relay) dialAddr() string {
	if _, _, err := net.SplitHostPort(r.Address); err == nil {
		return r.Address
	}
	return net.JoinHostPort(r.Address, "443")
}

func (r Relay) dial() (net.Conn, error) {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(r.Cert))
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: &tls.Config{ServerName: relayName, RootCAs: pool}}
	return d.Dial("tcp", r.dialAddr())
}

func randomHex(n int) string {
	b := make([]byte, n)
	crand.Read(b)
	return hex.EncodeToString(b)
}

// ---- the relay, on the server ----

type relayServer struct {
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

func newRelayServer(cert tls.Certificate, token string) *relayServer {
	return &relayServer{
		tls:     &tls.Config{Certificates: []tls.Certificate{cert}},
		token:   token,
		hosts:   map[string]*relaySession{},
		pending: map[string]chan net.Conn{},
	}
}

func (s *relayServer) serve(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

func (s *relayServer) handle(c net.Conn) {
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	name, hello := peekServerName(c)
	c.SetReadDeadline(time.Time{})
	if name == relayName {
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

	id := randomHex(8)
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

func (p peekConn) Read(b []byte) (int, error)       { return p.r.Read(b) }
func (p peekConn) Write(b []byte) (int, error)      { return len(b), nil }
func (p peekConn) Close() error                     { return nil }
func (p peekConn) LocalAddr() net.Addr              { return nil }
func (p peekConn) RemoteAddr() net.Addr             { return nil }
func (p peekConn) SetDeadline(time.Time) error      { return nil }
func (p peekConn) SetReadDeadline(time.Time) error  { return nil }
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
func (s *relayServer) device(c net.Conn) {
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

func (s *relayServer) control(sess *relaySession) {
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

// runRelay is `ownserve relay run`, started by systemd on the server.
func runRelay(dir string) error {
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
	return newRelayServer(cert, strings.TrimSpace(string(token))).serve(ln)
}

// ---- the device side ----

// relayClient keeps the control connection open and is the net.Listener on which
// visitors arrive.
type relayClient struct {
	cfg   Relay
	conns chan net.Conn
	done  chan struct{}

	mu      sync.Mutex
	hosts   []string
	taken   map[string]bool // addresses another device on the relay already serves
	ctl     net.Conn
	up      bool
	problem string
}

func startRelayClient(cfg Relay) *relayClient {
	rc := &relayClient{cfg: cfg, conns: make(chan net.Conn), done: make(chan struct{})}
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

func (rc *relayClient) session() error {
	c, err := rc.cfg.dial()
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
func (rc *relayClient) sendHosts() {
	if rc.up {
		rc.ctl.SetWriteDeadline(time.Now().Add(10 * time.Second))
		io.WriteString(rc.ctl, "hosts "+strings.Join(rc.hosts, " ")+"\n")
	}
}

func (rc *relayClient) setHosts(hosts []string) {
	rc.mu.Lock()
	rc.hosts = hosts
	rc.sendHosts()
	rc.mu.Unlock()
}

// status reports why an address is not reachable through the relay, or "".
func (rc *relayClient) status(host string) (problem string) {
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

func (rc *relayClient) open(id, visitor string) {
	c, err := rc.cfg.dial()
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

func (rc *relayClient) Accept() (net.Conn, error) {
	select {
	case c := <-rc.conns:
		return c, nil
	case <-rc.done:
		return nil, net.ErrClosed
	}
}

func (rc *relayClient) Close() error {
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

func (rc *relayClient) Addr() net.Addr { return &net.TCPAddr{} }

// ---- daemon side ----

// certManager gets and renews a Let's Encrypt certificate for each relay address.
// Let's Encrypt checks an address by connecting to it on port 443, which arrives here
// through the relay like any visitor, so the server needs no part in it.
func (d *daemon) certManager() *autocert.Manager {
	m := &autocert.Manager{
		Prompt: autocert.AcceptTOS,
		Cache:  autocert.DirCache(filepath.Join(home, "certs")),
		HostPolicy: func(_ context.Context, host string) error {
			d.mu.Lock()
			defer d.mu.Unlock()
			for _, a := range d.apps {
				if a.Via == "relay" && a.Host == host {
					return nil
				}
			}
			return fmt.Errorf("%s is not hosted here", host)
		},
	}
	// For Let's Encrypt's staging service or a test authority.
	if u := os.Getenv("OWNSERVE_ACME_URL"); u != "" {
		m.Client = &acme.Client{DirectoryURL: u}
		if ca, err := os.ReadFile(os.Getenv("OWNSERVE_ACME_CA")); err == nil {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(ca)
			m.Client.HTTPClient = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
		}
	}
	return m
}

// syncRelay keeps the connection to the relay only while some app uses it, and tells
// the relay which addresses belong to this device. Called with d.mu held.
func (d *daemon) syncRelay() {
	var hosts []string
	for _, a := range d.apps {
		if a.Via == "relay" {
			hosts = append(hosts, a.Host)
		}
	}
	if len(hosts) > 0 && d.relay == nil {
		cfg, ok := loadRelay()
		if !ok {
			return // watchRelay reports it
		}
		d.relay = startRelayClient(cfg)
		d.certs = d.certManager()
		d.relayFront = &http.Server{
			Handler:           d.routeHost("relay"),
			TLSConfig:         d.certs.TLSConfig(),
			ReadHeaderTimeout: 10 * time.Second,
			ErrorLog:          log.New(io.Discard, "", 0), // scanners fail handshakes all day
		}
		// Empty file names: the certificates come from TLSConfig.
		go d.relayFront.ServeTLS(d.relay, "", "")
	}
	if d.relay != nil {
		d.relay.setHosts(hosts)
	}
	if len(hosts) == 0 && d.relay != nil {
		d.relayFront.Close()
		d.relay.Close()
		d.relay, d.relayFront, d.certs = nil, nil, nil
	}
}

func pointsTo(host, ip string) bool {
	a, _ := lookup("A", host)
	for _, r := range a.Answer {
		if r.Type == 1 && r.Data == ip {
			return true
		}
	}
	return false
}

func recordHelp(host, ip string) string {
	return fmt.Sprintf("add this record where you bought the domain:  A  %s  →  %s", host, ip)
}

// watchRelay reports an app as public once the relay is connected, the address points
// at the relay, and its certificate is issued.
func (d *daemon) watchRelay(host string) *tunnel {
	t := &tunnel{via: "relay"}
	go func() {
		started := time.Now()
		certified := false
		var lastTry time.Time
		certProblem := ""
		for ; ; time.Sleep(3 * time.Second) {
			t.mu.Lock()
			stopped := t.stopped
			t.mu.Unlock()
			if stopped {
				return
			}
			d.mu.Lock()
			rc, certs := d.relay, d.certs
			d.mu.Unlock()

			// grace is how long a problem may last before it is shown as a failure.
			problem, grace := "", 20*time.Second
			switch cfg, ok := loadRelay(); {
			case !ok:
				problem, grace = "no relay is set up — run: ownserve relay setup root@your-server-ip", 0
			case rc == nil:
				problem = "connecting to your relay at " + cfg.Address
			case rc.status(host) != "":
				problem = rc.status(host)
			case certified:
			case !pointsTo(host, cfg.Address):
				// Time to add the record and for it to spread.
				problem, grace = host+" does not point to your relay yet — "+recordHelp(host, cfg.Address), 5*time.Minute
			case time.Since(lastTry) > 15*time.Minute: // Let's Encrypt allows 5 failures an hour
				lastTry = time.Now()
				// Ask as a modern browser would, so this is the certificate visitors get.
				hello := &tls.ClientHelloInfo{ServerName: host, CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256}}
				if _, err := certs.GetCertificate(hello); err != nil {
					certProblem = fmt.Sprintf("could not get a certificate for %s (trying again in 15 minutes): %v", host, err)
					fmt.Fprintln(os.Stderr, certProblem)
				} else {
					certified, certProblem = true, ""
				}
				problem, grace = certProblem, 0
			default:
				problem, grace = certProblem, 0
			}

			t.mu.Lock()
			if problem == "" {
				t.url, t.problem = "https://"+host, ""
			} else {
				t.url = ""
				if time.Since(started) > grace {
					t.problem = problem
				}
			}
			t.mu.Unlock()
		}
	}()
	return t
}

// ---- ownserve relay setup / rm ----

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
		return runRelay("/etc/ownserve")
	}
	return errors.New("usage: ownserve relay setup root@your-server-ip | ownserve relay rm")
}

var sshHost = regexp.MustCompile(`^(?:ssh://)?(?:[^@]+@)?\[?([^\]:/]+)\]?(?::\d+)?/?$`)

func onServer(dest, script string, stdin io.Reader) ([]byte, error) {
	cmd := exec.Command("ssh", dest, script)
	cmd.Stdin, cmd.Stderr = stdin, os.Stderr
	return cmd.Output()
}

// newRelayCert makes the relay's self-signed certificate. Devices trust exactly this
// one, so no certificate authority is involved.
func newRelayCert() (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: relayName},
		DNSNames:     []string{relayName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(crand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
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

	r := Relay{Address: address, SSH: dest, Device: randomHex(8)}
	if old, ok := loadRelay(); ok && old.Address == address {
		r.Device = old.Device
	}
	files := map[string][]byte{"ownserve": binary, "ownserve-relay.service": []byte(relayUnit)}
	if token, cert, found := strings.Cut(existing, "\n"); found && strings.Contains(cert, "BEGIN CERTIFICATE") {
		r.Token, r.Cert = strings.TrimSpace(token), cert
	} else {
		certPEM, keyPEM, err := newRelayCert()
		if err != nil {
			return err
		}
		r.Token, r.Cert = randomHex(24), string(certPEM)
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

	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	saved, _ := json.MarshalIndent(r, "", "  ")
	if err := os.WriteFile(relayPath(), saved, 0o600); err != nil {
		return err
	}
	c, err := r.dial()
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
	r, ok := loadRelay()
	if !ok {
		fmt.Println("No relay is set up.")
		return nil
	}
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
	for _, a := range apps {
		if a.Via == "relay" {
			return fmt.Errorf("%s still uses the relay — remove it with `ownserve rm %s` or redeploy it with another --via", a.Name, a.Name)
		}
	}
	if _, err := onServer(r.SSH, relayUninstall, nil); err != nil {
		fmt.Printf("Could not reach %s, so the relay is still installed there.\n", r.SSH)
	}
	if err := os.Remove(relayPath()); err != nil {
		return err
	}
	fmt.Printf("Removed the relay on %s. DNS records pointing at it stay until you delete them.\n", r.Address)
	return nil
}
