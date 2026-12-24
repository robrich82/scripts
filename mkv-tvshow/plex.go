package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// ErrPlexNotFound is returned by FindShowByTMDBID when no matching show exists
// in any Plex library section.
var ErrPlexNotFound = errors.New("plex: show not found")

// PlexItemType is the numeric type identifier used in Plex API calls.
type PlexItemType int

const (
	PlexTypeShow    PlexItemType = 2
	PlexTypeSeason  PlexItemType = 3
	PlexTypeEpisode PlexItemType = 4
)

// PlexSeason holds the Plex ratingKey and season number for a season item.
type PlexSeason struct {
	RatingKey    string
	SeasonNumber int
}

// PlexEpisode holds the Plex ratingKey, season number, and episode number.
type PlexEpisodeItem struct {
	RatingKey     string
	SeasonNumber  int
	EpisodeNumber int
}

// PlexClient is the interface for all Plex Media Server API calls needed by
// the rating pipeline.
type PlexClient interface {
	// FindShowByTMDBID searches all "show" library sections for an item whose
	// Guid list contains "tmdb://{tmdbID}". Returns the ratingKey on success,
	// or ErrPlexNotFound if no match exists.
	FindShowByTMDBID(ctx context.Context, tmdbID string) (string, error)
	// FindShowByTitle searches all "show" library sections for an item whose
	// title matches title (see titleMatcher). Used as a fallback when the show uses a
	// non-TMDB agent (e.g. HAMA for anime). Returns ErrPlexNotFound if absent.
	FindShowByTitle(ctx context.Context, title string) (string, error)
	// FindShowByFilePath searches all "show" library sections for the show that
	// owns the episode file at filePath. It queries episode metadata filtered by
	// part.file and returns the grandparentRatingKey (show ratingKey) of the
	// matching episode. Used as a last resort when TMDB GUID and title matching
	// both fail (e.g. when the Plex title differs from the filesystem folder
	// name). Returns ErrPlexNotFound if no episode with that path exists.
	FindShowByFilePath(ctx context.Context, filePath string) (string, error)
	// GetSeasons returns the ratingKey and season number for every season of
	// the show identified by showRatingKey.
	GetSeasons(ctx context.Context, showRatingKey string) ([]PlexSeason, error)
	// GetEpisodes returns the ratingKey and episode/season numbers for every
	// episode of the season identified by seasonRatingKey.
	GetEpisodes(ctx context.Context, seasonRatingKey string) ([]PlexEpisodeItem, error)
	// GetContentRating returns the NZ content rating currently stored in Plex
	// for the item identified by ratingKey, stripping the "nz/" prefix before
	// parsing. Returns RatingNone when unset or not a recognised NZ rating.
	GetContentRating(ctx context.Context, ratingKey string) (NZRating, error)
	// SetContentRating updates the contentRating field on a Plex item and
	// locks it to prevent automatic overwriting.
	SetContentRating(ctx context.Context, ratingKey string, itemType PlexItemType, rating NZRating) error
	// SetAudioLanguage sets the preferred audio language on the show identified
	// by ratingKey. Languages are BCP-47/ISO 639-1 tags (e.g. "ja", "en", "ko").
	// A single-account client applies langs.Default; multiPlexClient gives each
	// account its own language. Applied at the show level only; no locking so the
	// user can override in Plex.
	SetAudioLanguage(ctx context.Context, ratingKey string, langs AudioLangs) error
	// RefreshLibraries triggers a metadata scan of all Plex TV show library
	// sections so that newly processed files are picked up without manual
	// intervention.
	RefreshLibraries(ctx context.Context) error
	// RefreshMetadata triggers a metadata refresh for the item identified by
	// ratingKey, causing Plex to re-read embedded metadata from the files.
	RefreshMetadata(ctx context.Context, ratingKey string) error
	// SetEpisodeMetadata updates the title, sort title, and/or originally
	// available date on a Plex episode item. Non-empty fields are written and
	// locked; empty fields are left unchanged.
	SetEpisodeMetadata(ctx context.Context, ratingKey, title, originallyAvailableAt string) error
}

// httpPlexClient is the production PlexClient that communicates with a real
// Plex Media Server over HTTP.
type httpPlexClient struct {
	baseURL    string
	token      string
	httpClient *http.Client

	showKeyCache map[string]string         // tmdbID → Plex ratingKey
	sectionItems map[string][]plexShowItem // section key → its last listing
}

// plexShowItem is a show in a Plex section listing. Guid may be a JSON array
// (modern Plex TV agent) or a plain string (legacy agents).
type plexShowItem struct {
	RatingKey string          `json:"ratingKey"`
	Title     string          `json:"title"`
	Guid      json.RawMessage `json:"Guid"`
	GuidLower string          `json:"guid"` // legacy lowercase plain-string guid
}

// newPlexHTTPClient drops X-Plex-Token from a redirect that leaves the
// request's host: Go only strips Authorization and Cookie on its own. It
// refuses a redirect that would change the request's method, or leave https.
func newPlexHTTPClient() *http.Client {
	return &http.Client{
		Timeout: httpTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			// The token would go out in cleartext, even to the same host. This
			// runs before the method check, whose advice to follow the redirect
			// would point at the http address.
			if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("refusing a redirect from https to %s, which could expose the Plex token", req.URL.Scheme)
			}
			// A 301/302/303 turns a PUT, POST or DELETE into a GET, whose 2xx
			// would read as the write succeeding.
			if req.Method != via[0].Method {
				return fmt.Errorf("refusing a redirect that would send %s as %s; set PLEX_URL to the address it redirects to", via[0].Method, req.Method)
			}
			if req.URL.Host != via[0].URL.Host {
				req.Header.Del("X-Plex-Token")
			}
			return nil
		},
	}
}

func newHTTPPlexClient(baseURL, token string) *httpPlexClient {
	return &httpPlexClient{
		baseURL:      strings.TrimRight(baseURL, "/"),
		token:        token,
		httpClient:   newPlexHTTPClient(),
		showKeyCache: make(map[string]string),
		sectionItems: make(map[string][]plexShowItem),
	}
}

// plexGet is plexRequest with GET.
func (c *httpPlexClient) plexGet(ctx context.Context, path string) (*http.Response, error) {
	return c.plexRequest(ctx, http.MethodGet, path)
}

// plexRequest sends method to path (relative to baseURL) with an
// Accept: application/json header. The Plex token goes in a header, not the
// URL, so transport errors (which print the URL) can't leak it.
func (c *httpPlexClient) plexRequest(ctx context.Context, method, path string) (*http.Response, error) {
	u := c.baseURL + path
	req, err := http.NewRequestWithContext(killContext(ctx), method, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", c.token)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	// Reject non-2xx so a 401/404/500 surfaces as an error instead of being
	// decoded into a zero-value struct that looks like an empty success.
	if resp.StatusCode/100 != 2 {
		resp.Body.Close()
		return nil, fmt.Errorf("plex: %s %s: unexpected status %s", method, path, resp.Status)
	}
	return resp, nil
}

// FindShowByTMDBID implements PlexClient.
func (c *httpPlexClient) FindShowByTMDBID(ctx context.Context, tmdbID string) (string, error) {
	if key, ok := c.showKeyCache[tmdbID]; ok {
		return key, nil
	}
	wantGUID := "tmdb://" + tmdbID
	key, err := c.findShow(ctx, func(item plexShowItem) bool {
		return plexItemHasTMDBID(item.Guid, item.GuidLower, wantGUID, tmdbID)
	})
	if err == nil {
		c.showKeyCache[tmdbID] = key
	}
	return key, err
}

// findShow returns the rating key of the first show that match accepts, or
// ErrPlexNotFound. It searches the section listings fetched earlier in this
// run, then fresh listings, as Plex may have added the show since; a cached
// match in any section wins over a copy newly added to another.
func (c *httpPlexClient) findShow(ctx context.Context, match func(plexShowItem) bool) (string, error) {
	sections, err := c.showSectionKeys(ctx)
	if err != nil {
		return "", err
	}
	fetched := make(map[string]bool) // sections listed by this call
	for _, fresh := range []bool{false, true} {
		for _, section := range sections {
			if fresh && fetched[section] {
				continue
			}
			items, wasFetched, err := c.sectionListing(ctx, section, fresh)
			if err != nil {
				return "", err
			}
			fetched[section] = fetched[section] || wasFetched
			for _, item := range items {
				if match(item) {
					return item.RatingKey, nil
				}
			}
		}
	}
	return "", ErrPlexNotFound
}

// showSectionKeys returns the keys of Plex's show library sections.
func (c *httpPlexClient) showSectionKeys(ctx context.Context) ([]string, error) {
	resp, err := c.plexGet(ctx, "/library/sections")
	if err != nil {
		return nil, fmt.Errorf("plex: list sections: %w", err)
	}
	defer resp.Body.Close()

	var sectionsResp struct {
		MediaContainer struct {
			Directory []struct {
				Key  string `json:"key"`
				Type string `json:"type"`
			} `json:"Directory"`
		} `json:"MediaContainer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sectionsResp); err != nil {
		return nil, fmt.Errorf("plex: decode sections: %w", err)
	}
	var keys []string
	for _, section := range sectionsResp.MediaContainer.Directory {
		if section.Type == "show" {
			keys = append(keys, section.Key)
		}
	}
	return keys, nil
}

// sectionListing returns the shows in a Plex section: the listing fetched
// earlier in this run, unless fresh or there is none. fetched reports a
// request. Without includeGuids=1, Plex lists a modern-agent show with only
// its plex:// guid, so a TMDB ID would never match.
func (c *httpPlexClient) sectionListing(ctx context.Context, sectionKey string, fresh bool) (items []plexShowItem, fetched bool, err error) {
	if items, ok := c.sectionItems[sectionKey]; ok && !fresh {
		return items, false, nil
	}
	resp, err := c.plexGet(ctx, "/library/sections/"+sectionKey+"/all?type=2&includeGuids=1")
	if err != nil {
		return nil, false, fmt.Errorf("plex: list section %s: %w", sectionKey, err)
	}
	defer resp.Body.Close()

	var allResp struct {
		MediaContainer struct {
			Metadata []plexShowItem `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&allResp); err != nil {
		return nil, false, fmt.Errorf("plex: decode section %s: %w", sectionKey, err)
	}
	c.sectionItems[sectionKey] = allResp.MediaContainer.Metadata
	return allResp.MediaContainer.Metadata, true, nil
}

// plexItemHasTMDBID reports whether a Plex metadata item matches the given
// TMDB ID. It handles three GUID representations:
//
//  1. Modern (Plex TV agent): Guid is a JSON array, e.g. [{"id":"tmdb://12345"}]
//  2. Legacy Guid string:     Guid is a plain JSON string containing "://tmdbID"
//  3. Legacy lowercase guid:  guid field is a plain string, e.g.
//     "com.plexapp.agents.themoviedb://12345?lang=en"
func plexItemHasTMDBID(guidRaw json.RawMessage, guidLower, wantGUID, tmdbID string) bool {
	// Modern format: array of objects.
	if len(guidRaw) > 0 && guidRaw[0] == '[' {
		var guids []struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(guidRaw, &guids) == nil {
			for _, g := range guids {
				if g.ID == wantGUID {
					return true
				}
			}
		}
		// A legacy-agent show may come with an empty array; its guid field still counts.
		return guidStringMatchesTMDBID(guidLower, tmdbID)
	}

	// Legacy: Guid is a plain JSON string.
	if len(guidRaw) > 0 {
		var s string
		if json.Unmarshal(guidRaw, &s) == nil && guidStringMatchesTMDBID(s, tmdbID) {
			return true
		}
	}

	// Legacy: lowercase guid field.
	return guidStringMatchesTMDBID(guidLower, tmdbID)
}

// guidStringMatchesTMDBID returns true when s contains "://tmdbID" followed
// by a non-digit (or end of string), preventing partial-ID false positives.
func guidStringMatchesTMDBID(s, tmdbID string) bool {
	target := "://" + tmdbID
	_, rest, ok := strings.Cut(s, target)
	if !ok {
		return false
	}
	return rest == "" || rest[0] < '0' || rest[0] > '9'
}

// GetSeasons implements PlexClient.
func (c *httpPlexClient) GetSeasons(ctx context.Context, showRatingKey string) ([]PlexSeason, error) {
	resp, err := c.plexGet(ctx, "/library/metadata/"+showRatingKey+"/children")
	if err != nil {
		return nil, fmt.Errorf("plex: get seasons for %s: %w", showRatingKey, err)
	}
	defer resp.Body.Close()

	var childResp struct {
		MediaContainer struct {
			Metadata []struct {
				RatingKey string `json:"ratingKey"`
				Type      string `json:"type"`
				Index     int    `json:"index"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&childResp); err != nil {
		return nil, fmt.Errorf("plex: decode seasons for %s: %w", showRatingKey, err)
	}

	var seasons []PlexSeason
	for _, m := range childResp.MediaContainer.Metadata {
		if m.Type == "season" {
			seasons = append(seasons, PlexSeason{RatingKey: m.RatingKey, SeasonNumber: m.Index})
		}
	}
	return seasons, nil
}

// GetEpisodes implements PlexClient.
func (c *httpPlexClient) GetEpisodes(ctx context.Context, seasonRatingKey string) ([]PlexEpisodeItem, error) {
	resp, err := c.plexGet(ctx, "/library/metadata/"+seasonRatingKey+"/children")
	if err != nil {
		return nil, fmt.Errorf("plex: get episodes for %s: %w", seasonRatingKey, err)
	}
	defer resp.Body.Close()

	var childResp struct {
		MediaContainer struct {
			Metadata []struct {
				RatingKey   string `json:"ratingKey"`
				Type        string `json:"type"`
				ParentIndex int    `json:"parentIndex"`
				Index       int    `json:"index"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&childResp); err != nil {
		return nil, fmt.Errorf("plex: decode episodes for %s: %w", seasonRatingKey, err)
	}

	var episodes []PlexEpisodeItem
	for _, m := range childResp.MediaContainer.Metadata {
		if m.Type == "episode" {
			episodes = append(episodes, PlexEpisodeItem{
				RatingKey:     m.RatingKey,
				SeasonNumber:  m.ParentIndex,
				EpisodeNumber: m.Index,
			})
		}
	}
	return episodes, nil
}

// FindShowByTitle implements PlexClient. It finds the show whose normalised
// title matches title, regardless of which metadata agent is in use. This is a
// fallback for when FindShowByTMDBID fails because the show uses a non-TMDB
// agent (e.g. HAMA for anime). A title with no ASCII letters or digits (e.g.
// 進撃の巨人) normalises to "", like every other such title, so it must match
// exactly, ignoring case.
func (c *httpPlexClient) FindShowByTitle(ctx context.Context, title string) (string, error) {
	matches := titleMatcher(title)
	if matches == nil {
		return "", ErrPlexNotFound
	}
	return c.findShow(ctx, func(item plexShowItem) bool { return matches(item.Title) })
}

// titleMatcher reports whether a Plex title matches title: by normalised
// title, or exactly but for case when title has no ASCII letters or digits.
// The Plex title is then cleaned as the caller's folder-name query was, so
// "【推しの子】" matches "推しの子". It is nil for a blank title, which matches
// nothing.
func titleMatcher(title string) func(string) bool {
	if norm := normalizeShowTitle(title); norm != "" {
		return func(t string) bool { return normalizeShowTitle(t) == norm }
	}
	if strings.TrimSpace(title) == "" {
		return nil
	}
	return func(t string) bool { return strings.EqualFold(cleanSearchQuery(t), title) }
}

// FindShowByFilePath implements PlexClient. It queries each show library
// section for episodes (type=4) whose Part file matches filePath exactly,
// then returns the grandparentRatingKey of the first match — the show's Plex
// ratingKey. This is the most reliable fallback for shows whose Plex title
// differs from the filesystem folder name (e.g. anime using HAMA agent).
func (c *httpPlexClient) FindShowByFilePath(ctx context.Context, filePath string) (string, error) {
	sections, err := c.showSectionKeys(ctx)
	if err != nil {
		return "", err
	}
	for _, section := range sections {
		key, err := c.findShowInSectionByFilePath(ctx, section, filePath)
		if err != nil {
			return "", err
		}
		if key != "" {
			return key, nil
		}
	}
	return "", ErrPlexNotFound
}

func (c *httpPlexClient) findShowInSectionByFilePath(ctx context.Context, sectionKey, filePath string) (string, error) {
	path := "/library/sections/" + sectionKey + "/all?type=4&part.file=" + url.QueryEscape(filePath)
	resp, err := c.plexGet(ctx, path)
	if err != nil {
		return "", fmt.Errorf("plex: list section %s by file: %w", sectionKey, err)
	}
	defer resp.Body.Close()

	var allResp struct {
		MediaContainer struct {
			Metadata []struct {
				GrandparentRatingKey string `json:"grandparentRatingKey"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&allResp); err != nil {
		return "", fmt.Errorf("plex: decode section %s file results: %w", sectionKey, err)
	}

	if len(allResp.MediaContainer.Metadata) > 0 {
		return allResp.MediaContainer.Metadata[0].GrandparentRatingKey, nil
	}
	return "", nil
}

// normalizeShowTitle returns a lowercase alphanumeric-only string for fuzzy
// title matching, consistent with normalizePlexTitle in mkv-movie.
func normalizeShowTitle(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// GetContentRating implements PlexClient.
func (c *httpPlexClient) GetContentRating(ctx context.Context, ratingKey string) (NZRating, error) {
	resp, err := c.plexGet(ctx, "/library/metadata/"+ratingKey)
	if err != nil {
		return RatingNone, fmt.Errorf("plex: get metadata %s: %w", ratingKey, err)
	}
	defer resp.Body.Close()

	var metaResp struct {
		MediaContainer struct {
			Metadata []struct {
				ContentRating string `json:"contentRating"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&metaResp); err != nil {
		return RatingNone, fmt.Errorf("plex: decode metadata %s: %w", ratingKey, err)
	}
	if len(metaResp.MediaContainer.Metadata) == 0 {
		return RatingNone, nil
	}
	raw := strings.TrimPrefix(metaResp.MediaContainer.Metadata[0].ContentRating, "nz/")
	rating, _ := ParseNZRating(raw)
	return rating, nil
}

// RefreshLibraries implements PlexClient. It scans all "show" library
// sections, triggering a metadata refresh so Plex picks up any new or changed
// files without requiring a manual library scan. It sends POST, the method
// the API defines; GET works today but is undocumented.
func (c *httpPlexClient) RefreshLibraries(ctx context.Context) error {
	sections, err := c.showSectionKeys(ctx)
	if err != nil {
		return err
	}
	for _, section := range sections {
		refreshResp, err := c.plexRequest(ctx, http.MethodPost, "/library/sections/"+section+"/refresh")
		if err != nil {
			return fmt.Errorf("plex: refresh section %s: %w", section, err)
		}
		refreshResp.Body.Close()
	}
	return nil
}

// RefreshMetadata implements PlexClient. It sends a PUT (the method the API
// defines) to the refresh endpoint for a specific library item, causing Plex
// to re-read embedded metadata from the files on disk.
func (c *httpPlexClient) RefreshMetadata(ctx context.Context, ratingKey string) error {
	resp, err := c.plexRequest(ctx, http.MethodPut, "/library/metadata/"+ratingKey+"/refresh")
	if err != nil {
		return fmt.Errorf("plex: refresh metadata %s: %w", ratingKey, err)
	}
	resp.Body.Close()
	return nil
}

// SetEpisodeMetadata implements PlexClient.
func (c *httpPlexClient) SetEpisodeMetadata(ctx context.Context, ratingKey, title, originallyAvailableAt string) error {
	if title == "" && originallyAvailableAt == "" {
		return nil
	}
	path := fmt.Sprintf("/library/metadata/%s?type=%d&id=%s",
		ratingKey, PlexTypeEpisode, ratingKey)
	if title != "" {
		path += "&title.value=" + url.QueryEscape(title) + "&title.locked=1"
		path += "&titleSort.value=" + url.QueryEscape(title) + "&titleSort.locked=1"
	}
	if originallyAvailableAt != "" {
		path += "&originallyAvailableAt.value=" + url.QueryEscape(originallyAvailableAt) + "&originallyAvailableAt.locked=1"
	}

	req, err := http.NewRequestWithContext(killContext(ctx), http.MethodPut, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("plex: build put request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("plex: set episode metadata: %w", err)
	}
	resp.Body.Close()

	if resp.StatusCode >= 300 {
		return fmt.Errorf("plex: set episode metadata got status %d", resp.StatusCode)
	}
	return nil
}

// plexAudioBCP47 maps ISO 639-1 language codes to the region-qualified BCP-47
// tags Plex's per-item audioLanguage preference expects (e.g. "ja" -> "ja-JP").
// Plex Web sends these region-qualified tags; a bare code (e.g. "ja") is stored
// but not shown as a selected option in the Settings dialog, so it renders as
// "Account default" even though it applies. Values from Plex Web's enum.
var plexAudioBCP47 = map[string]string{
	"ar": "ar-SA", "bg": "bg-BG", "ca": "ca-ES", "zh": "zh-CN",
	"hr": "hr-HR", "cs": "cs-CZ", "da": "da-DK", "nl": "nl-NL",
	"en": "en-US", "et": "et-EE", "fi": "fi-FI", "fr": "fr-FR",
	"de": "de-DE", "el": "el-GR", "he": "he-IL", "hi": "hi-IN",
	"hu": "hu-HU", "id": "id-ID", "it": "it-IT", "ja": "ja-JP",
	"ko": "ko-KR", "lv": "lv-LV", "lt": "lt-LT", "nb": "nb-NO",
	"fa": "fa-IR", "pl": "pl-PL", "pt": "pt-BR", "ro": "ro-RO",
	"ru": "ru-RU", "sk": "sk-SK", "es": "es-ES", "sv": "sv-SE",
	"th": "th-TH", "tr": "tr-TR", "uk": "uk-UA", "vi": "vi-VN",
}

// plexAudioLangTag returns the region-qualified BCP-47 tag Plex expects for an
// audio language code. Values already carrying a region (containing "-") pass
// through unchanged, and unmapped codes fall back to the input.
func plexAudioLangTag(code string) string {
	if code == "" || strings.Contains(code, "-") {
		return code
	}
	if tag, ok := plexAudioBCP47[strings.ToLower(code)]; ok {
		return tag
	}
	return code
}

// SetAudioLanguage implements PlexClient. It uses the per-item prefs endpoint
// so the preference is stored per-user for this show only. This client speaks
// for a single account, so it applies langs.Default and ignores per-alt
// overrides. The code is sent as a region-qualified BCP-47 tag (see
// plexAudioLangTag) to match Plex Web, so the value shows correctly in the
// per-item Settings dialog rather than as "Account default".
func (c *httpPlexClient) SetAudioLanguage(ctx context.Context, ratingKey string, langs AudioLangs) error {
	path := fmt.Sprintf("/library/metadata/%s/prefs?audioLanguage=%s",
		ratingKey, url.QueryEscape(plexAudioLangTag(langs.Default)))

	req, err := http.NewRequestWithContext(killContext(ctx), http.MethodPut, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("plex: build put request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("plex: set audio language: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return ErrPlexNotFound
	}
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("plex: set audio language got status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// multiAccountReporter is implemented by multiPlexClient, the client that fans
// SetAudioLanguage out to more than one Plex account. It lets the caller record
// what was applied per account and report any per-account failures.
type multiAccountReporter interface {
	appliedSignature(langs AudioLangs) string
	setLanguagePending(ctx context.Context, ratingKey string, langs AudioLangs, applied string) (record string, pushed bool, err error)
	altErrSuffix() string
}

// appliedLangSignature returns the value to cache as "already applied" for a
// title: the region-qualified tag actually sent to the primary account, plus one
// entry per configured alt account, e.g. "ja-JP|alt=ja-JP|alt2=en-US". Alt
// accounts are listed even when they inherit the default, so adding
// PLEX_ALT2_TOKEN invalidates the cache and the new account is written on the
// next run. Recording the region-qualified tag (not the bare code) also
// invalidates caches written before that change, so the corrected value is
// re-applied once.
func appliedLangSignature(client PlexClient, langs AudioLangs) string {
	if r, ok := client.(multiAccountReporter); ok {
		return r.appliedSignature(langs)
	}
	return plexAudioLangTag(langs.Default)
}

// Labels for the additional Plex accounts. Each is both the manual_data.json
// key prefix ("alt-language") and the name used when reporting errors.
const (
	altAccount  = "alt"
	alt2Account = "alt2"
)

// AudioLangs holds the preferred audio language for each Plex account. Default
// applies to the primary account and to any alt account with no override of its
// own; Alts is keyed by account label (altAccount, alt2Account).
type AudioLangs struct {
	Default string
	Alts    map[string]string
}

// forAccount returns the language to apply for the named alt account, falling
// back to Default when that account has no override.
func (a AudioLangs) forAccount(name string) string {
	if lang := a.Alts[name]; lang != "" {
		return lang
	}
	return a.Default
}

// appliedSignature implements multiAccountReporter. Every configured alt
// account is listed with the region-qualified tag it actually receives — the
// mapped form of Default, unless it has an "alt-language" / "alt2-language"
// override of its own.
func (m *multiPlexClient) appliedSignature(langs AudioLangs) string {
	var b strings.Builder
	b.WriteString(plexAudioLangTag(langs.Default))
	for _, a := range m.alts {
		b.WriteString("|")
		b.WriteString(a.name)
		b.WriteString("=")
		b.WriteString(plexAudioLangTag(langs.forAccount(a.name)))
	}
	return b.String()
}

// namedPlexClient pairs an additional Plex account's client with its label.
type namedPlexClient struct {
	name   string
	client PlexClient
}

// altPlexTokenEnv lists the optional additional Plex account tokens, in the
// order their labels are reported.
var altPlexTokenEnv = []struct{ name, env string }{
	{altAccount, "PLEX_ALT_TOKEN"},
	{alt2Account, "PLEX_ALT2_TOKEN"},
}

// altPlexClients builds a client for each additional Plex account token present
// in the environment. Returns nil when none are set.
func altPlexClients(plexURL string) []namedPlexClient {
	var alts []namedPlexClient
	for _, a := range altPlexTokenEnv {
		if token := os.Getenv(a.env); token != "" {
			alts = append(alts, namedPlexClient{name: a.name, client: newHTTPPlexClient(plexURL, token)})
		}
	}
	return alts
}

// multiPlexClient dispatches SetAudioLanguage to the primary and every alt
// account, routing all other calls to primary only. Used when PLEX_ALT_TOKEN
// and/or PLEX_ALT2_TOKEN are set so the audio language preference is applied
// for every Plex user.
type multiPlexClient struct {
	primary PlexClient
	alts    []namedPlexClient
	altErrs []error // parallel to alts; nil entry means that account succeeded
}

// altErrSuffix formats the errors from the most recent SetAudioLanguage call
// for display, e.g. "; alt: hidden from account". Returns "" when every alt account
// succeeded.
func (m *multiPlexClient) altErrSuffix() string {
	var parts []string
	for i, err := range m.altErrs {
		if err != nil {
			parts = append(parts, m.alts[i].name+": "+plexAltErrSummary(err))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "; " + strings.Join(parts, "; ")
}

// plexAltErrSummary converts a Plex alt-token error to a short human-readable
// string, collapsing noisy HTTP 404 responses to "not in library".
func plexAltErrSummary(err error) string {
	if strings.Contains(err.Error(), "status 404") {
		return "not in library"
	}
	return err.Error()
}

// newMultiPlexClient returns a PlexClient that calls SetAudioLanguage on the
// primary and every alt. If there are no alts, primary is returned directly.
func newMultiPlexClient(primary PlexClient, alts ...namedPlexClient) PlexClient {
	if len(alts) == 0 {
		return primary
	}
	return &multiPlexClient{primary: primary, alts: alts}
}

func (m *multiPlexClient) FindShowByTMDBID(ctx context.Context, tmdbID string) (string, error) {
	return m.primary.FindShowByTMDBID(ctx, tmdbID)
}

func (m *multiPlexClient) FindShowByTitle(ctx context.Context, title string) (string, error) {
	return m.primary.FindShowByTitle(ctx, title)
}

func (m *multiPlexClient) FindShowByFilePath(ctx context.Context, filePath string) (string, error) {
	return m.primary.FindShowByFilePath(ctx, filePath)
}

func (m *multiPlexClient) GetSeasons(ctx context.Context, showRatingKey string) ([]PlexSeason, error) {
	return m.primary.GetSeasons(ctx, showRatingKey)
}

func (m *multiPlexClient) GetEpisodes(ctx context.Context, seasonRatingKey string) ([]PlexEpisodeItem, error) {
	return m.primary.GetEpisodes(ctx, seasonRatingKey)
}

func (m *multiPlexClient) GetContentRating(ctx context.Context, ratingKey string) (NZRating, error) {
	return m.primary.GetContentRating(ctx, ratingKey)
}

func (m *multiPlexClient) SetContentRating(ctx context.Context, ratingKey string, itemType PlexItemType, rating NZRating) error {
	return m.primary.SetContentRating(ctx, ratingKey, itemType, rating)
}

// SetAudioLanguage sets every account's language: setLanguagePending with
// nothing applied yet.
func (m *multiPlexClient) SetAudioLanguage(ctx context.Context, ratingKey string, langs AudioLangs) error {
	_, _, err := m.setLanguagePending(ctx, ratingKey, langs, "")
	return err
}

// setLanguagePending implements multiAccountReporter. It sets the language only
// for the accounts applied (a cached signature, or "") doesn't cover yet (see
// tagCovers), so an account that already has it — possibly changed by hand in
// Plex since — is left alone. The primary goes first; only its failure is
// returned, and then nothing is recorded. Alt failures are kept for
// altErrSuffix. record is the signature to cache: applied plus each account
// that succeeded, without a failed alt, so the next run retries that alt alone.
// An alt that gets a 404 for a show another account reached in this call, or
// the primary can see, is recorded with hiddenTagPrefix instead; when the
// primary can't see it either, the key is stale and err is ErrPlexNotFound.
// pushed reports whether any account succeeded. A kill during an alt's push
// ends it: err is then the kill's, with the record so far.
func (m *multiPlexClient) setLanguagePending(ctx context.Context, ratingKey string, langs AudioLangs, applied string) (record string, pushed bool, err error) {
	m.altErrs = make([]error, len(m.alts))
	done := parseLangSignature(applied)
	showSeen := false // whether any account reached ratingKey in this call
	if tag, ok := done[""]; !ok || tag != plexAudioLangTag(langs.Default) {
		if err := m.primary.SetAudioLanguage(ctx, ratingKey, langs); err != nil {
			return "", false, err
		}
		done[""] = plexAudioLangTag(langs.Default)
		pushed, showSeen = true, true
	}
	for i, a := range m.alts {
		lang := langs.forAccount(a.name)
		if tag, ok := done[a.name]; ok && tagCovers(tag, plexAudioLangTag(lang)) {
			continue
		}
		err := a.client.SetAudioLanguage(ctx, ratingKey, AudioLangs{Default: lang})
		if errors.Is(err, ErrPlexNotFound) && !showSeen {
			// The primary was skipped, so nothing has shown the key is live.
			switch _, cerr := m.primary.GetContentRating(ctx, ratingKey); {
			case cerr == nil:
				showSeen = true
			case strings.Contains(cerr.Error(), "status 404"):
				return "", false, ErrPlexNotFound
			default:
				err = fmt.Errorf("%w (checking the show with the primary account: %w)", err, cerr)
			}
		}
		if errors.Is(err, ErrPlexNotFound) && showSeen {
			// Another account reached the show, or the primary can see it, so
			// this account can't, e.g. through a content rating restriction.
			m.altErrs[i] = errHiddenFromAccount
			done[a.name] = hiddenTagPrefix + plexAudioLangTag(lang)
			continue
		}
		if killed(ctx, err) {
			delete(done, a.name)
			return m.formatSignature(done), pushed, killContext(ctx).Err()
		}
		if m.altErrs[i] = err; err != nil {
			delete(done, a.name)
			continue
		}
		done[a.name] = plexAudioLangTag(lang)
		pushed, showSeen = true, true
	}
	return m.formatSignature(done), pushed, nil
}

// hiddenTagPrefix marks an alt account's entry in a cached signature
// ("alt=hidden:ja-JP") when the show is hidden from that account. The entry
// counts as applied for that tag, so the account isn't retried until its
// language changes or --overwrite-language is given.
const hiddenTagPrefix = "hidden:"

// errHiddenFromAccount is the alt error reported when the account can't see
// the show.
var errHiddenFromAccount = errors.New("hidden from account")

// tagCovers reports whether got, an account's tag in a cached signature,
// satisfies want: it is want, or want recorded as hidden from that account.
func tagCovers(got, want string) bool {
	return got == want || got == hiddenTagPrefix+want
}

// signatureCovers reports whether the cached signature applied covers want,
// entry by entry: the primary's tag is want's, and each alt entry names the
// same account as want's, in the same order, with a tag that covers want's.
// Like an exact compare, anything malformed makes the show due again, and the
// record written then is clean.
func signatureCovers(applied, want string) bool {
	if applied == want {
		return true // also when a manual language holds "|"
	}
	a, w := strings.Split(applied, "|"), strings.Split(want, "|")
	if len(a) != len(w) || a[0] != w[0] {
		return false
	}
	for i := 1; i < len(w); i++ {
		gotName, got, ok := strings.Cut(a[i], "=")
		wantName, tag, _ := strings.Cut(w[i], "=")
		if !ok || gotName != wantName || !tagCovers(got, tag) {
			return false
		}
	}
	return true
}

// formatSignature writes an account → tag map in appliedSignature's form,
// skipping alts it doesn't hold.
func (m *multiPlexClient) formatSignature(done map[string]string) string {
	var b strings.Builder
	b.WriteString(done[""])
	for _, a := range m.alts {
		if tag, ok := done[a.name]; ok {
			b.WriteString("|" + a.name + "=" + tag)
		}
	}
	return b.String()
}

// parseLangSignature reads a cached signature ("ja-JP|alt=ja-JP|alt2=en-US")
// into an account → tag map, with the primary account under "".
func parseLangSignature(sig string) map[string]string {
	done := map[string]string{}
	if sig == "" {
		return done
	}
	parts := strings.Split(sig, "|")
	done[""] = parts[0]
	for _, p := range parts[1:] {
		if name, tag, ok := strings.Cut(p, "="); ok {
			done[name] = tag
		}
	}
	return done
}

func (m *multiPlexClient) RefreshLibraries(ctx context.Context) error {
	return m.primary.RefreshLibraries(ctx)
}

func (m *multiPlexClient) RefreshMetadata(ctx context.Context, ratingKey string) error {
	return m.primary.RefreshMetadata(ctx, ratingKey)
}

func (m *multiPlexClient) SetEpisodeMetadata(ctx context.Context, ratingKey, title, originallyAvailableAt string) error {
	return m.primary.SetEpisodeMetadata(ctx, ratingKey, title, originallyAvailableAt)
}

// SetContentRating implements PlexClient. It sends a PUT to the metadata
// endpoint setting contentRating and locking the field.
func (c *httpPlexClient) SetContentRating(ctx context.Context, ratingKey string, itemType PlexItemType, rating NZRating) error {
	// Plex identifies content rating systems by a country prefix (e.g. "nz/M",
	// "nz/R16"). Without the prefix the value is stored as a raw string and
	// won't be recognised as an NZ classification rating.
	plexRating := "nz/" + string(rating)
	path := fmt.Sprintf("/library/metadata/%s?type=%d&id=%s&contentRating.value=%s&contentRating.locked=1",
		ratingKey, itemType, ratingKey, url.QueryEscape(plexRating))

	req, err := http.NewRequestWithContext(killContext(ctx), http.MethodPut, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("plex: build put request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("plex: set content rating: %w", err)
	}
	resp.Body.Close()

	if resp.StatusCode >= 300 {
		return fmt.Errorf("plex: set content rating got status %d", resp.StatusCode)
	}
	return nil
}
