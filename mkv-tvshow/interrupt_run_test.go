package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// interrupter stops the run at the first call of the step named at, and kills
// it too when kills is set. From the kill on, every step fails with it, as the
// real clients do.
type interrupter struct {
	ctx        context.Context
	stop, kill func()
	at         string
	kills      bool
	steps      []string // every step called
}

func newInterrupter(t *testing.T, at string, kills bool) *interrupter {
	t.Helper()
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	return &interrupter{ctx: ctx, stop: stop, kill: kill, at: at, kills: kills}
}

func (i *interrupter) step(name string) error {
	i.steps = append(i.steps, name)
	if name == i.at {
		i.stop()
		if i.kills {
			i.kill()
		}
	}
	if err := killContext(i.ctx).Err(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// count is how many times the step was called.
func (i *interrupter) count(name string) int {
	n := 0
	for _, s := range i.steps {
		if s == name {
			n++
		}
	}
	return n
}

// intMKV is a fakeMKVRunner whose reads and downloads are steps of in. Apply
// is one too, but the kill never fails it.
type intMKV struct {
	*fakeMKVRunner
	in *interrupter
}

func (m intMKV) ExtractTags(ctx context.Context, path string) (string, error) {
	if err := m.in.step("extract"); err != nil {
		return "", err
	}
	return m.fakeMKVRunner.ExtractTags(ctx, path)
}

func (m intMKV) DownloadPoster(ctx context.Context, u string) (string, error) {
	if err := m.in.step("poster"); err != nil {
		return "", err
	}
	return m.fakeMKVRunner.DownloadPoster(ctx, u)
}

func (m intMKV) ProbeAttachments(ctx context.Context, path string) (AttachmentInfo, error) {
	if err := m.in.step("probe"); err != nil {
		return AttachmentInfo{}, err
	}
	return m.fakeMKVRunner.ProbeAttachments(ctx, path)
}

func (m intMKV) ReadTitle(ctx context.Context, path string) (string, error) {
	if err := m.in.step("read title"); err != nil {
		return "", err
	}
	return m.fakeMKVRunner.ReadTitle(ctx, path)
}

func (m intMKV) Apply(path string, args []string) (string, int, error) {
	_ = m.in.step("apply")
	return m.fakeMKVRunner.Apply(path, args)
}

// intTMDB is a fakeTMDB whose lookups are steps of in.
type intTMDB struct {
	*fakeTMDB
	in *interrupter
}

func (f intTMDB) SearchTV(ctx context.Context, q string) ([]ShowResult, error) {
	if err := f.in.step("search"); err != nil {
		return nil, err
	}
	return f.fakeTMDB.SearchTV(ctx, q)
}

func (f intTMDB) GetShow(ctx context.Context, id string) (ShowDetails, error) {
	if err := f.in.step("show"); err != nil {
		return ShowDetails{}, err
	}
	return f.fakeTMDB.GetShow(ctx, id)
}

func (f intTMDB) GetSeason(ctx context.Context, id string, season int) (SeasonResult, error) {
	if err := f.in.step("season"); err != nil {
		return SeasonResult{}, err
	}
	return f.fakeTMDB.GetSeason(ctx, id, season)
}

func (f intTMDB) FetchEpisodeRating(ctx context.Context, id, name string, season, episode int) (NZRating, error) {
	if err := f.in.step("episode rating"); err != nil {
		return RatingNone, err
	}
	return f.fakeTMDB.FetchEpisodeRating(ctx, id, name, season, episode)
}

func (f intTMDB) FetchShowRating(ctx context.Context, id, name string) (NZRating, error) {
	if err := f.in.step("show rating"); err != nil {
		return RatingNone, err
	}
	return f.fakeTMDB.FetchShowRating(ctx, id, name)
}

// intPlex is a fakePlexClient whose requests are steps of in.
type intPlex struct {
	*fakePlexClient
	in *interrupter
}

func (f intPlex) FindShowByTMDBID(ctx context.Context, id string) (string, error) {
	if err := f.in.step("find"); err != nil {
		return "", err
	}
	return f.fakePlexClient.FindShowByTMDBID(ctx, id)
}

func (f intPlex) FindShowByTitle(ctx context.Context, title string) (string, error) {
	if err := f.in.step("find title"); err != nil {
		return "", err
	}
	return f.fakePlexClient.FindShowByTitle(ctx, title)
}

func (f intPlex) FindShowByFilePath(ctx context.Context, path string) (string, error) {
	if err := f.in.step("find path"); err != nil {
		return "", err
	}
	return f.fakePlexClient.FindShowByFilePath(ctx, path)
}

func (f intPlex) GetContentRating(ctx context.Context, key string) (NZRating, error) {
	if err := f.in.step("plex rating"); err != nil {
		return RatingNone, err
	}
	return f.fakePlexClient.GetContentRating(ctx, key)
}

func (f intPlex) GetSeasons(ctx context.Context, key string) ([]PlexSeason, error) {
	if err := f.in.step("seasons"); err != nil {
		return nil, err
	}
	return f.fakePlexClient.GetSeasons(ctx, key)
}

func (f intPlex) GetEpisodes(ctx context.Context, key string) ([]PlexEpisodeItem, error) {
	if err := f.in.step("episodes"); err != nil {
		return nil, err
	}
	return f.fakePlexClient.GetEpisodes(ctx, key)
}

func (f intPlex) SetContentRating(ctx context.Context, key string, typ PlexItemType, r NZRating) error {
	if err := f.in.step(fmt.Sprintf("rate %s", key)); err != nil {
		return err
	}
	return f.fakePlexClient.SetContentRating(ctx, key, typ, r)
}

func (f intPlex) SetEpisodeMetadata(ctx context.Context, key, title, date string) error {
	if err := f.in.step("metadata"); err != nil {
		return err
	}
	return f.fakePlexClient.SetEpisodeMetadata(ctx, key, title, date)
}

func (f intPlex) SetAudioLanguage(ctx context.Context, key string, langs AudioLangs) error {
	if err := f.in.step("language"); err != nil {
		return err
	}
	return f.fakePlexClient.SetAudioLanguage(ctx, key, langs)
}

func (f intPlex) RefreshMetadata(ctx context.Context, key string) error {
	if err := f.in.step("refresh"); err != nil {
		return err
	}
	return f.fakePlexClient.RefreshMetadata(ctx, key)
}

func (f intPlex) RefreshLibraries(ctx context.Context) error {
	if err := f.in.step("rescan"); err != nil {
		return err
	}
	return f.fakePlexClient.RefreshLibraries(ctx)
}

// intPrompter answers with ans, as the Ctrl+C lands: with ans "", it is the
// real prompter's cancelled read, and otherwise an answer typed just before.
type intPrompter struct {
	in  *interrupter
	ans string
}

func (p intPrompter) Ask(string) (string, error) {
	_ = p.in.step("ask")
	if p.ans == "" {
		return "", p.in.ctx.Err()
	}
	return p.ans, nil
}

// interruptRun is a library of two shows, "A" with S01E01 and S01E02 and "B"
// with S01E01 and a trailer, all newer than the cutoff, and what Run did with it.
type interruptRun struct {
	in     *interrupter
	dir    string
	cfg    Config
	cache  *ShowCache
	rating *RatingCache
	retry  *RetryList
	manual map[string]ManualEntry
	mkv    *fakeMKVRunner
	tmdb   *fakeTMDB
	plex   *fakePlexClient
	prompt Prompter
	noPlex bool

	stats Stats
	out   string
}

func newInterruptRun(t *testing.T, at string, kills bool) *interruptRun {
	t.Helper()
	dir := showLibrary(t, "A", "A - S01E01.mkv", "A - S01E02.mkv")
	if err := os.Mkdir(filepath.Join(dir, "B"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"B - S01E01.mkv", "B - Trailer.mkv"} {
		if err := os.WriteFile(filepath.Join(dir, "B", f), []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := &interruptRun{
		in:     newInterrupter(t, at, kills),
		dir:    dir,
		cache:  cacheWith(t, map[string]string{filepath.Join(dir, "A"): "1", filepath.Join(dir, "B"): "2"}),
		rating: emptyRatingCache(t),
		retry:  emptyRetryList(t),
		manual: map[string]ManualEntry{},
		mkv:    &fakeMKVRunner{avail: true, tagsPath: "t.xml", posterPath: "p.jpg"},
		tmdb: &fakeTMDB{seasonResult: SeasonResult{PosterPath: "/p.jpg", Episodes: []Episode{
			{EpisodeNumber: 1, AirDate: "2022-03-01"}, {EpisodeNumber: 2, AirDate: "2022-03-08"},
		}}},
		plex:   &fakePlexClient{showRatingKey: "k"},
		prompt: &scriptedPrompter{},
	}
	// Every file is newer than the cutoff.
	r.cfg = Config{MediaDir: dir, ProcessAll: true, CutoffDate: time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)}
	r.rating.SetShowRating("1", RatingM)
	r.rating.SetShowRating("2", RatingPG)
	return r
}

func (r *interruptRun) processor() *Processor {
	var plex PlexClient
	if !r.noPlex {
		plex = intPlex{r.plex, r.in}
	}
	tmdb := intTMDB{r.tmdb, r.in}
	return NewProcessor(r.cfg, r.cache, r.manual, tmdb, intMKV{r.mkv, r.in}, r.prompt,
		&captureFileTimer{}, r.retry, r.rating, []RatingSource{tmdb}, plex, nil)
}

func (r *interruptRun) run(t *testing.T) {
	t.Helper()
	r.out = captureStdout(t, func() { r.stats = r.processor().Run(r.in.ctx) })
}

// tagged lists the files mkvpropedit was given.
func (r *interruptRun) tagged() []string {
	var names []string
	for _, c := range r.mkv.calls {
		names = append(names, filepath.Base(c.filePath))
	}
	return names
}

// wantRetry checks the retry list Run saved holds exactly these files.
func (r *interruptRun) wantRetry(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for _, e := range onDiskRetry(t, r.retry).data {
		got = append(got, filepath.Base(e.path))
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("retry list = %q; want %q", got, want)
	}
}

// A Ctrl+C before the scan starts nothing.
func TestRun_InterruptedBeforeStart(t *testing.T) {
	r := newInterruptRun(t, "", false)
	r.in.stop()
	r.run(t)
	if len(r.in.steps) != 0 || r.stats.NotReached != 0 {
		t.Errorf("steps = %q, stats = %+v; want none, and no file listed", r.in.steps, r.stats)
	}
	if !strings.Contains(r.out, "[STOP] Scan interrupted") {
		t.Errorf("output doesn't say the scan was cut short:\n%s", r.out)
	}
}

// The first Ctrl+C at any tagging step finishes the file in progress and its
// show's Plex update. The files left go on the retry list, but not a
// file that no run tags.
func TestRun_FirstInterruptFinishesFile(t *testing.T) {
	for _, at := range []string{"extract", "poster", "probe", "apply"} {
		t.Run(at, func(t *testing.T) {
			r := newInterruptRun(t, at, false)
			r.run(t)
			if want := []string{"A - S01E01.mkv"}; !slices.Equal(r.tagged(), want) {
				t.Errorf("tagged %q; want %q", r.tagged(), want)
			}
			if r.stats.Success != 1 || r.stats.Failed != 0 || r.stats.NotReached != 2 || r.stats.PlexErrors != 0 {
				t.Errorf("stats = %+v; want 1 done, 2 not reached", r.stats)
			}
			if !r.stats.Queued {
				t.Error("summary doesn't say the files left are queued")
			}
			if n := r.in.count("refresh"); n != 1 {
				t.Errorf("refreshed %d shows in Plex; want only the tagged one", n)
			}
			r.wantRetry(t, "A - S01E02.mkv", "B - S01E01.mkv")
		})
	}
}

// After the first Ctrl+C the next file isn't renamed and the next show isn't
// looked up.
func TestRun_FirstInterruptStartsNothingNew(t *testing.T) {
	r := newInterruptRun(t, "extract", false)
	multi := filepath.Join(r.dir, "A", "A - S01E03E04E05.mkv")
	if err := os.Rename(filepath.Join(r.dir, "A", "A - S01E02.mkv"), multi); err != nil {
		t.Fatal(err)
	}
	delete(r.cache.data, filepath.Join(r.dir, "B"))
	r.run(t)
	if _, err := os.Stat(multi); err != nil {
		t.Errorf("a file not reached was renamed: %v", err)
	}
	if n := r.in.count("search"); n != 0 {
		t.Errorf("searched TMDB %d times for a show not reached", n)
	}
	r.wantRetry(t, "A - S01E03E04E05.mkv", "B - S01E01.mkv")
}

// A Ctrl+C at an extra's rating prompt doesn't tag the extra unrated.
func TestRun_InterruptAtExtraRating(t *testing.T) {
	r := newInterruptRun(t, "ask", false)
	r.rating = emptyRatingCache(t)
	r.manual["A"] = ManualEntry{Extras: map[string]ExtraEntry{"A - S01E01": {Date: "2022-01-01"}}}
	r.prompt = intPrompter{r.in, ""}
	r.run(t)
	if len(r.tagged()) != 0 || r.stats.NotReached != 3 {
		t.Errorf("tagged %q, stats = %+v; want 3 not reached", r.tagged(), r.stats)
	}
}

// A Ctrl+C during a show's first lookups tags none of its files, and leaves
// Plex alone.
func TestRun_FirstInterruptBeforeFirstFile(t *testing.T) {
	r := newInterruptRun(t, "show", false)
	r.run(t)
	if len(r.tagged()) != 0 || r.in.count("find") != 0 {
		t.Errorf("steps = %q; want no edit and no Plex request", r.in.steps)
	}
	if r.stats.NotReached != 3 {
		t.Errorf("NotReached = %d; want 3", r.stats.NotReached)
	}
	r.wantRetry(t, "A - S01E01.mkv", "A - S01E02.mkv", "B - S01E01.mkv")
}

// A kill before mkvpropedit leaves the file untagged and unrecorded, as not
// reached rather than failed: what was read may be cut short.
func TestRun_KillBeforeEdit(t *testing.T) {
	for _, at := range []string{"show", "season", "extract", "poster", "probe"} {
		t.Run(at, func(t *testing.T) {
			r := newInterruptRun(t, at, true)
			r.run(t)
			if len(r.tagged()) != 0 {
				t.Errorf("tagged %q after the kill", r.tagged())
			}
			if r.stats.NotReached != 3 || r.stats.Failed != 0 || r.stats.Success != 0 || r.stats.PlexErrors != 0 {
				t.Errorf("stats = %+v; want 3 not reached and nothing else", r.stats)
			}
			if r.rating.IsApplied(filepath.Join(r.dir, "A", "A - S01E01.mkv"), RatingM) {
				t.Error("rating recorded as written")
			}
			if strings.Contains(r.out, "[!]") || strings.Contains(r.out, "[X]") {
				t.Errorf("the kill is reported as a failure:\n%s", r.out)
			}
			if at != "show" && !strings.Contains(r.out, "[STOP] A - S01E01.mkv: interrupted; not tagged") {
				t.Errorf("output doesn't name the stopped file:\n%s", r.out)
			}
			r.wantRetry(t, "A - S01E01.mkv", "A - S01E02.mkv", "B - S01E01.mkv")
			// Temp files written before the kill are removed.
			if at == "poster" || at == "probe" {
				if !slices.Contains(r.mkv.cleaned, "t.xml") {
					t.Errorf("cleaned %q; want the tags file", r.mkv.cleaned)
				}
			}
			if at == "probe" && !slices.Contains(r.mkv.cleaned, "p.jpg") {
				t.Errorf("cleaned %q; want the poster", r.mkv.cleaned)
			}
		})
	}
}

// A kill during mkvpropedit, which it never reaches, still records the file as
// tagged; only the Plex update is stopped.
func TestRun_KillDuringEditKeepsResult(t *testing.T) {
	r := newInterruptRun(t, "apply", true)
	path := filepath.Join(r.dir, "A", "A - S01E01.mkv")
	r.retry.Add(path) // tagging it takes it off
	r.run(t)
	if !r.rating.IsApplied(path, RatingM) {
		t.Error("rating not recorded as written")
	}
	if r.stats.Success != 1 || r.stats.NotReached != 2 || r.stats.PlexErrors != 0 {
		t.Errorf("stats = %+v; want 1 done, 2 not reached, no Plex errors", r.stats)
	}
	if !strings.Contains(r.out, "[STOP] Plex: A interrupted; not fully updated") {
		t.Errorf("output doesn't say Plex was left out of date:\n%s", r.out)
	}
	r.wantRetry(t, "A - S01E02.mkv", "B - S01E01.mkv")
}

// A stopped manual_data extra goes on the retry list like an episode.
func TestRun_InterruptWithExtras(t *testing.T) {
	r := newInterruptRun(t, "extract", true)
	r.manual["B"] = ManualEntry{Extras: map[string]ExtraEntry{"B - Trailer": {Date: "2022-01-01"}}}
	delete(r.cache.data, filepath.Join(r.dir, "A"))
	r.prompt = &scriptedPrompter{answers: []string{"s"}} // skip A
	r.tmdb.searchResults = []ShowResult{{ID: 1, Name: "A"}}
	if err := os.Remove(filepath.Join(r.dir, "B", "B - S01E01.mkv")); err != nil {
		t.Fatal(err)
	}
	r.run(t)
	if len(r.tagged()) != 0 || r.stats.NotReached != 1 || r.stats.Failed != 0 {
		t.Errorf("tagged %q, stats = %+v; want the extra not reached", r.tagged(), r.stats)
	}
	r.wantRetry(t, "B - Trailer.mkv")
}

// Once extras are tagged, the library scan that picks them up still runs after
// the first Ctrl+C, and one the kill stops isn't an error.
func TestRun_InterruptBeforeExtrasRescan(t *testing.T) {
	for _, kills := range []bool{false, true} {
		t.Run(fmt.Sprintf("kill=%v", kills), func(t *testing.T) {
			r := newInterruptRun(t, "rescan", kills)
			r.manual["B"] = ManualEntry{Extras: map[string]ExtraEntry{"B - Trailer": {Date: "2022-01-01"}}}
			r.run(t)
			want := "Plex: library re-scanned for extras."
			if kills {
				want = "[STOP] Plex: library not re-scanned for extras."
			}
			if !strings.Contains(r.out, want) || r.stats.PlexErrors != 0 {
				t.Errorf("PlexErrors = %d, output lacks %q:\n%s", r.stats.PlexErrors, want, r.out)
			}
		})
	}
}

// Without a cutoff every run takes every file, so nothing goes on the retry
// list; --ratings-only doesn't look at the cutoff.
func TestRun_InterruptLeavesRetryListAlone(t *testing.T) {
	for name, set := range map[string]func(*Config){
		"--all":          func(c *Config) { c.CutoffDate = time.Time{} },
		"--ratings-only": func(c *Config) { c.RatingsOnly = true },
	} {
		t.Run(name, func(t *testing.T) {
			r := newInterruptRun(t, "extract", true)
			set(&r.cfg)
			want := 3
			// --ratings-only doesn't tag extras, so it doesn't count this one.
			r.manual["B"] = ManualEntry{Extras: map[string]ExtraEntry{"B - Trailer": {Date: "2022-01-01"}}}
			if !r.cfg.RatingsOnly {
				want++
			}
			r.run(t)
			if len(r.tagged()) != 0 || r.stats.NotReached != want || r.stats.Failed != 0 {
				t.Errorf("tagged %q, stats = %+v; want %d not reached", r.tagged(), r.stats, want)
			}
			r.wantRetry(t)
			if r.stats.Queued {
				t.Error("summary says the files are queued")
			}
		})
	}
}

// --ratings-only finishes the file the first Ctrl+C lands in.
func TestRun_RatingsOnlyFirstInterrupt(t *testing.T) {
	r := newInterruptRun(t, "extract", false)
	r.cfg.RatingsOnly = true
	r.run(t)
	if len(r.tagged()) != 1 || r.stats.Success != 1 || r.stats.NotReached != 2 {
		t.Errorf("tagged %q, stats = %+v; want 1 done, 2 not reached", r.tagged(), r.stats)
	}
}

// A Ctrl+C at a show's prompt accepts nothing, whether the read was cancelled
// (whose blank answer would accept the match) or an answer came just before.
func TestRun_InterruptAtShowPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, ans string
		cached    bool
		found     bool
	}{
		{"match", "", false, true},
		{"match answered", "y", false, true},
		{"match declined", "n", false, true},
		{"no results answered", "42", false, false},
		{"no results", "", false, false},
		{"cached", "", true, true},
		{"cached answered", "y", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInterruptRun(t, "ask", false)
			r.prompt = intPrompter{r.in, tc.ans}
			r.cfg.ProcessAll = !tc.cached
			key := filepath.Join(r.dir, "A")
			if !tc.cached {
				delete(r.cache.data, key)
			}
			if tc.found {
				r.tmdb.searchResults = []ShowResult{{ID: 7, Name: "Wrong"}}
			}
			r.run(t)
			if _, ok := r.cache.Get(key); ok != tc.cached {
				t.Errorf("show in cache = %v; want %v", ok, tc.cached)
			}
			if len(r.tagged()) != 0 || r.stats.NotReached != 3 || r.in.count("ask") != 1 {
				t.Errorf("tagged %q, asked %d times, stats = %+v; want one question and 3 files not reached",
					r.tagged(), r.in.count("ask"), r.stats)
			}
			r.wantRetry(t, "A - S01E01.mkv", "A - S01E02.mkv", "B - S01E01.mkv")
		})
	}
}

// A Ctrl+C at the rating prompt, or a kill in the lookups before it, saves no
// rating and tags nothing: the blank answer would accept the suggestion.
func TestRun_InterruptAtRating(t *testing.T) {
	for _, tc := range []struct {
		at, ans string
		kills   bool
		source  NZRating
	}{
		{"ask", "", false, RatingR16},
		{"ask", "M", false, RatingR16},
		{"episode rating", "", true, RatingR16},
		{"show rating", "", true, RatingR16},
		{"find", "", true, RatingNone},
		{"find title", "", true, RatingNone},
		{"plex rating", "", true, RatingNone},
		{"episode rating", "", false, RatingNone},
		{"show rating", "", false, RatingNone},
		{"find", "", false, RatingNone},
		{"find title", "", false, RatingNone},
		{"plex rating", "", false, RatingNone},
	} {
		t.Run(fmt.Sprintf("%s%s kill=%v", tc.at, tc.ans, tc.kills), func(t *testing.T) {
			r := newInterruptRun(t, tc.at, tc.kills)
			r.rating = emptyRatingCache(t)
			r.tmdb.contentRating = tc.source
			r.prompt = intPrompter{r.in, tc.ans}
			if tc.at == "find title" {
				r.plex.findErr = ErrPlexNotFound
			}
			r.run(t)
			if after := r.in.steps[slices.Index(r.in.steps, tc.at)+1:]; len(after) > 1 || (len(after) == 1 && after[0] != "ask") {
				t.Errorf("steps = %q; want no lookup after %q", r.in.steps, tc.at)
			}
			if got, ok := r.rating.GetShowRating("1"); ok {
				t.Errorf("rating %q saved", got)
			}
			if len(r.tagged()) != 0 || r.stats.NotReached != 3 {
				t.Errorf("tagged %q, stats = %+v; want 3 not reached", r.tagged(), r.stats)
			}
			if tc.ans == "" && strings.Contains(r.out, "→") {
				t.Errorf("output echoes a rating nobody chose:\n%s", r.out)
			}
			if strings.Contains(r.out, "[!]") {
				t.Errorf("the kill is reported as a failure:\n%s", r.out)
			}
			r.wantRetry(t, "A - S01E01.mkv", "A - S01E02.mkv", "B - S01E01.mkv")
		})
	}
}

// An interrupt queues the files of a show not matched yet as such. Declining
// the show in a later run takes those off the retry list, so it isn't asked
// about for ever, and leaves every other entry there.
func TestRun_DecliningShowClearsInterruptedFiles(t *testing.T) {
	for _, tc := range []struct {
		name        string
		answers     []string
		searchErr   error
		found       bool
		ratingsOnly bool
		keeps       bool
	}{
		{name: "match declined", answers: []string{"n"}, found: true},
		{name: "no results skipped", answers: []string{"s"}},
		{name: "no results, n", answers: []string{"n"}},
		{name: "no results, no", answers: []string{"no"}},
		{name: "no results, blank", answers: []string{""}},
		{name: "no results, input ended", keeps: true},
		{name: "search failed", answers: []string{"s"}, searchErr: errors.New("TMDB is down"), keeps: true},
		{name: "--ratings-only", answers: []string{"n"}, found: true, ratingsOnly: true, keeps: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInterruptRun(t, "ask", false)
			delete(r.cache.data, filepath.Join(r.dir, "A"))
			if err := os.Remove(filepath.Join(r.dir, "B", "B - S01E01.mkv")); err != nil {
				t.Fatal(err)
			}
			// Queued by other runs: a failed step, and an interrupt in a show
			// whose name starts the same.
			failed := filepath.Join(r.dir, "A", "A - S01E02.mkv")
			other := filepath.Join(r.dir, "A2", "A2 - S01E01.mkv")
			r.retry.Fail(failed)
			r.retry.AddNewShow(other, filepath.Dir(other))
			r.prompt = intPrompter{r.in, ""}
			r.run(t)
			r.wantRetry(t, "A - S01E01.mkv", "A - S01E02.mkv", "A2 - S01E01.mkv")

			r.retry = onDiskRetry(t, r.retry)
			r.in = newInterrupter(t, "", false)
			r.prompt = &scriptedPrompter{answers: tc.answers}
			r.tmdb.searchErr = tc.searchErr
			r.cfg.RatingsOnly = tc.ratingsOnly
			if tc.found {
				r.tmdb.searchResults = []ShowResult{{ID: 7, Name: "Wrong"}}
			}
			r.run(t)
			want := []string{"A - S01E02.mkv", "A2 - S01E01.mkv"}
			if tc.keeps {
				want = append([]string{"A - S01E01.mkv"}, want...)
			}
			r.wantRetry(t, want...)
			if got := strings.Contains(r.out, "TMDB is down"); got != (tc.searchErr != nil) {
				t.Errorf("output reports a failed search = %v:\n%s", got, r.out)
			}
			if got := strings.Contains(r.out, "[i] 1 file(s) of A taken off the retry list."); got == tc.keeps {
				t.Errorf("output reports the dropped file = %v:\n%s", got, r.out)
			}
		})
	}
}

// Declining a show clears only what an interrupt queued for that very
// directory. A run started inside a show takes a season for a new show, and one
// started above the library takes the library for one.
func TestRun_DecliningWrongDirectoryKeepsFiles(t *testing.T) {
	for _, cached := range []string{"by path", "by name", "not yet"} {
		for _, above := range []bool{false, true} {
			t.Run(fmt.Sprintf("cached %s, above=%v", cached, above), func(t *testing.T) {
				r := newInterruptRun(t, "show", false) // B isn't reached
				show := filepath.Join(r.dir, "B")
				if cached != "by path" {
					delete(r.cache.data, show)
				}
				if cached == "by name" {
					r.cache.Set("B", "2")
				}
				if err := os.Mkdir(filepath.Join(show, "Season 1"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(show, "Season 1", "B - S01E02.mkv"), []byte("fake"), 0o644); err != nil {
					t.Fatal(err)
				}
				r.run(t)
				want := []string{"A - S01E01.mkv", "A - S01E02.mkv", "B - S01E01.mkv", "B - S01E02.mkv"}
				r.wantRetry(t, want...)
				for _, e := range r.retry.data {
					if isNew := e.newShow != ""; isNew != (cached == "not yet" && filepath.Base(e.path)[0] == 'B') {
						t.Errorf("%s queued for a new show = %v", filepath.Base(e.path), isNew)
					}
				}

				r.cfg.MediaDir = show
				if above {
					r.cfg.MediaDir = filepath.Dir(r.dir)
				}
				// An interrupt there doesn't take the entries over.
				r.retry = onDiskRetry(t, r.retry)
				r.in = newInterrupter(t, "ask", false)
				r.prompt = intPrompter{r.in, ""}
				r.run(t)
				if r.in.ctx.Err() == nil {
					t.Fatal("the run in the wrong directory wasn't interrupted")
				}
				r.wantRetry(t, want...)

				r.retry = onDiskRetry(t, r.retry)
				r.in = newInterrupter(t, "", false)
				prompter := &scriptedPrompter{answers: []string{"s"}}
				r.prompt = prompter
				r.run(t)
				if len(prompter.asked) != 1 {
					t.Errorf("asked %q; want one show declined", prompter.asked)
				}
				r.wantRetry(t, want...)
				if cached != "not yet" {
					return
				}

				// Declining the real show still clears them.
				r.retry = onDiskRetry(t, r.retry)
				r.cfg.MediaDir = r.dir
				r.prompt = &scriptedPrompter{answers: []string{"n"}}
				r.run(t)
				for _, e := range r.retry.data {
					if filepath.Base(e.path)[0] == 'B' {
						t.Errorf("%s is still queued after B was declined", filepath.Base(e.path))
					}
				}
			})
		}
	}
}

// A Ctrl+C or a kill during a new show's search asks nothing and reports no
// failed search.
func TestRun_InterruptDuringSearch(t *testing.T) {
	for _, kills := range []bool{false, true} {
		t.Run(fmt.Sprintf("kill=%v", kills), func(t *testing.T) {
			r := newInterruptRun(t, "search", kills)
			delete(r.cache.data, filepath.Join(r.dir, "A"))
			prompter := &scriptedPrompter{answers: []string{"7"}}
			r.prompt = prompter
			r.run(t)
			if len(prompter.asked) != 0 || r.stats.NotReached != 3 || strings.Contains(r.out, "[!]") {
				t.Errorf("asked %q, stats = %+v; want no question, 3 not reached and no failure:\n%s", prompter.asked, r.stats, r.out)
			}
		})
	}
}

// Tagging a file queued for a new show makes its entry an ordinary one.
func TestRetryList_NewShow(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "A")
	path := filepath.Join(dir, "A - S01E01.mkv")
	for name, touch := range map[string]func(*RetryList){
		"Add":  func(r *RetryList) { r.Add(path) },
		"Keep": func(r *RetryList) { r.Keep(path) },
		"Fail": func(r *RetryList) { r.Fail(path) },
	} {
		t.Run(name, func(t *testing.T) {
			r := emptyRetryList(t)
			r.AddNewShow(path, dir)
			touch(r)
			r.AddNewShow(path, dir) // already on the list
			r.DropNewShow(dir)
			if !r.Has(path) {
				t.Error("the entry was dropped as a new show's")
			}
		})
	}
}

// The directory a file was queued for matches in any case where paths do.
func TestRetryList_DropNewShowFoldsCase(t *testing.T) {
	for _, fold := range []bool{true, false} {
		t.Run(fmt.Sprintf("fold=%v", fold), func(t *testing.T) {
			setFoldPathCase(t, fold)
			dir := filepath.Join(t.TempDir(), "A")
			r := emptyRetryList(t)
			r.AddNewShow(filepath.Join(dir, "A - S01E01.mkv"), dir)
			want := 0
			if fold {
				want = 1
			}
			if n := r.DropNewShow(strings.ToUpper(dir)); n != want || r.Len() != 1-want {
				t.Errorf("dropped %d, %d left; want %d dropped", n, r.Len(), want)
			}
		})
	}
}

// A kill during an alt account's language push says Plex wasn't fully updated,
// even with nothing after it to stop, and records the accounts already set.
func TestApplyPlexRatings_KillDuringAltLanguage(t *testing.T) {
	r := newInterruptRun(t, "language", true)
	r.manual["A"] = ManualEntry{Language: "ja"}
	r.rating.SetLanguageApplied("1", "en-US|alt=en-US") // the alt's old entry goes, as its push may have landed
	alt2 := &fakePlexClient{}
	p := r.processor()
	p.plex = newMultiPlexClient(r.plex,
		namedPlexClient{name: altAccount, client: intPlex{&fakePlexClient{}, r.in}},
		namedPlexClient{name: alt2Account, client: alt2})
	var errs int
	out := captureStdout(t, func() {
		errs = p.applyPlexRatings(r.in.ctx, "1", "A", "A", false, r.manual["A"])
	})
	if n := strings.Count(out, "[STOP] Plex: A interrupted; not fully updated"); n != 1 || errs != 0 || strings.Contains(out, "audio language for") {
		t.Errorf("errs = %d, %d stop lines; want 0 and 1, and no success line:\n%s", errs, n, out)
	}
	if len(alt2.setLangCalls) != 0 {
		t.Error("the next account was still pushed to")
	}
	if got, _ := r.rating.GetLanguageApplied("1"); got != "ja-JP" {
		t.Errorf("recorded language = %q; want only the primary's, ja-JP", got)
	}
}

// An alt account that failed before the kill is still reported: one the show is
// hidden from is recorded, so no later run would mention it.
func TestApplyPlexRatings_KillReportsEarlierAltFailure(t *testing.T) {
	r := newInterruptRun(t, "language", true)
	r.manual["A"] = ManualEntry{Language: "ja"}
	p := r.processor()
	p.plex = newMultiPlexClient(r.plex,
		namedPlexClient{name: altAccount, client: &fakePlexClient{setLangErr: ErrPlexNotFound}},
		namedPlexClient{name: alt2Account, client: intPlex{&fakePlexClient{}, r.in}})
	out := captureStdout(t, func() { p.applyPlexRatings(r.in.ctx, "1", "A", "A", false, r.manual["A"]) })
	for _, want := range []string{`audio language for "A"; alt: hidden from account`, "[STOP] Plex: A interrupted"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "canceled") {
		t.Errorf("the kill is reported as a failure:\n%s", out)
	}
}

// A lookup that fails by itself as the first Ctrl+C lands is still reported.
func TestRun_FailureDuringFirstInterrupt(t *testing.T) {
	down := errors.New("the server is down")
	for at, set := range map[string]func(*interruptRun){
		"search": func(r *interruptRun) {
			delete(r.cache.data, filepath.Join(r.dir, "A"))
			r.tmdb.searchErr = down
		},
		"episode rating": func(r *interruptRun) { r.tmdb.episodeRatingErr = down },
		"show rating":    func(r *interruptRun) { r.tmdb.contentRatingErr = down },
		"find":           func(r *interruptRun) { r.plex.findErr = down },
		"plex rating":    func(r *interruptRun) { r.plex.contentRatingErr = down },
	} {
		t.Run(at, func(t *testing.T) {
			r := newInterruptRun(t, at, false)
			r.rating = emptyRatingCache(t)
			set(r)
			r.run(t)
			if n := strings.Count(r.out, down.Error()); n != 1 || r.stats.NotReached != 3 {
				t.Errorf("failure printed %d times, stats = %+v; want once, and 3 not reached:\n%s", n, r.stats, r.out)
			}
		})
	}
}

// Files aren't called queued when the retry list couldn't be saved.
func TestRun_InterruptRetrySaveLost(t *testing.T) {
	r := newInterruptRun(t, "show", false)
	if err := os.Mkdir(r.retry.path, 0o755); err != nil { // a rename can't replace it
		t.Fatal(err)
	}
	old := beforeFinalSave
	beforeFinalSave = func() {}
	t.Cleanup(func() { beforeFinalSave = old })
	r.run(t)
	if r.stats.LostSaves != 1 || r.stats.NotReached != 3 || r.stats.Queued {
		t.Errorf("stats = %+v; want 1 lost save, and 3 not reached but not queued", r.stats)
	}
}

// A kill during the primary account's push leaves the record as it was.
func TestApplyPlexRatings_KillDuringPrimaryLanguage(t *testing.T) {
	r := newInterruptRun(t, "language", true)
	r.manual["A"] = ManualEntry{Language: "ja"}
	r.rating.SetLanguageApplied("1", "en-US|alt=ja-JP")
	p := r.processor()
	p.plex = newMultiPlexClient(intPlex{r.plex, r.in}, namedPlexClient{name: altAccount, client: &fakePlexClient{}})
	captureStdout(t, func() { p.applyPlexRatings(r.in.ctx, "1", "A", "A", false, r.manual["A"]) })
	if got, _ := r.rating.GetLanguageApplied("1"); got != "en-US|alt=ja-JP" {
		t.Errorf("recorded language = %q; want it unchanged", got)
	}
}

// The kill ends a show's Plex update at whichever request it lands in, with
// one line and no error counted. The first Ctrl+C lets the update finish.
func TestApplyPlexRatings_Interrupt(t *testing.T) {
	for _, at := range []string{"find", "find title", "seasons", "episodes", "rate e1", "metadata", "rate s1", "rate k", "show", "language", "refresh"} {
		for _, kills := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s kill=%v", at, kills), func(t *testing.T) {
				r := newInterruptRun(t, at, kills)
				manual := ManualEntry{Dates: map[string]string{"S01E01": "2022-03-01"}}
				r.manual["A"] = manual
				r.tmdb.showDetails.OriginalLanguage = "ja"
				r.plex.seasons = []PlexSeason{{RatingKey: "s1", SeasonNumber: 1}}
				r.plex.episodesByKey = map[string][]PlexEpisodeItem{"s1": {{RatingKey: "e1", SeasonNumber: 1, EpisodeNumber: 1}}}
				if at == "find title" {
					r.plex.findErr, r.plex.titleRatingKey = ErrPlexNotFound, "k"
				}
				var errs int
				out := captureStdout(t, func() {
					errs = r.processor().applyPlexRatings(r.in.ctx, "1", "A", "A", true, manual)
				})
				if errs != 0 || strings.Contains(out, "[!]") {
					t.Errorf("errs = %d; want 0, and no failure printed:\n%s", errs, out)
				}
				wantStops, wantLast := 0, "refresh"
				if kills {
					wantStops, wantLast = 1, at
				}
				if n := strings.Count(out, "[STOP] Plex: A interrupted; not fully updated"); n != wantStops {
					t.Errorf("%d stop lines; want %d:\n%s", n, wantStops, out)
				}
				if last := r.in.steps[len(r.in.steps)-1]; last != wantLast || r.in.count(at) != 1 {
					t.Errorf("steps = %q; want them to end at %q", r.in.steps, wantLast)
				}
				if _, ok := r.rating.GetLanguageApplied("1"); ok != (!kills || at == "refresh") {
					t.Errorf("language recorded as applied = %v", ok)
				}
			})
		}
	}
}

// --deband-only finishes the file the first Ctrl+C lands in and counts the
// configured files left, which keep their names. A kill stops the file too.
func TestRunDebandOnly_Interrupt(t *testing.T) {
	for _, kills := range []bool{false, true} {
		t.Run(fmt.Sprintf("kill=%v", kills), func(t *testing.T) {
			r := newInterruptRun(t, "extract", kills)
			multi := filepath.Join(r.dir, "A", "A - S01E03E04E05.mkv")
			if err := os.WriteFile(multi, []byte("fake"), 0o644); err != nil {
				t.Fatal(err)
			}
			on := true
			r.manual["A"] = ManualEntry{Deband: &on} // B isn't configured
			r.out = captureStdout(t, func() { r.stats = r.processor().RunDebandOnly(r.in.ctx) })

			want := Stats{Success: 1, NotReached: 2}
			if kills {
				want = Stats{NotReached: 3}
			}
			if r.stats != want || len(r.tagged()) != want.Success {
				t.Errorf("stats = %+v, tagged %q; want %+v", r.stats, r.tagged(), want)
			}
			if _, err := os.Stat(multi); err != nil {
				t.Errorf("a file not reached was renamed: %v", err)
			}
			if kills && !strings.Contains(r.out, "[STOP] A - S01E01.mkv: interrupted; not tagged") {
				t.Errorf("output doesn't name the stopped file:\n%s", r.out)
			}
		})
	}
}

func TestRunDebandOnly_InterruptedBeforeStart(t *testing.T) {
	r := newInterruptRun(t, "", false)
	on := true
	r.manual["A"] = ManualEntry{Deband: &on}
	r.in.stop()
	r.out = captureStdout(t, func() { r.stats = r.processor().RunDebandOnly(r.in.ctx) })
	if r.stats != (Stats{}) || len(r.in.steps) != 0 || !strings.Contains(r.out, "[STOP] Scan interrupted") {
		t.Errorf("stats = %+v, steps = %q; want nothing listed or done, and the output to say so:\n%s", r.stats, r.in.steps, r.out)
	}
}

// A kill between a tag-only update's read and its edit starts no edit.
func TestRewriteTags_KillBeforeEdit(t *testing.T) {
	r := newInterruptRun(t, "", false)
	p := r.processor()
	path := filepath.Join(r.dir, "A", "A - S01E01.mkv")
	var ok, stopped bool
	captureStdout(t, func() {
		_, ok, stopped = p.rewriteTags(r.in.ctx, path, func(xml string) (string, error) {
			r.in.stop()
			r.in.kill()
			return xml, nil
		})
	})
	if ok || !stopped || len(r.tagged()) != 0 {
		t.Errorf("ok = %v, stopped = %v, tagged %q; want a stop before the edit", ok, stopped, r.tagged())
	}
	if !slices.Contains(r.mkv.cleaned, "t.xml") {
		t.Errorf("cleaned %q; want the tags file", r.mkv.cleaned)
	}
}

func TestInterruptedSummary(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	stats := Stats{NotReached: 3}
	if got := outcome(ctx) + notReached(ctx, stats); got != "Done." {
		t.Errorf("summary = %q before the interrupt; want %q", got, "Done.")
	}
	stop()
	if got := outcome(ctx) + notReached(ctx, stats); got != "INTERRUPTED.  Not reached: 3" {
		t.Errorf("summary = %q after the interrupt", got)
	}
	stats.Queued = true
	if got := notReached(ctx, stats); got != "  Not reached: 3 (queued for the next run)" {
		t.Errorf("summary = %q with the files queued", got)
	}
}

// useHelper makes every command the test starts run the helper mode, and
// returns a wait for it to be ready.
func useHelper(t *testing.T, mode string) (waitReady func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ready")
	t.Setenv(helperEnv, mode)
	t.Setenv(readyEnv, path)
	return func() {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(path); err == nil {
				return
			}
		}
		t.Fatal("the helper never got ready")
	}
}

// The real runner's reads survive the first Ctrl+C and report the second as
// the kill, though on Windows a killed child exits 1, which otherwise means
// warnings only: a cut-short read would pass for a file with no tags.
func TestRealMKVRunner_KilledReads(t *testing.T) {
	runner := &realMKVRunner{mkvpropedit: os.Args[0], mkvmerge: os.Args[0], mkvextract: os.Args[0]}
	for name, read := range map[string]func(context.Context) error{
		"ExtractTags":      func(ctx context.Context) error { _, err := runner.ExtractTags(ctx, "x.mkv"); return err },
		"ProbeAttachments": func(ctx context.Context) error { _, err := runner.ProbeAttachments(ctx, "x.mkv"); return err },
		"ReadTitle":        func(ctx context.Context) error { _, err := runner.ReadTitle(ctx, "x.mkv"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			waitReady := useHelper(t, "sleep")
			ctx, stop, kill := newInterruptContext()
			t.Cleanup(kill)
			result := make(chan error, 1)
			go func() { result <- read(ctx) }()
			waitReady()
			stop()
			wantRunning(t, result)
			kill()
			if err := awaitErr(t, result); !killed(ctx, err) {
				t.Errorf("err = %v; want the kill", err)
			}
		})
	}
}

// mkvpropedit edits in place, so a kill while it runs lets it finish.
func TestRealMKVRunner_EditNeverKilled(t *testing.T) {
	waitReady := useHelper(t, "slow-edit")
	path := filepath.Join(t.TempDir(), "A - S01E01.mkv")
	if err := os.WriteFile(path, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &realMKVRunner{mkvpropedit: os.Args[0], mkvextract: os.Args[0]}
	p := &Processor{mkv: runner, timer: &captureFileTimer{}}
	ctx, stop, kill := newInterruptContext()
	t.Cleanup(kill)
	result := make(chan error, 1)
	go func() {
		if _, ok, stopped := p.applyDebandOnlyMKV(ctx, path, true); !ok || stopped {
			result <- fmt.Errorf("ok = %v, stopped = %v", ok, stopped)
			return
		}
		result <- nil
	}()
	waitReady()
	stop()
	kill()
	if err := awaitErr(t, result); err != nil {
		t.Errorf("the edit in progress didn't finish: %v", err)
	}
}

// The first Ctrl+C lets a web request finish; the kill ends it with an error
// killed recognises through each client's wrapping.
func TestRequests_OnlyTheKillEndsThem(t *testing.T) {
	arrived := make(chan struct{}, 8)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-req.Context().Done():
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // before Close, which waits for handlers
	plex := newHTTPPlexClient(srv.URL, "tok")
	for name, send := range map[string]func(context.Context) error{
		"TMDB": func(ctx context.Context) error {
			_, err := newHTTPTMDBClient("key", srv.URL).GetShow(ctx, "1")
			return err
		},
		"poster":           func(ctx context.Context) error { _, err := (&realMKVRunner{}).DownloadPoster(ctx, srv.URL); return err },
		"Plex GET":         func(ctx context.Context) error { _, err := plex.GetSeasons(ctx, "1"); return err },
		"Plex rating":      func(ctx context.Context) error { return plex.SetContentRating(ctx, "1", PlexTypeShow, RatingM) },
		"Plex metadata":    func(ctx context.Context) error { return plex.SetEpisodeMetadata(ctx, "1", "t", "") },
		"Plex language":    func(ctx context.Context) error { return plex.SetAudioLanguage(ctx, "1", AudioLangs{Default: "ja"}) },
		"Plex refresh":     func(ctx context.Context) error { return plex.RefreshMetadata(ctx, "1") },
		"Plex library":     func(ctx context.Context) error { return plex.RefreshLibraries(ctx) },
		"Plex show lookup": func(ctx context.Context) error { _, err := plex.FindShowByTMDBID(ctx, "1"); return err },
		"classification": func(ctx context.Context) error {
			_, err := newClassificationSource().fetch(ctx, srv.URL)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, stop, kill := newInterruptContext()
			t.Cleanup(kill)
			result := make(chan error, 1)
			go func() { result <- send(ctx) }()
			select {
			case <-arrived:
			case err := <-result:
				t.Fatalf("ended before its request arrived: %v", err)
			}
			stop()
			select {
			case err := <-result:
				t.Fatalf("the first interrupt ended the request: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			kill()
			if err := awaitErr(t, result); !killed(ctx, err) {
				t.Errorf("err = %v; want the kill", err)
			}
		})
	}
}

// killed is only the kill: not a failure of the same moment, and not a cancel
// without one.
func TestKilled(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	stop()
	if killed(ctx, context.Canceled) {
		t.Error("killed before the kill")
	}
	kill()
	if killed(ctx, nil) || killed(ctx, errors.New("HTTP 500")) {
		t.Error("killed for an error that isn't the kill's")
	}
	if !killed(ctx, fmt.Errorf("get: %w", context.Canceled)) {
		t.Error("not killed for the kill's own error")
	}
}
