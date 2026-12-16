package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A redirect from https to http on the same host would send X-Plex-Token in
// cleartext, so the client refuses it before following it.
func TestPlexHTTPClient_RefusesHTTPSDowngrade(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+srv.Listener.Addr().String()+r.URL.RequestURI(), http.StatusFound)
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
	prev, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, "https://plex.local:32400/a", nil)
	next, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://plex.local:32400/a", nil)
	if err := check(next, []*http.Request{prev}); err == nil {
		t.Error("https → http on the same host was followed; want it refused")
	}
}
