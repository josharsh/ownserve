// Package dns looks names up through public resolvers over HTTPS, so that checking a
// name before it exists does not poison this machine's own DNS cache.
package dns

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

type Answer struct {
	Status int
	Answer []struct {
		Type int
		Data string
	}
}

var (
	resolvers    = []string{"https://1.1.1.1/dns-query", "https://8.8.8.8/resolve"}
	lastResolver atomic.Int32
)

// Lookup asks a public resolver over HTTPS: Cloudflare's, or Google's when that one
// can't be reached (some networks block 1.1.1.1). Both give the same JSON.
func Lookup(recordType, name string) (a Answer, err error) {
	query := "?type=" + recordType + "&name=" + url.QueryEscape(name)
	first := int(lastResolver.Load())
	for i := range resolvers {
		n := (first + i) % len(resolvers)
		var req *http.Request
		if req, err = http.NewRequest("GET", resolvers[n]+query, nil); err != nil {
			return a, err
		}
		req.Header.Set("Accept", "application/dns-json")
		var resp *http.Response
		if resp, err = dohClient.Do(req); err != nil {
			continue
		}
		err = json.NewDecoder(resp.Body).Decode(&a)
		resp.Body.Close()
		if err == nil {
			lastResolver.Store(int32(n)) // start here next time instead of timing out again
			return a, nil
		}
	}
	return a, err
}

func PublicIP(host string) string {
	a, _ := Lookup("A", host)
	for _, r := range a.Answer {
		if r.Type == 1 {
			return r.Data
		}
	}
	return ""
}

func PointsTo(host, ip string) bool {
	a, _ := Lookup("A", host)
	for _, r := range a.Answer {
		if r.Type == 1 && r.Data == ip {
			return true
		}
	}
	return false
}

var dohClient = &http.Client{Timeout: 4 * time.Second}
