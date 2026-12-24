// Package relay puts apps on the user's own domain through a server the user rents.
// The server is only a front door.
//
//	visitor -> server :443 (reads the hostname, cannot decrypt) -> device (HTTPS ends here) -> app
//
// The device dials out to the server and keeps a control connection open. For each
// visitor the server sends "open <id> <visitor address>" down it; the device answers
// with a new connection that says "data <key> <id>", and the server joins the two. The
// certificate for each address is issued to the device, so the server stores nothing
// worth stealing.
package relay

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/josharsh/ownserve/internal/paths"
)

// Name is the TLS server name a device uses to reach the relay itself.
const Name = "relay.ownserve"

// Config is written by `ownserve relay setup` and read by the daemon.
type Config struct {
	Address string `json:"address"` // the server's public IP
	SSH     string `json:"ssh"`
	Token   string `json:"token"`  // shared key: proves a device may use the relay
	Cert    string `json:"cert"`   // the relay's own certificate, the only one devices trust
	Device  string `json:"device"` // lets a reconnecting device take its addresses back at once
}

func Path() string { return filepath.Join(paths.Home, "relay.json") }

func Load() (r Config, ok bool) {
	raw, err := os.ReadFile(Path())
	if err != nil || json.Unmarshal(raw, &r) != nil {
		return Config{}, false
	}
	return r, true
}

func (r Config) dialAddr() string {
	if _, _, err := net.SplitHostPort(r.Address); err == nil {
		return r.Address
	}
	return net.JoinHostPort(r.Address, "443")
}

func (r Config) Dial() (net.Conn, error) {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(r.Cert))
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: &tls.Config{ServerName: Name, RootCAs: pool}}
	return d.Dial("tcp", r.dialAddr())
}

func RandomHex(n int) string {
	b := make([]byte, n)
	crand.Read(b)
	return hex.EncodeToString(b)
}

// NewCert makes the relay's self-signed certificate. Devices trust exactly this
// one, so no certificate authority is involved.
func NewCert() (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: Name},
		DNSNames:     []string{Name},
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
