package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

// httpTimeout bounds every outbound HTTP request in this tool so a hung
// connection (stalled TLS handshake, slow-loris response) can't freeze a whole
// batch run indefinitely.
const httpTimeout = 30 * time.Second

// ShowResult is a single entry from the TMDB TV search endpoint.
type ShowResult struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	FirstAirDate string `json:"first_air_date"`
}

// Episode holds metadata for a single TV episode from TMDB.
type Episode struct {
	EpisodeNumber int    `json:"episode_number"`
	Name          string `json:"name"`
	AirDate       string `json:"air_date"`
	Overview      string `json:"overview"`
}

// SeasonResult holds poster and episode list for a TMDB season.
type SeasonResult struct {
	PosterPath string    `json:"poster_path"`
	AirDate    string    `json:"air_date"`
	Episodes   []Episode `json:"episodes"`
}

// ShowSeason holds summary metadata for a single season as returned by
// the TMDB /tv/{id} endpoint's "seasons" array.
type ShowSeason struct {
	SeasonNumber int    `json:"season_number"`
	EpisodeCount int    `json:"episode_count"`
	AirDate      string `json:"air_date"`
	Name         string `json:"name"`
}

// ShowDetails holds top-level show metadata from TMDB.
type ShowDetails struct {
	PosterPath       string       `json:"poster_path"`
	FirstAirDate     string       `json:"first_air_date"`
	Name             string       `json:"name"`
	Seasons          []ShowSeason `json:"seasons"`
	OriginalLanguage string       `json:"original_language"`
}

// TMDBClient is the interface for all TMDB API calls made by this tool.
type TMDBClient interface {
	SearchTV(ctx context.Context, query string) ([]ShowResult, error)
	GetShow(ctx context.Context, id string) (ShowDetails, error)
	GetSeason(ctx context.Context, showID string, season int) (SeasonResult, error)
	// GetContentRatings returns the NZ content rating for a TV series.
	// Returns (RatingNone, nil) when no NZ rating is present in TMDB.
	GetContentRatings(ctx context.Context, showID string) (NZRating, error)
}

// httpTMDBClient is the production TMDBClient that makes real HTTP requests.
type httpTMDBClient struct {
	apiKey  string
	baseURL string
	client  *http.Client
}

// bodyReader returns a reader for resp.Body, transparently decompressing gzip.
// It checks the Content-Encoding header first, then falls back to detecting
// the gzip magic bytes (\x1f\x8b) for CDN responses that omit the header.
func bodyReader(resp *http.Response) (io.Reader, error) {
	if resp.Header.Get("Content-Encoding") == "gzip" {
		return gzip.NewReader(resp.Body)
	}
	br := bufio.NewReader(resp.Body)
	peek, err := br.Peek(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err // br reports it only once, so the caller's read wouldn't
	}
	if len(peek) == 2 && peek[0] == 0x1f && peek[1] == 0x8b {
		return gzip.NewReader(br)
	}
	return br, nil
}

func newHTTPTMDBClient(apiKey, baseURL string) *httpTMDBClient {
	return &httpTMDBClient{
		apiKey:  apiKey,
		baseURL: baseURL,
		client:  &http.Client{Timeout: httpTimeout},
	}
}

// errTMDBNotFound wraps a 404: TMDB has no such show or season, as opposed to
// a request that failed.
var errTMDBNotFound = errors.New("TMDB request failed: status 404 Not Found")

// getTMDB performs a GET and rejects non-2xx responses. TMDB answers errors
// (invalid api_key, rate-limit) with a JSON body that would otherwise decode
// into an empty struct — indistinguishable from a genuine "no data" result, and
// worse, that empty result then gets cached for the rest of the run.
func (c *httpTMDBClient) getTMDB(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(killContext(ctx), http.MethodGet, u, nil)
	if err != nil {
		return nil, redactAPIKey(err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, redactAPIKey(err)
	}
	if resp.StatusCode/100 != 2 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %s", errTMDBNotFound, string(snippet))
		}
		return nil, fmt.Errorf("TMDB request failed: status %s: %s", resp.Status, string(snippet))
	}
	return resp, nil
}

func (c *httpTMDBClient) SearchTV(ctx context.Context, query string) ([]ShowResult, error) {
	params := url.Values{"api_key": {c.apiKey}, "query": {query}, "include_adult": {"true"}}
	resp, err := c.getTMDB(ctx, c.baseURL+"/search/tv?"+params.Encode())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	r, err := bodyReader(resp)
	if err != nil {
		return nil, err
	}
	var data struct {
		Results []ShowResult `json:"results"`
	}
	if err := json.NewDecoder(r).Decode(&data); err != nil {
		return nil, err
	}
	return data.Results, nil
}

func (c *httpTMDBClient) GetShow(ctx context.Context, id string) (ShowDetails, error) {
	params := url.Values{"api_key": {c.apiKey}}
	resp, err := c.getTMDB(ctx, fmt.Sprintf("%s/tv/%s?%s", c.baseURL, id, params.Encode()))
	if err != nil {
		return ShowDetails{}, err
	}
	defer resp.Body.Close()

	r, err := bodyReader(resp)
	if err != nil {
		return ShowDetails{}, err
	}
	var d ShowDetails
	if err := json.NewDecoder(r).Decode(&d); err != nil {
		return ShowDetails{}, err
	}
	return d, nil
}

func (c *httpTMDBClient) GetContentRatings(ctx context.Context, showID string) (NZRating, error) {
	params := url.Values{"api_key": {c.apiKey}}
	resp, err := c.getTMDB(ctx,
		fmt.Sprintf("%s/tv/%s/content_ratings?%s", c.baseURL, showID, params.Encode()),
	)
	if err != nil {
		return RatingNone, err
	}
	defer resp.Body.Close()

	r, err := bodyReader(resp)
	if err != nil {
		return RatingNone, err
	}
	var data struct {
		Results []struct {
			ISO31661 string `json:"iso_3166_1"`
			Rating   string `json:"rating"`
		} `json:"results"`
	}
	if err := json.NewDecoder(r).Decode(&data); err != nil {
		return RatingNone, err
	}
	for _, r := range data.Results {
		if r.ISO31661 == "NZ" {
			if rating, ok := ParseNZRating(r.Rating); ok {
				return rating, nil
			}
		}
	}
	return RatingNone, nil
}

// Name implements RatingSource.
func (c *httpTMDBClient) Name() string { return "TMDB" }

// FetchShowRating implements RatingSource by calling GetContentRatings.
func (c *httpTMDBClient) FetchShowRating(ctx context.Context, tmdbID, _ string) (NZRating, error) {
	return c.GetContentRatings(ctx, tmdbID)
}

// FetchEpisodeRating implements RatingSource. TMDB has no per-episode NZ ratings.
func (c *httpTMDBClient) FetchEpisodeRating(ctx context.Context, _, _ string, _, _ int) (NZRating, error) {
	return RatingNone, nil
}

func (c *httpTMDBClient) GetSeason(ctx context.Context, showID string, season int) (SeasonResult, error) {
	params := url.Values{"api_key": {c.apiKey}}
	resp, err := c.getTMDB(ctx,
		fmt.Sprintf("%s/tv/%s/season/%d?%s", c.baseURL, showID, season, params.Encode()),
	)
	if err != nil {
		return SeasonResult{}, err
	}
	defer resp.Body.Close()

	r, err := bodyReader(resp)
	if err != nil {
		return SeasonResult{}, err
	}
	var sr SeasonResult
	if err := json.NewDecoder(r).Decode(&sr); err != nil {
		return SeasonResult{}, err
	}
	return sr, nil
}

// apiKeyParam matches the api_key value in a request URL. A regexp rather than
// url.Parse, which fails or misplaces the query when an ID holds % ? or #.
var apiKeyParam = regexp.MustCompile(`(?i)(api_key=)[^&#\s"]*`)

// redactAPIKey replaces the api_key value in a *url.Error with REDACTED, since
// its message otherwise prints the whole request URL, key included.
func redactAPIKey(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		ue.URL = apiKeyParam.ReplaceAllString(ue.URL, "${1}REDACTED")
	}
	return err
}
