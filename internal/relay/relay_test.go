package relay

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func startTestRelay(t *testing.T) Config {
	certPEM, keyPEM, err := NewCert()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go NewServer(cert, "right-key").Serve(ln)
	return Config{Address: ln.Addr().String(), Token: "right-key", Cert: string(certPEM), Device: "laptop"}
}

func waitStatus(t *testing.T, rc *Client, host, want string) {
	t.Helper()
	got := ""
	for i := 0; i < 100; i++ {
		if got = rc.Status(host); strings.Contains(got, want) && (want != "" || got == "") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("status of %s = %q, want it to contain %q", host, got, want)
}

func TestRelayCarriesVisitorsToTheDevice(t *testing.T) {
	cfg := startTestRelay(t)
	rc := Connect(cfg)
	defer rc.Close()
	rc.SetHosts([]string{"example.com"})
	waitStatus(t, rc, "example.com", "")

	// The device ends HTTPS itself: httptest's certificate is valid for example.com.
	site := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s saw %s", r.Host, r.RemoteAddr)
	}))
	site.Listener = rc
	site.StartTLS()
	defer site.Close()

	visitorAddr := ""
	client := site.Client()
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		c, err := net.Dial("tcp", cfg.Address)
		if err == nil {
			visitorAddr = c.LocalAddr().String()
		}
		return c, err
	}
	var body []byte
	for i := 0; i < 40; i++ { // the address list reaches the relay a moment after connecting
		resp, err := client.Get("https://example.com/")
		if err == nil {
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if want := "example.com saw " + visitorAddr; string(body) != want {
		t.Fatalf("got %q, want %q", body, want)
	}

	// An address no device registered is dropped without an answer.
	_, err := tls.Dial("tcp", cfg.Address, &tls.Config{ServerName: "other.example.com", InsecureSkipVerify: true})
	if err == nil {
		t.Fatal("the relay answered for an address nobody serves")
	}
}

func TestRelayRefusesAWrongKey(t *testing.T) {
	cfg := startTestRelay(t)
	cfg.Token = "wrong-key"
	rc := Connect(cfg)
	defer rc.Close()
	waitStatus(t, rc, "example.com", "did not accept this device's key")
}

func TestRelayAddressBelongsToTheFirstDevice(t *testing.T) {
	cfg := startTestRelay(t)
	laptop := Connect(cfg)
	defer laptop.Close()
	laptop.SetHosts([]string{"shop.example.com"})
	waitStatus(t, laptop, "shop.example.com", "")
	time.Sleep(200 * time.Millisecond) // let the relay record it

	other := cfg
	other.Device = "desktop"
	desktop := Connect(other)
	defer desktop.Close()
	desktop.SetHosts([]string{"shop.example.com", "blog.example.com"})
	waitStatus(t, desktop, "shop.example.com", "already served by another device")
	if p := desktop.Status("blog.example.com"); p != "" {
		t.Fatalf("blog.example.com is free, but got %q", p)
	}

	// The same device connecting again (after a network drop) keeps its address.
	again := Connect(cfg)
	defer again.Close()
	again.SetHosts([]string{"shop.example.com"})
	time.Sleep(500 * time.Millisecond)
	if p := again.Status("shop.example.com"); p != "" {
		t.Fatalf("the laptop lost its own address: %q", p)
	}
}
