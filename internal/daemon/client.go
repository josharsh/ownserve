package daemon

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/josharsh/ownserve/internal/paths"
)

var client = &http.Client{Transport: &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", paths.SockPath())
	},
}}

func API(method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, "http://ownserve"+path, body)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, errors.New(strings.TrimSpace(string(msg)))
	}
	return resp, nil
}

func Alive() bool {
	resp, err := API("GET", "/apps", nil)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}
