package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// intTMDB is TMDB, as a rating source too, whose lookups are steps of in. It
// matches each title to itself as the ID, unless noMatch is set.
type intTMDB struct {
	in      *interrupter
	poster  string
	rating  NZRating
	noMatch bool
	err     error // what a details lookup fails with
}

func (f *intTMDB) details(title string) MovieDetails {
	return MovieDetails{Title: title, ReleaseDate: "2001-02-03", OriginalLanguage: "ja", PosterPath: f.poster}
}

func (f *intTMDB) SearchAndFetch(_ context.Context, title, _ string) (string, MovieDetails, error) {
	if err := f.in.step("search"); err != nil || f.noMatch {
		return "", MovieDetails{}, err
	}
	return title, f.details(title), nil
}

func (f *intTMDB) GetMovieDetails(_ context.Context, id string) (MovieDetails, error) {
	if err := cmp.Or(f.in.step("details"), f.err); err != nil {
		return MovieDetails{}, err
	}
	return f.details(id), nil
}

func (f *intTMDB) Name() string { return "TMDB" }

func (f *intTMDB) FetchRating(context.Context, string, string) (NZRating, error) {
	if err := f.in.step("source"); err != nil {
		return RatingNone, err
	}
	return f.rating, nil
}

// intPlex is one Plex account whose requests are steps of in, each named with
// the account's prefix.
type intPlex struct {
	*fakePlexMovieClient
	in     *interrupter
	prefix string
}

func (f intPlex) FindMovieByTMDBID(ctx context.Context, id string) (string, error) {
	if err := f.in.step(f.prefix + "find"); err != nil {
		return "", err
	}
	return f.fakePlexMovieClient.FindMovieByTMDBID(ctx, id)
}

func (f intPlex) FindMovieByTitle(ctx context.Context, title, year string) (string, error) {
	if err := f.in.step(f.prefix + "find title"); err != nil {
		return "", err
	}
	return f.fakePlexMovieClient.FindMovieByTitle(ctx, title, year)
}

func (f intPlex) GetContentRating(ctx context.Context, rk string) (NZRating, error) {
	if err := f.in.step(f.prefix + "plex rating"); err != nil {
		return RatingNone, err
	}
	return f.fakePlexMovieClient.GetContentRating(ctx, rk)
}

func (f intPlex) SetContentRating(ctx context.Context, rk string, r NZRating) error {
	if err := f.in.step(f.prefix + "rate"); err != nil {
		return err
	}
	return f.fakePlexMovieClient.SetContentRating(ctx, rk, r)
}

func (f intPlex) SetMovieStreams(ctx context.Context, rk string, langs AudioLangs) (bool, bool, error) {
	if err := f.in.step(f.prefix + "streams"); err != nil {
		return false, false, err
	}
	return f.fakePlexMovieClient.SetMovieStreams(ctx, rk, langs)
}

// intApplier's Apply is the real one's read of the old tags, which a kill
// fails, then its edit.
type intApplier struct {
	*fakeApplier
	in *interrupter
}

func (a intApplier) Apply(ctx context.Context, path, title, date, tagsPath, posterPath string) error {
	if err := a.in.step("apply"); err != nil {
		return fmt.Errorf("tags: %w", err)
	}
	return a.fakeApplier.Apply(ctx, path, title, date, tagsPath, posterPath)
}

// intTagger is a fakeMKVTagger whose read is a step of in. Its write and edit
// are steps too, but the kill never fails them.
type intTagger struct {
	*fakeMKVTagger
	in *interrupter
}

func (f intTagger) ExtractTags(ctx context.Context, path string) (string, error) {
	if err := f.in.step("extract"); err != nil {
		return "", err
	}
	return f.fakeMKVTagger.ExtractTags(ctx, path)
}

func (f intTagger) WriteTempTags(xml string) (string, error) {
	_ = f.in.step("write tags")
	return f.fakeMKVTagger.WriteTempTags(xml)
}

func (f intTagger) ApplyTags(path, tagsPath string) error {
	_ = f.in.step("edit")
	return f.fakeMKVTagger.ApplyTags(path, tagsPath)
}

// interruptRun is a library of three movies, each unknown to the cache, and
// what a run did with it.
type interruptRun struct {
	in      *interrupter
	dir     string
	cache   *MovieRatingCache
	tmdb    *intTMDB
	applier *fakeApplier
	tagger  *fakeMKVTagger
	plex    PlexMovieClient
	ans     string // the prompts' answer; "" is the prompter's cancelled read

	stats Stats
	out   string
}

func newInterruptRun(t *testing.T, at string, kills bool) *interruptRun {
	t.Helper()
	setTempDir(t) // t.TempDir isn't in it, so wantNoTemp sees only the run's files
	in := newInterrupter(t, at, kills)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if in.step("poster") != nil {
			<-req.Context().Done() // an answer could reach the client before the kill does
			return
		}
		_, _ = io.WriteString(w, "\xff\xd8\xff\xe0\x00\x10JFIF\x00jpegdata")
	}))
	t.Cleanup(srv.Close)
	old := tmdbImageBase
	tmdbImageBase = srv.URL
	t.Cleanup(func() { tmdbImageBase = old })

	r := &interruptRun{
		in:      in,
		dir:     t.TempDir(),
		cache:   makeCache(t),
		tmdb:    &intTMDB{in: in, poster: "/p.jpg", rating: RatingM},
		applier: &fakeApplier{},
		tagger:  &fakeMKVTagger{available: true, extractedXML: "<Tags></Tags>"},
		plex:    intPlex{&fakePlexMovieClient{tmdbRatingKey: "10", contentRating: RatingPG}, in, ""},
		ans:     "M",
	}
	for _, name := range []string{"Alpha (2001).mkv", "Beta (2001).mkv", "Gamma (2001).mkv"} {
		writeMovieFile(t, r.dir, name)
	}
	return r
}

func (r *interruptRun) resolver() *MovieRatingResolver {
	ask := func(string) (string, error) {
		_ = r.in.step("ask")
		if r.ans == "" {
			return "", r.in.ctx.Err()
		}
		return r.ans, nil
	}
	return newMovieRatingResolver([]RatingSource{r.tmdb}, r.cache, false, false, r.plex, ask)
}

func (r *interruptRun) runMain(t *testing.T) {
	t.Helper()
	r.out = captureStdout(t, func() {
		r.stats = walkAndProcess(r.in.ctx, r.dir, r.tmdb, intApplier{r.applier, r.in}, &fakeFileTimer{}, r.resolver(), r.cache, nil, time.Time{})
	})
}

func (r *interruptRun) runRatings(t *testing.T) {
	t.Helper()
	r.out = captureStdout(t, func() {
		r.stats = walkRatingsOnly(r.in.ctx, r.dir, r.tmdb, intTagger{r.tagger, r.in}, &fakeFileTimer{}, r.resolver(), r.cache)
	})
}

// wantNoTemp checks the run left no temp file behind.
func wantNoTemp(t *testing.T) {
	t.Helper()
	left, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		if strings.HasPrefix(e.Name(), "mkv-movie") {
			t.Errorf("left temp file %s", e.Name())
		}
	}
}

// The first Ctrl+C leaves a file still at its lookups and lets any other
// finish; the kill leaves one mkvpropedit hasn't started on. Neither starts the
// next file, and the count of files left is exact.
func TestRun_Interrupted(t *testing.T) {
	for _, tc := range []struct {
		at     string
		kills  bool
		tagged int
		last   string // the last step the run took
	}{
		{"search", false, 0, "search"},
		{"source", false, 0, "source"},
		{"ask", false, 0, "ask"},
		{"poster", false, 1, "streams"},
		{"apply", false, 1, "streams"},
		{"find", false, 1, "streams"},
		{"rate", false, 1, "streams"},
		{"streams", false, 1, "streams"},
		{"search", true, 0, "search"},
		{"source", true, 0, "source"},
		{"ask", true, 0, "ask"},
		{"poster", true, 0, "poster"},
		{"apply", true, 0, "apply"},
		{"find", true, 1, "find"},
		{"rate", true, 1, "streams"},
		{"streams", true, 1, "streams"},
	} {
		t.Run(fmt.Sprintf("%s kill=%v", tc.at, tc.kills), func(t *testing.T) {
			r := newInterruptRun(t, tc.at, tc.kills)
			r.runMain(t)
			if want := (Stats{Updated: tc.tagged, NotReached: 3 - tc.tagged}); r.stats != want {
				t.Errorf("stats = %+v; want %+v\n%s", r.stats, want, r.out)
			}
			if len(r.applier.calls) != tc.tagged {
				t.Errorf("%d files tagged; want %d", len(r.applier.calls), tc.tagged)
			}
			if last := r.in.steps[len(r.in.steps)-1]; last != tc.last || r.in.count("search") != 1 {
				t.Errorf("steps = %q; want one search, and %q last", r.in.steps, tc.last)
			}
			if strings.Contains(r.out, "[!]") || strings.Contains(r.out, "[ERR]") {
				t.Errorf("the interrupt was reported as a failure:\n%s", r.out)
			}
			if got := strings.Contains(r.out, "[STOP]    Alpha (2001).mkv (interrupted; not tagged)"); got != (tc.tagged == 0) {
				t.Errorf("file reported as stopped = %v:\n%s", got, r.out)
			}
			if _, ok := r.cache.Get("Alpha"); ok != (tc.tagged == 1 || tc.at == "poster" || tc.at == "apply") {
				t.Errorf("rating cached = %v", ok)
			}
			// The match is kept once found, so it isn't searched for again.
			if got := r.cache.GetTMDBID("Alpha:2001") != ""; got != (tc.at != "search" || !tc.kills) {
				t.Errorf("match cached = %v", got)
			}
			for at, line := range map[string]string{"find": "rating and streams not pushed", "rate": "rating not pushed", "streams": "streams not set on every account"} {
				if got := strings.Contains(r.out, "[STOP] Plex: interrupted – "+line+"\n"); tc.at == at && got != tc.kills {
					t.Errorf("Plex update reported as stopped = %v; want %v:\n%s", got, tc.kills, r.out)
				}
			}
			_, pushed := r.cache.GetPlexRating("Alpha")
			if want := tc.tagged == 1 && (!tc.kills || tc.at == "streams"); pushed != want {
				t.Errorf("Plex rating recorded = %v; want %v", pushed, want)
			}
			if _, set := r.cache.GetStreamsApplied("Alpha"); set != (tc.tagged == 1 && !tc.kills) {
				t.Errorf("streams recorded = %v", set)
			}
			wantNoTemp(t)
		})
	}
}

// Without MKVToolNix, a file whose Plex update the kill ends isn't reached. One
// that Plex had already refused is still an error.
func TestRun_KilledPlexWithoutTools(t *testing.T) {
	for _, tc := range []struct {
		at         string
		rateErr    error
		streamsSet bool // by an earlier run
		want       Stats
	}{
		{"find", nil, false, Stats{NotReached: 3}},
		{"rate", nil, false, Stats{NotReached: 3}},
		{"rate", nil, true, Stats{NotReached: 3}},
		{"streams", nil, false, Stats{NotReached: 3}},
		{"streams", errors.New("boom"), false, Stats{Errors: 1, NotReached: 2}},
	} {
		t.Run(fmt.Sprintf("%s %v streams set=%v", tc.at, tc.rateErr, tc.streamsSet), func(t *testing.T) {
			r := newInterruptRun(t, tc.at, true)
			if tc.streamsSet {
				r.cache.SetStreamsApplied("Alpha", "ja")
			}
			r.plex = intPlex{&fakePlexMovieClient{tmdbRatingKey: "10", setRatingErr: tc.rateErr}, r.in, ""}
			r.out = captureStdout(t, func() {
				r.stats = walkAndProcess(r.in.ctx, r.dir, r.tmdb, nil, &fakeFileTimer{}, r.resolver(), r.cache, nil, time.Time{})
			})
			if r.stats != tc.want {
				t.Errorf("stats = %+v; want %+v\n%s", r.stats, tc.want, r.out)
			}
			if got := strings.Contains(r.out, "[STOP]    Alpha (2001).mkv (interrupted; Plex update not finished)"); got != (tc.rateErr == nil) {
				t.Errorf("file reported as stopped = %v:\n%s", got, r.out)
			}
		})
	}
}

// Without an interrupt every file is processed and none counts as not reached.
func TestRun_Uninterrupted(t *testing.T) {
	r := newInterruptRun(t, "", false)
	r.runMain(t)
	if want := (Stats{Updated: 3}); r.stats != want {
		t.Errorf("stats = %+v; want %+v\n%s", r.stats, want, r.out)
	}
}

// A Ctrl+C before the scan ends it, and says so.
func TestRun_InterruptedScan(t *testing.T) {
	r := newInterruptRun(t, "", false)
	r.in.stop()
	r.runMain(t)
	if r.stats != (Stats{}) || len(r.in.steps) != 0 || !strings.Contains(r.out, "[STOP] Scan interrupted") {
		t.Errorf("stats = %+v, steps = %q; want nothing started:\n%s", r.stats, r.in.steps, r.out)
	}
}

// At a prompt, the Ctrl+C neither accepts the default nor caches anything.
func TestRun_InterruptedPrompt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		noMatch bool
		rating  NZRating
	}{{"rating", false, RatingM}, {"Plex default", false, RatingNone}, {"TMDB ID", true, RatingM}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInterruptRun(t, "ask", false)
			r.ans, r.tmdb.noMatch, r.tmdb.rating = "", tc.noMatch, tc.rating
			r.runMain(t)
			if r.stats != (Stats{NotReached: 3}) || r.in.count("ask") != 1 {
				t.Errorf("stats = %+v, %d prompts; want 3 not reached after one\n%s", r.stats, r.in.count("ask"), r.out)
			}
			if len(r.cache.data.Movies) != 0 || strings.Contains(r.out, "→") {
				t.Errorf("ratings %v cached:\n%s", r.cache.data.Movies, r.out)
			}
		})
	}
}

// Ctrl+C during the lookups before a prompt asks nothing.
func TestRun_InterruptedBeforePrompt(t *testing.T) {
	for _, tc := range []struct {
		at      string
		kills   bool
		noMatch bool
	}{
		{"search", false, true},
		{"find", false, false},
		{"plex rating", false, false},
		{"find", true, false},
		{"plex rating", true, false},
	} {
		t.Run(fmt.Sprintf("%s kill=%v", tc.at, tc.kills), func(t *testing.T) {
			r := newInterruptRun(t, tc.at, tc.kills)
			r.tmdb.noMatch, r.tmdb.rating = tc.noMatch, RatingNone // so Plex's rating is looked up
			r.runMain(t)
			if r.stats != (Stats{NotReached: 3}) || r.in.count("ask") != 0 || strings.Contains(r.out, "[!]") {
				t.Errorf("stats = %+v, steps = %q; want 3 not reached, nothing asked\n%s", r.stats, r.in.steps, r.out)
			}
			if tc.at == "find" && r.in.count("plex rating") != 0 {
				t.Error("Plex's rating fetched after the interrupt")
			}
		})
	}
}

// A lookup of an answered TMDB ID that the Ctrl+C lands in isn't asked again. A
// match is recorded, a failure printed, and the kill is neither.
func TestRun_InterruptedTMDBIDCheck(t *testing.T) {
	for _, tc := range []struct {
		name          string
		kills         bool
		err           error
		cached, print bool
	}{
		{"match", false, nil, true, false},
		{"failure", false, errors.New("status 404"), false, true},
		{"kill", true, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInterruptRun(t, "details", tc.kills)
			r.ans, r.tmdb.noMatch, r.tmdb.err = "42", true, tc.err
			r.runMain(t)
			if r.stats != (Stats{NotReached: 3}) || r.in.count("ask") != 1 {
				t.Errorf("stats = %+v, steps = %q\n%s", r.stats, r.in.steps, r.out)
			}
			if got := r.cache.GetTMDBID("Alpha:2001") == "42"; got != tc.cached {
				t.Errorf("match cached = %v; want %v", got, tc.cached)
			}
			if got := strings.Contains(r.out, "[!] TMDB ID 42: "); got != tc.print {
				t.Errorf("failure printed = %v; want %v:\n%s", got, tc.print, r.out)
			}
		})
	}
}

// An ID typed just as the Ctrl+C lands isn't acted on.
func TestRun_InterruptedTMDBIDAnswer(t *testing.T) {
	r := newInterruptRun(t, "ask", false)
	r.ans, r.tmdb.noMatch = "42", true
	r.runMain(t)
	if r.stats != (Stats{NotReached: 3}) || r.in.count("details") != 0 || r.cache.GetTMDBID("Alpha:2001") != "" {
		t.Errorf("stats = %+v, steps = %q; want the answer dropped\n%s", r.stats, r.in.steps, r.out)
	}
}

// A cached match goes straight to the details lookup, which a kill leaves the
// file at without an error.
func TestRun_KilledDetails(t *testing.T) {
	r := newInterruptRun(t, "details", true)
	r.cache.SetTMDBID("Alpha:2001", "Alpha")
	r.runMain(t)
	if r.stats != (Stats{NotReached: 3}) || strings.Contains(r.out, "[ERR]") {
		t.Errorf("stats = %+v:\n%s", r.stats, r.out)
	}
}

// A lookup that fails, unkilled, as the Ctrl+C lands is still a failure.
func TestRun_FailureDuringInterrupt(t *testing.T) {
	r := newInterruptRun(t, "details", false)
	r.cache.SetTMDBID("Alpha:2001", "Alpha")
	r.tmdb.err = errors.New("status 500")
	r.runMain(t)
	if r.stats != (Stats{Errors: 1, NotReached: 2}) || !strings.Contains(r.out, "status 500") {
		t.Errorf("stats = %+v:\n%s", r.stats, r.out)
	}
}

// Files older than the cutoff aren't counted as not reached.
func TestRun_InterruptedWithCutoff(t *testing.T) {
	r := newInterruptRun(t, "streams", false)
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(r.dir, "Gamma (2001).mkv"), old, old); err != nil {
		t.Fatal(err)
	}
	r.out = captureStdout(t, func() {
		r.stats = walkAndProcess(r.in.ctx, r.dir, r.tmdb, intApplier{r.applier, r.in}, &fakeFileTimer{}, r.resolver(), r.cache, nil, old.AddDate(1, 0, 0))
	})
	if want := (Stats{Updated: 1, SkippedOld: 1, NotReached: 1}); r.stats != want {
		t.Errorf("stats = %+v; want %+v", r.stats, want)
	}
}

// A lost last save is reported whether or not the run was interrupted.
func TestRun_LostSave(t *testing.T) {
	setBeforeFinalSave(t, func() {})
	for _, at := range []string{"", "streams"} {
		r := newInterruptRun(t, at, false)
		r.cache, _ = LoadMovieRatingCache(filepath.Join(t.TempDir(), "missing", "cache.json"))
		r.runMain(t)
		if !r.stats.LostSave {
			t.Errorf("at %q: LostSave = false:\n%s", at, r.out)
		}
	}
}

// A kill during an alt account's turn records the accounts done before it, so
// a later run sets the rest, and names an alt that failed before it.
func TestRun_KilledAltStreams(t *testing.T) {
	for _, tc := range []struct {
		at, record, suffix string
		altErr             error
	}{
		{"streams", "", "", nil},
		{"alt streams", "ja", "", nil},
		{"alt2 streams", "ja|alt=ja", "", nil},
		{"alt2 streams", "ja", "; alt: boom", errors.New("boom")},
	} {
		t.Run(tc.at+tc.suffix, func(t *testing.T) {
			r := newInterruptRun(t, tc.at, true)
			account := func(prefix string, err error) PlexMovieClient {
				return intPlex{&fakePlexMovieClient{tmdbRatingKey: "10", setStreamsErr: err}, r.in, prefix}
			}
			r.plex = newMultiPlexMovieClient(account("", nil),
				namedPlexMovieClient{name: altAccount, client: account("alt ", tc.altErr)},
				namedPlexMovieClient{name: alt2Account, client: account("alt2 ", nil)})
			r.runMain(t)
			if got, _ := r.cache.GetStreamsApplied("Alpha"); got != tc.record {
				t.Errorf("record = %q; want %q", got, tc.record)
			}
			want := "[STOP] Plex: interrupted – streams not set on every account" + tc.suffix + "\n"
			if !strings.Contains(r.out, want) || strings.Contains(r.out, "[!]") {
				t.Errorf("output lacks %q:\n%s", want, r.out)
			}
			if r.stats != (Stats{Updated: 1, NotReached: 2}) {
				t.Errorf("stats = %+v", r.stats)
			}
		})
	}
}

// A kill during an alt's turn drops that alt's old entry: its language changed,
// so it isn't done.
func TestSetStreamsPending_KillDropsOldAltEntry(t *testing.T) {
	in := newInterrupter(t, "alt streams", true)
	mc := newMultiPlexMovieClient(intPlex{&fakePlexMovieClient{}, in, ""},
		namedPlexMovieClient{name: altAccount, client: intPlex{&fakePlexMovieClient{}, in, "alt "}}).(*multiPlexMovieClient)
	_, _, record, err := mc.setStreamsPending(in.ctx, "10", AudioLangs{Default: "ja"}, "ja|alt=en")
	if !killed(in.ctx, err) || record != "ja" || mc.altErrSuffix() != "" {
		t.Errorf("record %q, suffix %q, err %v; want ja and the kill", record, mc.altErrSuffix(), err)
	}
}

// --ratings-only stops as the main pass does. A kill after the tags were
// written, or found written already, leaves the push for the next run.
func TestRatingsOnly_Interrupted(t *testing.T) {
	for _, tc := range []struct {
		at      string
		kills   bool
		applied bool // the file's tags hold the rating already
		edits   int
		stats   Stats
		pushed  bool
		line    string
	}{
		{"search", false, false, 0, Stats{NotReached: 3}, false, "(interrupted; not tagged)"},
		{"source", false, false, 0, Stats{NotReached: 3}, false, "(interrupted; not tagged)"},
		{"ask", false, false, 0, Stats{NotReached: 3}, false, "(interrupted; not tagged)"},
		{"extract", false, false, 1, Stats{Updated: 1, NotReached: 2}, true, "[UPDATED]"},
		{"write tags", false, false, 1, Stats{Updated: 1, NotReached: 2}, true, "[UPDATED]"},
		{"edit", false, false, 1, Stats{Updated: 1, NotReached: 2}, true, "[UPDATED]"},
		{"find", false, false, 1, Stats{Updated: 1, NotReached: 2}, true, "[UPDATED]"},
		{"rate", false, false, 1, Stats{Updated: 1, NotReached: 2}, true, "[UPDATED]"},
		{"extract", true, false, 0, Stats{NotReached: 3}, false, "(interrupted; not tagged)"},
		{"write tags", true, false, 0, Stats{NotReached: 3}, false, "(interrupted; not tagged)"},
		{"edit", true, false, 1, Stats{Updated: 1, NotReached: 2}, false, "[UPDATED]"},
		{"find", true, false, 1, Stats{Updated: 1, NotReached: 2}, false, "[UPDATED]"},
		{"rate", true, false, 1, Stats{Updated: 1, NotReached: 2}, false, "[UPDATED]"},
		{"details", true, true, 0, Stats{NotReached: 3}, false, "(interrupted; Plex not updated)"},
		{"find", true, true, 0, Stats{NotReached: 3}, false, "(interrupted; Plex not updated)"},
		{"rate", true, true, 0, Stats{NotReached: 3}, false, "(interrupted; Plex not updated)"},
	} {
		t.Run(fmt.Sprintf("%s kill=%v applied=%v", tc.at, tc.kills, tc.applied), func(t *testing.T) {
			r := newInterruptRun(t, tc.at, tc.kills)
			if tc.applied {
				path := filepath.Join(r.dir, "Alpha (2001).mkv")
				r.cache.SetTMDBID("Alpha:2001", "Alpha")
				r.cache.Set("Alpha", RatingM)
				r.cache.SetFileTMDBID(path, "Alpha")
				r.cache.MarkApplied(path, RatingM)
			}
			r.runRatings(t)
			if r.stats != tc.stats || len(r.tagger.appliedPaths) != tc.edits {
				t.Errorf("stats = %+v, %d edits; want %+v, %d\n%s", r.stats, len(r.tagger.appliedPaths), tc.stats, tc.edits, r.out)
			}
			if _, ok := r.cache.GetPlexRating("Alpha"); ok != tc.pushed {
				t.Errorf("push recorded = %v; want %v", ok, tc.pushed)
			}
			if stopped := strings.Contains(r.out, "[STOP] Plex: interrupted – rating not pushed\n"); stopped != (tc.kills && !tc.pushed && !strings.Contains(tc.line, "not tagged")) {
				t.Errorf("push reported as stopped = %v:\n%s", stopped, r.out)
			}
			if !strings.Contains(r.out, tc.line) || strings.Contains(r.out, "[!]") || strings.Contains(r.out, "[ERR]") {
				t.Errorf("want %q and no failure:\n%s", tc.line, r.out)
			}
		})
	}
}

// A file whose tags failed is still an error when the kill then ends its push.
func TestRatingsOnly_TagsFailedThenKilled(t *testing.T) {
	r := newInterruptRun(t, "find", true)
	r.tagger.extractErr = errors.New("boom")
	r.runRatings(t)
	if r.stats != (Stats{Errors: 1, NotReached: 2}) || !strings.Contains(r.out, "tags not written") {
		t.Errorf("stats = %+v:\n%s", r.stats, r.out)
	}
}

// A kill during the details lookup of a movie whose rating isn't cached.
func TestRatingsOnly_KilledDetails(t *testing.T) {
	r := newInterruptRun(t, "details", true)
	r.cache.SetTMDBID("Alpha:2001", "Alpha")
	r.runRatings(t)
	if r.stats != (Stats{NotReached: 3}) || strings.Contains(r.out, "[ERR]") {
		t.Errorf("stats = %+v:\n%s", r.stats, r.out)
	}
}

// --deband-only finishes the file in progress, unless a kill comes before its
// edit, and counts only the files it was due to edit.
func TestDebandOnly_Interrupted(t *testing.T) {
	deband := true
	for _, tc := range []struct {
		at    string
		kills bool
		stats Stats
	}{
		{"extract", false, Stats{Updated: 1, NotReached: 2}},
		{"edit", false, Stats{Updated: 1, NotReached: 2}},
		{"extract", true, Stats{NotReached: 3}},
		{"write tags", true, Stats{NotReached: 3}},
		{"edit", true, Stats{Updated: 1, NotReached: 2}},
	} {
		t.Run(fmt.Sprintf("%s kill=%v", tc.at, tc.kills), func(t *testing.T) {
			r := newInterruptRun(t, tc.at, tc.kills)
			manual := map[string]MovieManualEntry{"Alpha (2001)": {Deband: &deband}, "Gamma (2001)": {Deband: &deband}, "Delta (2001)": {Deband: &deband}}
			writeMovieFile(t, r.dir, "Delta (2001).mkv")
			r.out = captureStdout(t, func() {
				r.stats = runDebandOnly(r.in.ctx, r.dir, manual, intTagger{r.tagger, r.in}, &fakeFileTimer{})
			})
			if r.stats != tc.stats || len(r.tagger.appliedPaths) != tc.stats.Updated {
				t.Errorf("stats = %+v, %d edits; want %+v\n%s", r.stats, len(r.tagger.appliedPaths), tc.stats, r.out)
			}
			if tc.at == "write tags" && len(r.tagger.cleanedPaths) == 0 {
				t.Error("the temp tags file wasn't removed")
			}
			if strings.Contains(r.out, "[!]") || strings.Contains(r.out, "[X]") {
				t.Errorf("the interrupt was reported as a failure:\n%s", r.out)
			}
		})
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

// Reading tags survives the first Ctrl+C and reports the second as the kill,
// though on Windows a killed mkvextract exits 1, which otherwise means warnings
// only: the cut-short read would pass for a file with no tags, and the edit
// would then drop the ones it has.
func TestReal_KilledRead(t *testing.T) {
	tagger := &realMKVTagger{mkvpropedit: os.Args[0], mkvextract: os.Args[0]}
	applier := &realMKVApplier{path: filepath.Join(t.TempDir(), "never-run"), extractTags: tagger.ExtractTags}
	fresh := filepath.Join(t.TempDir(), "tags.xml")
	if err := os.WriteFile(fresh, []byte("<Tags></Tags>"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func(context.Context) error{
		"ExtractTags": func(ctx context.Context) error { _, err := tagger.ExtractTags(ctx, "x.mkv"); return err },
		"Apply":       func(ctx context.Context) error { return applier.Apply(ctx, "x.mkv", "T", "2001", fresh, "") },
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

// A kill that comes once the tags are read stops the applier before its edit.
func TestRealMKVApplier_KillBeforeEdit(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	stop()
	kill()
	applier := &realMKVApplier{path: filepath.Join(t.TempDir(), "never-run")}
	if err := applier.Apply(ctx, "x.mkv", "T", "2001", "", ""); !killed(ctx, err) {
		t.Errorf("err = %v; want the kill", err)
	}
}

// mkvpropedit edits in place, so a kill while it runs lets it finish.
func TestReal_EditNeverKilled(t *testing.T) {
	fresh := filepath.Join(t.TempDir(), "tags.xml")
	if err := os.WriteFile(fresh, []byte("<Tags></Tags>"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := writeMovieFile(t, t.TempDir(), "Alpha (2001).mkv")
	tagger := &realMKVTagger{mkvpropedit: os.Args[0], mkvextract: os.Args[0]}
	noTags := func(context.Context, string) (string, error) { return "", nil }
	for name, edit := range map[string]func(context.Context) error{
		"applier": func(ctx context.Context) error {
			return (&realMKVApplier{path: os.Args[0], extractTags: noTags}).Apply(ctx, path, "T", "2001", fresh, "")
		},
		"tagger": func(ctx context.Context) error {
			if _, ok, stopped := applyDebandOnlyFile(ctx, path, true, tagger, &fakeFileTimer{}); !ok || stopped {
				return fmt.Errorf("ok = %v, stopped = %v", ok, stopped)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			waitReady := useHelper(t, "slow-edit")
			ctx, stop, kill := newInterruptContext()
			t.Cleanup(kill)
			result := make(chan error, 1)
			go func() { result <- edit(ctx) }()
			waitReady()
			stop()
			kill()
			if err := awaitErr(t, result); err != nil {
				t.Errorf("the edit in progress didn't finish: %v", err)
			}
			// On Windows a killed edit exits 1, which passes for warnings only.
			if _, err := os.Stat(os.Getenv(readyEnv) + ".done"); err != nil {
				t.Errorf("the edit in progress was cut short: %v", err)
			}
		})
	}
}

// Every tool is started out of reach of the terminal's Ctrl+C, which would
// otherwise end mkvpropedit part-way through an edit in place.
func TestReal_ToolsIsolated(t *testing.T) {
	useHelper(t, "isolated")
	tags := filepath.Join(t.TempDir(), "tags.xml")
	if err := os.WriteFile(tags, []byte("<Tags></Tags>"), 0o644); err != nil {
		t.Fatal(err)
	}
	tagger := &realMKVTagger{mkvpropedit: os.Args[0], mkvextract: os.Args[0]}
	_, extractErr := tagger.ExtractTags(t.Context(), "x.mkv")
	applyErr := tagger.ApplyTags("x.mkv", tags)
	editErr := (&realMKVApplier{path: os.Args[0]}).Apply(t.Context(), "x.mkv", "T", "2001", "", "")
	if err := errors.Join(extractErr, applyErr, editErr); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(os.Getenv(readyEnv))
	if err != nil {
		t.Fatal(err)
	}
	if want := "true\ntrue\ntrue\n"; string(got) != want {
		t.Errorf("mkvextract, tag edit, full edit isolated = %q; want %q", got, want)
	}
}

// The first Ctrl+C lets a web request finish; the kill ends it with an error
// killed recognises through each client's wrapping.
func TestRequests_OnlyTheKillEndsThem(t *testing.T) {
	arrived := make(chan struct{}, 8)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body) // or a cancelled POST isn't noticed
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
	plex := newHTTPPlexMovieClient(srv.URL, "tok")
	plexTV := newPlexTVClient(srv.URL, srv.URL, "tok")
	tmdb := newTMDBMovieSource("key")
	tmdb.httpClient.Transport = &redirectTransport{target: srv.URL}
	for name, send := range map[string]func(context.Context) error{
		"TMDB search":     func(ctx context.Context) error { _, _, err := tmdb.SearchAndFetch(ctx, "Heat", "1995"); return err },
		"TMDB details":    func(ctx context.Context) error { _, err := tmdb.GetMovieDetails(ctx, "1"); return err },
		"TMDB rating":     func(ctx context.Context) error { _, err := tmdb.FetchRating(ctx, "1", "Heat"); return err },
		"poster":          func(ctx context.Context) error { _, err := downloadPoster(ctx, srv.URL); return err },
		"Plex lookup":     func(ctx context.Context) error { _, err := plex.FindMovieByTMDBID(ctx, "1"); return err },
		"Plex title":      func(ctx context.Context) error { _, err := plex.FindMovieByTitle(ctx, "Heat", "1995"); return err },
		"Plex get rating": func(ctx context.Context) error { _, err := plex.GetContentRating(ctx, "1"); return err },
		"Plex set rating": func(ctx context.Context) error { return plex.SetContentRating(ctx, "1", RatingM) },
		"Plex streams": func(ctx context.Context) error {
			_, _, err := plex.SetMovieStreams(ctx, "1", AudioLangs{Default: "ja"})
			return err
		},
		"Plex stream PUT": func(ctx context.Context) error { return plex.plexSetStream(ctx, 1, "audioStreamID", 2) },
		"Plex refresh":    func(ctx context.Context) error { return plex.RefreshLibraries(ctx) },
		"plex.tv user":    func(ctx context.Context) error { _, err := plexTV.User(ctx); return err },
		"plex.tv history": func(ctx context.Context) error { return plexTV.graphQL(ctx, "Op", "query", nil, nil) },
		"classification":  func(ctx context.Context) error { _, err := newClassificationSource().fetch(ctx, srv.URL); return err },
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

// A poster the kill cuts off part-way is the kill, not a bad image, and leaves
// no temp file.
func TestDownloadPoster_KilledMidway(t *testing.T) {
	for name, sent := range map[string]string{
		"in the sniffed bytes": "\xff",
		"after them":           "\xff\xd8\xff\xe0\x00\x10JFIF\x00" + strings.Repeat("x", 4096),
	} {
		t.Run(name, func(t *testing.T) {
			setTempDir(t)
			arrived := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				_, _ = io.WriteString(w, sent)
				w.(http.Flusher).Flush()
				close(arrived)
				<-req.Context().Done()
			}))
			t.Cleanup(srv.Close)
			ctx, _, kill := newInterruptContext()
			t.Cleanup(kill)
			result := make(chan error, 1)
			go func() { _, err := downloadPoster(ctx, srv.URL); result <- err }()
			<-arrived
			time.Sleep(50 * time.Millisecond) // for the bytes to be read
			kill()
			if err := awaitErr(t, result); !killed(ctx, err) {
				t.Errorf("err = %v; want the kill", err)
			}
			wantNoTemp(t)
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
	if killed(ctx, errors.New("boom")) || killed(ctx, nil) {
		t.Error("a failure or success passed for the kill")
	}
	if !killed(ctx, fmt.Errorf("get: %w", context.Canceled)) {
		t.Error("the kill wasn't recognised")
	}
}

// An interrupted rating prompt gives no rating, though a blank answer would
// accept the default.
func TestAskRating_InterruptedIsNotTheDefault(t *testing.T) {
	var got NZRating
	out := captureStdout(t, func() {
		got = askRating(func(string) (string, error) { return "", context.Canceled }, "h", RatingM, "accept")
	})
	if got != RatingNone || out != "" {
		t.Errorf("rating = %q, output %q; want none", got, out)
	}
	captureStdout(t, func() {
		got = askRating(func(string) (string, error) { return "", io.EOF }, "h", RatingM, "accept")
	})
	if got != RatingM {
		t.Errorf("rating = %q with stdin closed; want the default", got)
	}
}
