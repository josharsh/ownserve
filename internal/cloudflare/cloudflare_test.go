package cloudflare

import (
	"errors"
	"strings"
	"testing"
)

func TestHostFor(t *testing.T) {
	for want, ok := range map[string]bool{
		"example.com":            true,
		"www.example.com":        true,
		"WWW.Example.com":        true,
		"api.shop.example.com":   false, // not covered by the free certificate
		"evilexample.com":        false, // same ending, different domain
		"shop.other.com":         false,
		"*.example.com":          false,
		"example.com.attack.net": false,
	} {
		got, err := HostFor(want, "example.com")
		if (err == nil) != ok {
			t.Errorf("%s: err %v, want accepted=%v", want, err, ok)
		}
		if ok && got != strings.ToLower(want) {
			t.Errorf("%s became %q", want, got)
		}
	}
}

func TestRouteResult(t *testing.T) {
	cases := []struct {
		name, out string
		err       error
		want      string // "" means success
	}{
		{"added", "INF Added CNAME shop.example.com which will route to this tunnel tunnelID=6ff4", nil, ""},
		{"redeployed", "INF shop.example.com is already configured to route to your tunnel tunnelID=6ff4", nil, ""},
		{"record in use", "Failed to add route: code: 1003, reason: An A, AAAA, or CNAME record with that host already exists.", errors.New("exit status 1"), "won't replace it"},
		{"logged in to another domain", "INF Added CNAME shop.example.com.other.dev which will route to this tunnel", nil, "shop.example.com.other.dev"},
		{"network failure", "dial tcp: lookup api.cloudflare.com: no such host", errors.New("exit status 1"), "no such host"},
	}
	for _, c := range cases {
		err := routeResult("shop.example.com", c.out, c.err)
		if c.want == "" && err != nil {
			t.Errorf("%s: unexpected error %v", c.name, err)
		}
		if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: error %v, want one containing %q", c.name, err, c.want)
		}
	}
}
