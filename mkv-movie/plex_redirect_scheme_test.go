package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A redirect from https to http would send X-Plex-Token in cleartext, so the
// client refuses it before anything reaches the http listener.
func TestPlexHTTPClient_RefusesHTTPSDowngrade(t *testing.T) {
	plaintextHits := 0
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		plaintextHits++
	}))
	t.Cleanup(plain.Close)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	client := newPlexHTTPClient()
	client.Transport = srv.Client().Transport
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/library/sections", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Plex-Token", secretToken)
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("Do succeeded; want the https→http redirect refused")
	}
	if !strings.Contains(err.Error(), "refusing a redirect from https to http") {
		t.Errorf("err = %v; want the downgrade named", err)
	}
	if plaintextHits != 0 {
		t.Errorf("the http listener got %d requests", plaintextHits)
	}
}

// Only leaving https is refused: an http PLEX_URL may still be sent to https,
// and an https one to https on the same host keeps the token.
func TestPlexHTTPClient_RedirectSchemeAllowed(t *testing.T) {
	check := newPlexHTTPClient().CheckRedirect
	for _, tc := range []struct{ from, to string }{
		{"http://plex.local:32400/a", "https://plex.local:32400/a"},
		{"http://plex.local:32400/a", "http://plex.local:32400/b"},
		{"https://plex.local:32400/a", "https://plex.local:32400/b"},
	} {
		prev, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, tc.from, nil)
		next, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, tc.to, nil)
		next.Header.Set("X-Plex-Token", secretToken)
		if err := check(next, []*http.Request{prev}); err != nil {
			t.Errorf("%s → %s: err = %v; want it followed", tc.from, tc.to, err)
		}
		if got := next.Header.Get("X-Plex-Token"); got != secretToken {
			t.Errorf("%s → %s: X-Plex-Token = %q; want it kept on the same host", tc.from, tc.to, got)
		}
	}
	// Each hop is checked against the original request, so an https origin
	// refuses http at any hop, on any host.
	for _, chain := range [][]string{
		{"https://plex.local:32400/a", "http://plex.local:32400/a"},
		{"https://plex.local:32400/a", "https://other.local/b", "http://other.local/c"},
		{"https://plex.local:32400/a", "https://other.local/b", "http://plex.local:32400/c"},
	} {
		via := make([]*http.Request, 0, len(chain)-1)
		for _, u := range chain[:len(chain)-1] {
			r, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, u, nil)
			via = append(via, r)
		}
		next, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, chain[len(chain)-1], nil)
		if err := check(next, via); err == nil {
			t.Errorf("%v was followed; want it refused", chain)
		}
	}
}
