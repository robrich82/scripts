package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A redirect from https to http could send X-Plex-Token in cleartext, so the
// client refuses it before anything reaches the http listener. A 302 turns the
// PUT into a GET, so the PUT case also needs the downgrade named rather than
// the method change, whose advice would point at the http address.
func TestPlexHTTPClient_RefusesHTTPSDowngrade(t *testing.T) {
	var plaintextHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		plaintextHits.Add(1)
	}))
	t.Cleanup(plain.Close)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	client := newPlexHTTPClient()
	client.Transport = srv.Client().Transport
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+"/library/sections", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Plex-Token", secretToken)
		resp, err := client.Do(req)
		if n := plaintextHits.Load(); n != 0 {
			t.Errorf("%s: the http listener got %d requests", method, n)
		}
		if err == nil {
			_ = resp.Body.Close()
			t.Errorf("%s: Do succeeded; want the https→http redirect refused", method)
			continue
		}
		if !strings.Contains(err.Error(), "refusing a redirect from https to http") {
			t.Errorf("%s: err = %v; want the downgrade named", method, err)
		}
	}
}

// Only leaving https is refused: an http PLEX_URL may still be sent to https,
// and an https one to https on the same host keeps the token.
func TestPlexHTTPClient_RedirectSchemeAllowed(t *testing.T) {
	check := newPlexHTTPClient().CheckRedirect
	viaOf := func(urls []string) []*http.Request {
		via := make([]*http.Request, 0, len(urls))
		for _, u := range urls {
			r, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, u, nil)
			via = append(via, r)
		}
		return via
	}
	// Each hop is checked against the original request: an http origin may
	// return to http after an https hop.
	for _, chain := range [][]string{
		{"http://plex.local:32400/a", "https://plex.local:32400/a"},
		{"http://plex.local:32400/a", "http://plex.local:32400/b"},
		{"https://plex.local:32400/a", "https://plex.local:32400/b"},
		{"http://plex.local:32400/a", "https://plex.local:32400/b", "http://plex.local:32400/c"},
	} {
		next, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, chain[len(chain)-1], nil)
		next.Header.Set("X-Plex-Token", secretToken)
		if err := check(next, viaOf(chain[:len(chain)-1])); err != nil {
			t.Errorf("%v: err = %v; want it followed", chain, err)
		}
		if got := next.Header.Get("X-Plex-Token"); got != secretToken {
			t.Errorf("%v: X-Plex-Token = %q; want it kept on the same host", chain, got)
		}
	}
	// An https origin refuses http at any hop, on any host.
	for _, chain := range [][]string{
		{"https://plex.local:32400/a", "http://plex.local:32400/a"},
		{"https://plex.local:32400/a", "https://other.local/b", "http://other.local/c"},
		{"https://plex.local:32400/a", "https://other.local/b", "http://plex.local:32400/c"},
	} {
		next, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, chain[len(chain)-1], nil)
		if err := check(next, viaOf(chain[:len(chain)-1])); err == nil {
			t.Errorf("%v was followed; want it refused", chain)
		}
	}
}
