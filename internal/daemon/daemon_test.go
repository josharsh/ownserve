package daemon

import "testing"

func TestValidHost(t *testing.T) {
	for host, want := range map[string]bool{
		"app.example.com":   true,
		"example.com":       true,
		"a.b.example.co.in": true,
		"localhost":         false,
		"-bad.example.com":  false,
		"app.example.com/":  false,
		"*.example.com":     false,
		"":                  false,
	} {
		if got := validHost.MatchString(host); got != want {
			t.Errorf("validHost(%q) = %v, want %v", host, got, want)
		}
	}
}
