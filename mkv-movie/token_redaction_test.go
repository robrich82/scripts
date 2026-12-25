package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const secretToken = "s3cret-token"

// plexTokenServer fails the test if a request carries the token in its URL or
// lacks it in the X-Plex-Token header.
func plexTokenServer(t *testing.T, requests *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		if strings.Contains(r.URL.RawQuery, secretToken) || r.URL.Query().Has("X-Plex-Token") {
			t.Errorf("%s %s: token in URL", r.Method, r.URL)
		}
		if got := r.Header.Get("X-Plex-Token"); got != secretToken {
			t.Errorf("%s %s: X-Plex-Token header = %q", r.Method, r.URL.Path, got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"MediaContainer":{}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// closedServerURL returns the URL of a server that is no longer listening, so
// requests to it fail in the transport with a *url.Error.
func closedServerURL() string {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv.URL
}

func TestPlexMovieClient_SendsTokenInHeader(t *testing.T) {
	requests := 0
	c := newHTTPPlexMovieClient(plexTokenServer(t, &requests).URL, secretToken)
	_, _ = c.FindMovieByTMDBID(t.Context(), "12345")
	if err := c.SetContentRating(t.Context(), "77", NZRating("M")); err != nil {
		t.Errorf("SetContentRating: %v", err)
	}
	if err := c.plexSetStream(t.Context(), 5, "audioStreamID", 9); err != nil {
		t.Errorf("plexSetStream: %v", err)
	}
	if requests < 3 {
		t.Errorf("server got %d requests, want at least 3", requests)
	}
}

func TestPlexMovieClient_TransportErrorOmitsToken(t *testing.T) {
	c := newHTTPPlexMovieClient(closedServerURL(), secretToken)
	_, getErr := c.FindMovieByTMDBID(t.Context(), "12345")
	putErr := c.SetContentRating(t.Context(), "77", NZRating("M"))
	streamErr := c.plexSetStream(t.Context(), 5, "audioStreamID", 9)
	for _, err := range []error{getErr, putErr, streamErr} {
		if err == nil {
			t.Fatal("expected a connection error")
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Errorf("error leaks the token: %v", err)
		}
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection refused")
}

func TestTMDBMovieSource_TransportErrorOmitsAPIKey(t *testing.T) {
	src := &tmdbMovieSource{apiKey: secretToken, httpClient: &http.Client{Transport: failingTransport{}}}
	_, searchErr := src.SearchMovieID(t.Context(), "Heat", "1995")
	_, certErr := src.nzCertification(t.Context(), "949")
	_, detailErr := src.GetMovieDetails(t.Context(), "949")
	for _, err := range []error{searchErr, certErr, detailErr} {
		if err == nil {
			t.Fatal("expected a transport error")
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Errorf("error leaks the API key: %v", err)
		}
		if !strings.Contains(err.Error(), "api_key=REDACTED") {
			t.Errorf("error = %v, want the URL kept with api_key=REDACTED", err)
		}
	}
}

// Go forwards custom headers on a redirect to another host, so the Plex client
// must drop X-Plex-Token itself; a same-host redirect keeps it.
func TestPlexMovieClient_RedirectToOtherHostDropsToken(t *testing.T) {
	otherRequests := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherRequests++
		if got := r.Header.Get("X-Plex-Token"); got != "" {
			t.Errorf("other host got X-Plex-Token %q", got)
		}
		fmt.Fprint(w, `{"MediaContainer":{}}`)
	}))
	t.Cleanup(other.Close)
	sameHostTokens := []string{}
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/same") {
			http.Redirect(w, r, "/same"+r.URL.RequestURI(), http.StatusFound)
			return
		}
		sameHostTokens = append(sameHostTokens, r.Header.Get("X-Plex-Token"))
		http.Redirect(w, r, other.URL+strings.TrimPrefix(r.URL.RequestURI(), "/same"), http.StatusFound)
	}))
	t.Cleanup(plex.Close)

	_, _ = newHTTPPlexMovieClient(plex.URL, secretToken).FindMovieByTMDBID(t.Context(), "12345")
	if len(sameHostTokens) == 0 || sameHostTokens[0] != secretToken {
		t.Errorf("same-host redirect tokens = %q, want %q kept", sameHostTokens, secretToken)
	}
	if otherRequests == 0 {
		t.Error("the redirect to the other host was not followed")
	}
}

// IDs come from prompts and caches; one that breaks url.Parse or adds its own
// query must not let the key through.
func TestTMDBMovieSource_OddIDOmitsAPIKey(t *testing.T) {
	for _, id := range []string{"12%zz", "1399?x=1", "1399#x"} {
		src := &tmdbMovieSource{apiKey: secretToken, httpClient: &http.Client{Transport: failingTransport{}}}
		_, err := src.GetMovieDetails(t.Context(), id)
		if err == nil {
			t.Fatalf("id %q: expected an error", id)
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Errorf("id %q: error leaks the API key: %v", id, err)
		}
		if !strings.Contains(err.Error(), "api_key=REDACTED") {
			t.Errorf("id %q: error = %v, want the URL kept with api_key=REDACTED", id, err)
		}
	}
}

func TestHistoryClients_SendTokenInHeader(t *testing.T) {
	requests := 0
	srv := plexTokenServer(t, &requests)
	c := newHTTPPlexMovieClient(srv.URL, secretToken)
	if _, err := c.Accounts(t.Context()); err != nil {
		t.Errorf("Accounts: %v", err)
	}
	if _, err := c.WatchHistory(t.Context(), 1); err != nil {
		t.Errorf("WatchHistory: %v", err)
	}
	if err := c.DeleteHistory(t.Context(), historyKeyPrefix+"1"); err != nil {
		t.Errorf("DeleteHistory: %v", err)
	}
	_, _ = newPlexTVClient(srv.URL, srv.URL, secretToken).User(t.Context()) // no username in the reply
	if requests != 4 {
		t.Errorf("server got %d requests, want 4", requests)
	}
}

func TestHistoryClients_TransportErrorOmitsToken(t *testing.T) {
	c := newHTTPPlexMovieClient(closedServerURL(), secretToken)
	_, accountsErr := c.Accounts(t.Context())
	_, historyErr := c.WatchHistory(t.Context(), 1)
	_, userErr := newPlexTVClient(closedServerURL(), closedServerURL(), secretToken).User(t.Context())
	for _, err := range []error{accountsErr, historyErr, c.DeleteHistory(t.Context(), historyKeyPrefix+"1"), userErr} {
		if err == nil {
			t.Fatal("expected a connection error")
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Errorf("error leaks the token: %v", err)
		}
	}
}

func TestPlexTVGraphQL_TransportErrorOmitsToken(t *testing.T) {
	c := newPlexTVClient(closedServerURL(), closedServerURL(), secretToken)
	_, historyErr := c.CloudHistoryPage(t.Context(), "u-1", "")
	for _, err := range []error{historyErr, c.RemoveActivity(t.Context(), "e1")} {
		if err == nil {
			t.Fatal("expected a connection error")
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Errorf("error leaks the token: %v", err)
		}
	}
}

// plex.tv's API doesn't redirect, so its client follows no redirect: a 307
// would resend the removal to another host without its token, where a reply
// of true proves nothing, and a 302 would resend it as a GET.
func TestPlexTVClient_RefusesRedirects(t *testing.T) {
	otherHits := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits++
		fmt.Fprint(w, `{"data":{"removeActivity":true}}`)
	}))
	t.Cleanup(other.Close)
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusFound, http.StatusMovedPermanently} {
		plexTV := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+r.URL.Path+"?X-Plex-Token="+secretToken, status)
		}))
		c := newPlexTVClient(plexTV.URL, plexTV.URL, secretToken)
		if err := c.RemoveActivity(t.Context(), "e1"); err == nil || !strings.Contains(err.Error(), "refusing to follow it") || strings.Contains(err.Error(), "PLEX_URL") {
			t.Errorf("%d: RemoveActivity err = %v; want the redirect refused", status, err)
		} else if strings.Contains(err.Error(), secretToken) {
			t.Errorf("%d: RemoveActivity err = %v; prints the token from the redirect's query", status, err)
		}
		if _, err := c.CloudHistoryPage(t.Context(), "u-1", ""); err == nil || !strings.Contains(err.Error(), "refusing to follow it") {
			t.Errorf("%d: CloudHistoryPage err = %v; want the redirect refused", status, err)
		}
		if _, err := c.User(t.Context()); err == nil || !strings.Contains(err.Error(), "refusing to follow it") || strings.Contains(err.Error(), secretToken) {
			t.Errorf("%d: User err = %v; want the redirect refused, not a 401, without the token", status, err)
		}
		plexTV.Close()
	}
	if otherHits != 0 {
		t.Errorf("the redirect target got %d requests", otherHits)
	}
}

// A redirect with no Location, or only a query, says so rather than naming
// an empty address.
func TestPlexTVClient_RedirectWithoutAddress(t *testing.T) {
	for loc, want := range map[string]string{
		"":                             "/api to no address; refusing to follow it",
		"?X-Plex-Token=" + secretToken: "/api to an address with only a query, fragment or user info; refusing to follow it",
	} {
		plexTV := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if loc != "" {
				w.Header().Set("Location", loc)
			}
			w.WriteHeader(http.StatusFound)
		}))
		err := newPlexTVClient(plexTV.URL, plexTV.URL, secretToken).RemoveActivity(t.Context(), "e1")
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), secretToken) {
			t.Errorf("Location %q: err = %v; want %q", loc, err, want)
		}
		plexTV.Close()
	}
}

// A Location plex.tv's client can't parse is never printed, query and all.
func TestPlexTVClient_UnparseableRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://elsewhere.example/%zz?X-Plex-Token="+secretToken)
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	c := newPlexTVClient(srv.URL, srv.URL, secretToken)
	_, userErr := c.User(t.Context())
	for name, err := range map[string]error{"User": userErr, "RemoveActivity": c.RemoveActivity(t.Context(), "e1")} {
		if err == nil || !strings.Contains(err.Error(), "refusing to follow it") || strings.Contains(err.Error(), secretToken) {
			t.Errorf("%s err = %v; want the redirect refused without the token", name, err)
		}
	}
}
