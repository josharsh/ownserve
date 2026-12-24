package tunnel

import (
	"strings"
	"testing"
)

func TestParseTunnelLine(t *testing.T) {
	cases := []struct{ name, via, line, url, problem string }{
		{"cloudflare banner", "cloudflare", "2026-12-15T09:33:00Z INF |  https://beginner-toxic-physicians-berry.trycloudflare.com   |", "https://beginner-toxic-physicians-berry.trycloudflare.com", ""},
		{"cloudflare API host is not the app's URL", "cloudflare", `Post "https://api.trycloudflare.com/tunnel": timeout`, "", ""},
		{"tailscale on 443", "tailscale", "https://old-mac.tail1234.ts.net/", "https://old-mac.tail1234.ts.net", ""},
		{"tailscale on another port keeps the port", "tailscale", "https://old-mac.tail1234.ts.net:8443/", "https://old-mac.tail1234.ts.net:8443", ""},
		{"tailscale needs approval", "tailscale", "         https://login.tailscale.com/f/funnel?node=nABC", "", "https://login.tailscale.com/f/funnel?node=nABC"},
		{"tailscale port already in use", "tailscale", "2026/12/16 00:58:46 sending serve config: updating config: listener already exists for port 443", "", "listener already exists for port 443"},
		{"ngrok started", "ngrok", `{"lvl":"info","msg":"started tunnel","obj":"tunnels","addr":"http://127.0.0.1:51172","url":"https://calm-otter.ngrok-free.app"}`, "https://calm-otter.ngrok-free.app", ""},
		{"ngrok local web UI is not the app's URL", "ngrok", `{"lvl":"info","msg":"starting web service","addr":"127.0.0.1:4040"}`, "", ""},
		{"ngrok bad token", "ngrok", `{"lvl":"eror","msg":"session closing","err":"authentication failed: The authtoken is invalid.\nYour authtoken: 2abcSECRET\n\nERR_NGROK_107"}`, "", "ERR_NGROK_107"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u, problem := parseTunnelLine(c.via, c.line)
			if u != c.url {
				t.Errorf("url %q, want %q", u, c.url)
			}
			if (problem == "") != (c.problem == "") || !strings.Contains(problem, c.problem) {
				t.Errorf("problem %q, want one containing %q", problem, c.problem)
			}
			if strings.Contains(problem, "SECRET") {
				t.Errorf("problem leaks the authtoken: %q", problem)
			}
		})
	}
}
