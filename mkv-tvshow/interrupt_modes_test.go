package main

import (
	"bufio"
	"context"
	"errors"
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

// intTitleCheck runs --title-check over shows "A" (two episodes) and "B" (one,
// and files Run doesn't check), whose titles all differ from TMDB's.
func intTitleCheck(t *testing.T, in *interrupter, prompt Prompter, manual map[string]ManualEntry) (tc *TitleChecker, mkv *fakeMKVRunner, dir, out string) {
	t.Helper()
	dir = showLibrary(t, "A", "A - S01E01 - Old.mkv", "A - S01E02 - Old.mkv")
	if err := os.Mkdir(filepath.Join(dir, "B"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"B - S01E01 - Old.mkv", "B - S01E02.mkv", "B - Trailer.mkv", "B - S00E01 - Extra.mkv"} {
		if err := os.WriteFile(filepath.Join(dir, "B", f), []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if manual == nil {
		manual = map[string]ManualEntry{}
	}
	manual["B"] = ManualEntry{Extras: map[string]ExtraEntry{"B - S00E01 - Extra": {}}}
	tmdb := &fakeTMDB{seasonResult: SeasonResult{Episodes: []Episode{{EpisodeNumber: 1, Name: "New One"}, {EpisodeNumber: 2, Name: "New Two"}}}}
	mkv = &fakeMKVRunner{avail: true, titles: map[string]string{}}
	tc = NewTitleChecker(Config{MediaDir: dir}, cacheWith(t, map[string]string{"A": "1", "B": "2"}), manual,
		intTMDB{tmdb, in}, prompt, intMKV{mkv, in}, newNullTitleCache(t), noopTimer{}, emptyRetryList(t))
	tc.retryList.Add(filepath.Join(dir, "A", "A - S01E01 - Old.mkv"))
	return tc, mkv, dir, captureOutput(t, func() { tc.Run(in.ctx) })
}

func TestTitleCheck_Interrupt(t *testing.T) {
	override := map[string]ManualEntry{"A": {TitleOverrides: map[string]string{"S01E01": "New One", "S01E02": "New Two"}}}
	for _, tc := range []struct {
		name, at        string
		kills           bool
		manual          map[string]ManualEntry
		renamed, titled int
		notReached      int
	}{
		{name: "lookup", at: "season", notReached: 3},
		{name: "lookup killed", at: "season", kills: true, notReached: 3},
		{name: "prompt", at: "ask", notReached: 3},
		{name: "override prompt", at: "ask", manual: override, notReached: 3},
		{name: "after the rename", at: "read title", renamed: 1, titled: 1, notReached: 2},
		{name: "title read killed", at: "read title", kills: true, renamed: 1, notReached: 3},
		{name: "override title read killed", at: "read title", kills: true, manual: override, renamed: 1, notReached: 3},
		{name: "after the override's rename", at: "read title", manual: override, renamed: 1, titled: 1, notReached: 2},
		{name: "title write", at: "apply", kills: true, renamed: 1, titled: 1, notReached: 2},
		{name: "never", renamed: 3, titled: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInterrupter(t, tc.at, tc.kills)
			checker, mkv, dir, out := intTitleCheck(t, in, intPrompter{in, "y"}, tc.manual)
			renamed, _ := filepath.Glob(filepath.Join(dir, "*", "* - New *.mkv"))
			if len(renamed) != tc.renamed || len(mkv.calls) != tc.titled || checker.NotReached != tc.notReached {
				t.Errorf("%d renamed, %d titled, %d not reached; want %d, %d and %d:\n%s",
					len(renamed), len(mkv.calls), checker.NotReached, tc.renamed, tc.titled, tc.notReached, out)
			}
			if tc.at != "" && (strings.Contains(out, "A - S01E02") || strings.Contains(out, "Checking: B")) {
				t.Errorf("another file or show was started after the Ctrl+C:\n%s", out)
			}
			if strings.Contains(out, "lookup failed") || strings.Contains(out, "Can't read") {
				t.Errorf("the interrupt is reported as a failure:\n%s", out)
			}
			oldPath, newPath := filepath.Join(dir, "A", "A - S01E01 - Old.mkv"), filepath.Join(dir, "A", "A - S01E01 - New One.mkv")
			if retry := onDiskRetry(t, checker.retryList); tc.renamed > 0 && (retry.Has(oldPath) || !retry.Has(newPath)) {
				t.Error("the saved retry list doesn't follow the rename")
			}
			titles, err := LoadTitleCache(checker.titleCache.path)
			if err != nil {
				t.Fatal(err)
			}
			if _, saved := titles.Get(newPath); saved != (tc.titled > 0) {
				t.Errorf("full title saved = %v with %d titled", saved, tc.titled)
			}
			if got, want := strings.Contains(out, "[STOP] A - S01E01 - New One.mkv: interrupted; MKV title not set"), tc.at == "read title" && tc.kills; got != want {
				t.Errorf("output says the title wasn't set = %v; want %v:\n%s", got, want, out)
			}
		})
	}
}

// A lookup that fails by itself as the Ctrl+C lands is reported, and its file
// isn't also counted as not reached.
func TestTitleCheck_FailureDuringInterrupt(t *testing.T) {
	in := newInterrupter(t, "season", false)
	dir := showLibrary(t, "A", "A - S01E01 - Old.mkv", "A - S01E02 - Old.mkv")
	checker := NewTitleChecker(Config{MediaDir: dir}, cacheWith(t, map[string]string{"A": "1"}), nil,
		intTMDB{&fakeTMDB{seasonErr: errors.New("HTTP 500")}, in}, intPrompter{in, "y"}, nil, newNullTitleCache(t), noopTimer{}, nil)
	out := captureOutput(t, func() { checker.Run(in.ctx) })
	if checker.NotReached != 1 || strings.Count(out, "lookup failed, not checking A - S01E01") != 1 {
		t.Errorf("%d not reached; want 1, and the failure reported:\n%s", checker.NotReached, out)
	}
}

// With only placeholder titles on TMDB, the file's own title is set without a
// prompt; a kill during that file's read leaves it too.
func TestTitleCheck_KillDuringPlaceholderTitle(t *testing.T) {
	in := newInterrupter(t, "read title", true)
	dir := showLibrary(t, "A", "A - S01E01 - Real.mkv")
	mkv := &fakeMKVRunner{avail: true, titles: map[string]string{}}
	tmdb := &fakeTMDB{seasonResult: SeasonResult{Episodes: []Episode{{EpisodeNumber: 1, Name: "Episode 1"}}}}
	checker := NewTitleChecker(Config{MediaDir: dir}, cacheWith(t, map[string]string{"A": "1"}), nil,
		intTMDB{tmdb, in}, intPrompter{in, "y"}, intMKV{mkv, in}, newNullTitleCache(t), noopTimer{}, nil)
	captureOutput(t, func() { checker.Run(in.ctx) })
	if len(mkv.calls) != 0 || checker.NotReached != 1 {
		t.Errorf("%d titled, %d not reached; want 0 and 1", len(mkv.calls), checker.NotReached)
	}
}

// A Ctrl+C before the scan lists nothing, and the output says the scan was cut.
func TestTitleCheck_InterruptedBeforeScan(t *testing.T) {
	in := newInterrupter(t, "", false)
	in.stop()
	checker, _, _, out := intTitleCheck(t, in, intPrompter{in, "y"}, nil)
	if checker.NotReached != 0 || len(in.steps) != 0 || !strings.Contains(out, "[STOP] Scan interrupted") {
		t.Errorf("%d not reached, steps %q; want none:\n%s", checker.NotReached, in.steps, out)
	}
}

// intMissing runs --missing over shows "A" and "B", each lacking an episode of
// season 1 and all of season 2, "Ignored", and "Untracked".
func intMissing(t *testing.T, in *interrupter, prompt Prompter) (*MissingChecker, *MissingIgnoreList, string) {
	t.Helper()
	dir := showLibrary(t, "A", "A - S01E01.mkv")
	for _, show := range []string{"B", "Ignored", "Untracked"} {
		if err := os.Mkdir(filepath.Join(dir, show), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, show, show+" - S01E01.mkv"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ignores, err := LoadMissingIgnoreList(filepath.Join(t.TempDir(), "missing_ignore.json"))
	if err != nil {
		t.Fatal(err)
	}
	ignores.AddShow("3")
	tmdb := &fakeTMDB{
		showDetails: ShowDetails{Name: "Show", Seasons: []ShowSeason{{SeasonNumber: 1}, {SeasonNumber: 2}}},
		seasonResult: SeasonResult{Episodes: []Episode{
			{EpisodeNumber: 1, AirDate: "2020-01-01"}, {EpisodeNumber: 2, AirDate: "2020-01-08"},
		}},
	}
	mc := NewMissingChecker(Config{MediaDir: dir}, cacheWith(t, map[string]string{"A": "1", "B": "2", "Ignored": "3"}), nil,
		intTMDB{tmdb, in}, prompt, ignores)
	out := captureOutput(t, func() {
		if err := mc.Run(in.ctx); err != nil {
			t.Error(err)
		}
	})
	return mc, ignores, out
}

func TestMissing_Interrupt(t *testing.T) {
	for _, tc := range []struct {
		at         string
		kills      bool
		seasons    int // season lookups started
		notReached int
	}{
		{"show", false, 0, 2},
		{"show", true, 0, 2},
		{"season", false, 1, 2},
		{"season", true, 1, 2},
		{"ask", false, 2, 2},
		{"", false, 4, 0},
	} {
		name := tc.at
		if tc.kills {
			name += " killed"
		}
		t.Run(name, func(t *testing.T) {
			in := newInterrupter(t, tc.at, tc.kills)
			mc, ignores, out := intMissing(t, in, intPrompter{in, "show"})
			if mc.NotReached != tc.notReached || in.count("season") != tc.seasons {
				t.Errorf("%d not reached, %d season lookups; want %d and %d:\n%s", mc.NotReached, in.count("season"), tc.notReached, tc.seasons, out)
			}
			if want := 2 - min(tc.notReached, 1); in.count("show") != want {
				t.Errorf("%d shows looked up; want %d", in.count("show"), want)
			}
			if got, want := ignores.IsShowIgnored("1"), tc.at == ""; got != want {
				t.Errorf("the answer was acted on = %v; want %v", got, want)
			}
			if strings.Contains(out, "Warning") {
				t.Errorf("the interrupt is reported as a failure:\n%s", out)
			}
			if got, want := strings.Contains(out, "check complete"), tc.at == ""; got != want || strings.Contains(out, "No missing episodes") {
				t.Errorf("output says the check is complete = %v; want %v:\n%s", got, want, out)
			}
		})
	}
}

// What was ignored before the Ctrl+C is kept, and only the shows after it count
// as not reached.
func TestMissing_InterruptKeepsEarlierAnswers(t *testing.T) {
	in := newInterrupter(t, "", false)
	mc, ignores, _ := intMissing(t, in, &stopAfterPrompter{in: in, answers: []string{"show"}})
	saved, err := LoadMissingIgnoreList(ignores.path)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.IsShowIgnored("1") || saved.IsShowIgnored("2") || mc.NotReached != 1 {
		t.Errorf("A ignored = %v, B ignored = %v, %d not reached; want true, false and 1", saved.IsShowIgnored("1"), saved.IsShowIgnored("2"), mc.NotReached)
	}
}

// stopAfterPrompter gives its answers, then stops the run at the next prompt.
type stopAfterPrompter struct {
	in      *interrupter
	answers []string
}

func (p *stopAfterPrompter) Ask(string) (string, error) {
	if len(p.answers) == 0 {
		p.in.stop()
		return "show", nil
	}
	ans := p.answers[0]
	p.answers = p.answers[1:]
	return ans, nil
}

func TestRunLanguageOnly_Interrupt(t *testing.T) {
	for _, tc := range []struct {
		at    string
		kills bool
		want  LanguageOnlyStats
	}{
		{"show", false, LanguageOnlyStats{Updated: 1, NotReached: 1}},
		{"show", true, LanguageOnlyStats{NotReached: 2}},
		{"find", false, LanguageOnlyStats{Updated: 1, NotReached: 1}},
		{"find", true, LanguageOnlyStats{NotReached: 2}},
		{"language", false, LanguageOnlyStats{Updated: 1, NotReached: 1}},
		{"language", true, LanguageOnlyStats{NotReached: 2}},
		{"", false, LanguageOnlyStats{Updated: 2}},
	} {
		name := tc.at
		if tc.kills {
			name += " killed"
		}
		t.Run(name, func(t *testing.T) {
			r := newInterruptRun(t, tc.at, tc.kills)
			r.tmdb.showDetails = ShowDetails{OriginalLanguage: "ja"}
			var stats LanguageOnlyStats
			out := captureOutput(t, func() { stats = r.processor().RunLanguageOnly(r.in.ctx) })
			if stats != tc.want {
				t.Errorf("stats = %+v; want %+v:\n%s", stats, tc.want, out)
			}
			if got := strings.Count(out, "[STOP]    A (interrupted; language not fully set)"); got != 0 != tc.kills || strings.Contains(out, "[ERR]") {
				t.Errorf("%d stop lines, killed = %v:\n%s", got, tc.kills, out)
			}
			if _, ok := r.rating.GetLanguageApplied("1"); ok != (stats.Updated > 0) {
				t.Errorf("A's language recorded = %v with %d updated", ok, stats.Updated)
			}
		})
	}
}

// A lost save is still counted after a Ctrl+C, so the run exits 1, not 130.
func TestRunLanguageOnly_InterruptLostSave(t *testing.T) {
	setBeforeFinalSave(t, func() {})
	r := newInterruptRun(t, "language", false)
	r.tmdb.showDetails = ShowDetails{OriginalLanguage: "ja"}
	if err := os.Mkdir(r.rating.path, 0o755); err != nil {
		t.Fatal(err)
	}
	var stats LanguageOnlyStats
	captureOutput(t, func() { stats = r.processor().RunLanguageOnly(r.in.ctx) })
	if want := (LanguageOnlyStats{Updated: 1, NotReached: 1, LostSaves: 1}); stats != want {
		t.Errorf("stats = %+v; want %+v", stats, want)
	}
}

// A kill during an alt account's push keeps the primary's record, saves it, and
// names the alt that failed before the kill.
func TestRunLanguageOnly_KillDuringAlt(t *testing.T) {
	r := newInterruptRun(t, "language", true)
	r.manual["A"] = ManualEntry{Language: "ja"}
	p := r.processor()
	p.plex = newMultiPlexClient(r.plex,
		namedPlexClient{name: altAccount, client: &fakePlexClient{setLangErr: errors.New("alt is down")}},
		namedPlexClient{name: alt2Account, client: intPlex{&fakePlexClient{}, r.in}})
	var stats LanguageOnlyStats
	out := captureOutput(t, func() { stats = p.RunLanguageOnly(r.in.ctx) })
	if stats != (LanguageOnlyStats{NotReached: 2}) || !strings.Contains(out, "[STOP]    A (interrupted; language not fully set; alt: ") {
		t.Errorf("stats = %+v; want 2 not reached and the alt's failure:\n%s", stats, out)
	}
	saved, err := LoadRatingCache(r.rating.path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := saved.GetLanguageApplied("1"); got != "ja-JP" {
		t.Errorf("saved language = %q; want the primary's, ja-JP", got)
	}
}

// A Ctrl+C before the deletes, at whichever step, leaves everything alone and
// writes no record.
func TestClearHistory_InterruptBeforeDeletes(t *testing.T) {
	for name, setup := range map[string]func(*clearHistoryRun){
		"start":      func(r *clearHistoryRun) { r.in.stop() },
		"prompt":     func(r *clearHistoryRun) { r.in.at = "ask" },
		"rate limit": func(r *clearHistoryRun) { r.tv.historyRateLimits = 1; r.onSleep = r.in.stop },
		"last read":  func(r *clearHistoryRun) { r.tv.onPage = r.in.stop },
	} {
		t.Run(name, func(t *testing.T) {
			r := newCloudRun(t, "y")
			r.in = newInterrupter(t, "", false)
			setup(r)
			if err := r.run(t, "", "Bluey (2018)"); !errors.Is(err, errInterrupted) {
				t.Errorf("err = %v; want errInterrupted", err)
			}
			r.assertUntouched(t)
			if name != "prompt" && strings.Contains(r.out.String(), "Bluey") {
				t.Errorf("listed the matches after the Ctrl+C:\n%s", r.out.String())
			}
			if name == "start" && len(r.pms.pageStarts)+r.tv.userHits+r.tv.graphHits != 0 {
				t.Errorf("read %d history pages, %d owners and %d plex.tv pages after the Ctrl+C; want none", len(r.pms.pageStarts), r.tv.userHits, r.tv.graphHits)
			}
		})
	}
}

// planHistoryClient is a HistoryClient whose account list fails as the Ctrl+C
// lands: with the kill's error if in kills, else with failure.
type planHistoryClient struct {
	HistoryClient
	in      *interrupter
	failure error
}

func (c planHistoryClient) Accounts(context.Context) ([]plexAccount, error) {
	if err := c.in.step("accounts"); err != nil {
		return nil, err
	}
	return []plexAccount{{ID: 1, Name: "QuienNZ"}}, c.failure
}

// A real failure while planning is still reported when a Ctrl+C lands with it,
// but the kill's own error isn't.
func TestClearHistory_FailureDuringPlanInterrupt(t *testing.T) {
	down := errors.New("Plex is down")
	for _, kills := range []bool{false, true} {
		in := newInterrupter(t, "accounts", kills)
		var out strings.Builder
		err := clearHistory(in.ctx, []string{"Bluey"}, "", clearHistoryDeps{server: planHistoryClient{in: in, failure: down}, out: &out})
		if errors.Is(err, errInterrupted) != kills || errors.Is(err, down) == kills {
			t.Errorf("kills = %v: err = %v; want the failure unless killed", kills, err)
		}
	}
}

// Once ctx is cancelled the plan asks the server for nothing, not even its
// accounts.
func TestPlanClear_AlreadyInterrupted(t *testing.T) {
	in := newInterrupter(t, "", false)
	in.stop()
	if _, err := planClear(in.ctx, nil, "", clearHistoryDeps{server: planHistoryClient{in: in}}, nil); !errors.Is(err, errInterrupted) || len(in.steps) != 0 {
		t.Errorf("err = %v after steps %v; want errInterrupted after none", err, in.steps)
	}
}

// After a Ctrl+C during the account list, plex.tv isn't asked who the owner is.
func TestPlanClear_InterruptBeforeOwner(t *testing.T) {
	in := newInterrupter(t, "accounts", false)
	asked := false
	owner := ownerFunc(func() (plexTVUser, error) { asked = true; return plexTVUser{}, nil })
	if _, err := planClear(in.ctx, nil, "", clearHistoryDeps{server: planHistoryClient{in: in}, owner: owner}, nil); !errors.Is(err, errInterrupted) || asked {
		t.Errorf("err = %v, owner asked = %v; want errInterrupted and no lookup", err, asked)
	}
}

// A page the kill cut reads as interrupted, whatever its error says.
func TestReadCloudHistory_Kill(t *testing.T) {
	in := newInterrupter(t, "page", true)
	retry := func(func() error) error { _ = in.step("page"); return &unconfirmedError{msg: "cut off", cut: true} }
	if _, err := readCloudHistory(in.ctx, nil, "u-1", retry); !errors.Is(err, errInterrupted) {
		t.Errorf("err = %v; want errInterrupted", err)
	}
}

// Once ctx is cancelled no further page of either history is asked for.
func TestHistoryReads_StopBetweenPages(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pages++
		cancel()
		writeJSON(w, map[string]any{"MediaContainer": map[string]any{"totalSize": 9, "Metadata": blueyEpisodes(2)}})
	}))
	defer srv.Close()
	if _, err := newHTTPPlexClient(srv.URL, secretToken).WatchHistory(ctx, 1); !errors.Is(err, errInterrupted) || pages != 1 {
		t.Errorf("server: err = %v after %d pages; want errInterrupted after 1", err, pages)
	}

	ctx, cancel = context.WithCancel(t.Context())
	f := newFakePlexTV(t)
	f.pageSize = 1
	f.history = []cloudEntry{cloudShowItem("a", "A", 0, ""), cloudShowItem("b", "B", 0, "")}
	retry := func(fn func() error) error { defer cancel(); return fn() }
	if _, err := readCloudHistory(ctx, f.client(), "u-1", retry); !errors.Is(err, errInterrupted) || len(f.pagesRead) != 1 {
		t.Errorf("plex.tv: err = %v after %d pages; want errInterrupted after 1", err, len(f.pagesRead))
	}
}

// A Ctrl+C between the deletes finishes the one in progress, tries no more, and
// the record lists the rest as not deleted.
func TestClearHistory_InterruptDuringServerDeletes(t *testing.T) {
	r := newCloudRun(t, "y")
	r.in = newInterrupter(t, "", false)
	r.pms.onDelete = r.in.stop
	err := r.run(t, "", "Bluey (2018)")
	if err == nil || errors.Is(err, errInterrupted) || !strings.Contains(err.Error(), "5 history entries were not deleted") {
		t.Errorf("err = %v; want the 5 left entries reported", err)
	}
	if len(r.pms.deleted) != 1 || len(r.tv.removed) != 0 {
		t.Errorf("server deleted %v, plex.tv removed %v; want one and none", r.pms.deleted, r.tv.removed)
	}
	assertContains(t, r.out.String(), "Interrupted; 1 entries on the server weren't tried.", "Interrupted; 4 entries on plex.tv weren't tried.",
		"INTERRUPTED. Deleted 1 of 2 server and 0 of 4 plex.tv history entries.")
	recs := r.records(t)
	if len(recs) != 1 {
		t.Fatalf("%d records; want 1", len(recs))
	}
	rec := recs[0]
	if !rec.Complete || len(rec.Failed) != 1 || slices.Contains(rec.Failed, r.pms.deleted[0]) ||
		!slices.Equal(rec.FailedPlexTV, []string{"c1", "c2", "c3", "c4"}) || rec.PlexTVUnchecked != "" {
		t.Errorf("record %+v; want it complete, with the entries left and nothing to check on plex.tv", rec)
	}
}

// A Ctrl+C during plex.tv's removals skips the re-read, so the ones it did
// count by plex.tv's replies.
func TestClearHistory_InterruptDuringCloudRemovals(t *testing.T) {
	r := newCloudRun(t, "y")
	r.in = newInterrupter(t, "", false)
	r.tv.onRemove = func() {
		if len(r.tv.removed) == 1 {
			r.in.stop()
		}
	}
	err := r.run(t, "", "Bluey (2018)")
	if err == nil || !strings.Contains(err.Error(), "couldn't be checked") {
		t.Errorf("err = %v; want the unchecked deletes reported", err)
	}
	assertContains(t, r.out.String(), "INTERRUPTED. Deleted 2 of 2 server and 2 of 4 plex.tv history entries (plex.tv's by its replies, not checked).")
	if recs := r.records(t); len(recs) != 1 || !slices.Equal(recs[0].FailedPlexTV, []string{"c3", "c4"}) || recs[0].PlexTVUnchecked != "interrupted" {
		t.Errorf("records %+v; want c3 and c4 left, and plex.tv unchecked", recs)
	}
}

// A Ctrl+C while a removal waits out a rate limit ends the wait: plex.tv
// refused that removal, so it counts as not tried.
func TestClearHistory_InterruptDuringRemovalRateLimit(t *testing.T) {
	r := newCloudRun(t, "y")
	r.in = newInterrupter(t, "", false)
	r.tv.rateLimits = 1
	r.onSleep = r.in.stop
	_ = r.run(t, "", "Bluey (2018)")
	assertContains(t, r.out.String(), "Interrupted; 4 entries on plex.tv weren't tried.")
	if recs := r.records(t); len(r.tv.removed) != 0 || len(recs) != 1 || len(recs[0].FailedPlexTV) != 4 || recs[0].PlexTVUnchecked != "" {
		t.Errorf("removed %v, records %+v; want nothing removed and 4 left", r.tv.removed, recs)
	}
}

// A Ctrl+C while plex.tv's history settles skips the second read. The first
// came too soon to overrule plex.tv's replies, so the removals are unchecked.
func TestClearHistory_InterruptDuringSettle(t *testing.T) {
	r := newCloudRun(t, "y")
	r.in = newInterrupter(t, "", false)
	r.tv.ignoreRemove = true
	r.tv.failRemove = map[string]bool{"c2": true}
	r.onSleep = r.in.stop
	_ = r.run(t, "", "Bluey (2018)")
	assertContains(t, r.out.String(), "Couldn't check the plex.tv deletes: interrupted",
		"INTERRUPTED. Deleted 2 of 2 server and 3 of 4 plex.tv history entries (plex.tv's by its replies, not checked).")
	if recs := r.records(t); len(recs) != 1 || !slices.Equal(recs[0].FailedPlexTV, []string{"c2"}) || recs[0].PlexTVUnchecked != "interrupted" {
		t.Errorf("records %+v; want c2 left and the rest unchecked", recs)
	}
}

// A removal refused by a rate limit after the Ctrl+C isn't waited out.
func TestClearHistory_RateLimitAfterInterrupt(t *testing.T) {
	r := newCloudRun(t, "y")
	r.in = newInterrupter(t, "", false)
	r.tv.rateLimits = 1
	r.tv.onRemove = r.in.stop
	_ = r.run(t, "", "Bluey (2018)")
	assertContains(t, r.out.String(), "Interrupted; 4 entries on plex.tv weren't tried.")
	if len(r.slept) != 0 || strings.Contains(r.out.String(), "waiting") {
		t.Errorf("waited %v out after the Ctrl+C:\n%s", r.slept, r.out.String())
	}
}

// As the kill lands, a refused delete is a plain failure, but one whose reply
// was cut off may have gone through.
func TestDeleteEach_FailureDuringKill(t *testing.T) {
	cut := &unconfirmedError{msg: "reply cut off", cut: true}
	for _, tc := range []struct {
		err  error
		kill bool
		want string
	}{
		{errors.New("unexpected status 500"), true, "  failed: a: unexpected status 500\n"},
		{cut, true, "  interrupted: a: it may still have been deleted: reply cut off\n"},
		{cut, false, "  failed: a: reply cut off\n"}, // not by a kill
		{&unconfirmedError{msg: "not true"}, true, "  unconfirmed: a: not true\n"},
	} {
		in := newInterrupter(t, "", false)
		var out strings.Builder
		res := deleteEach(in.ctx, &out, "plex.tv", []string{"a", "b"}, strings.Clone, strings.Clone, func(string) error {
			in.stop()
			if tc.kill {
				in.kill()
			}
			return tc.err
		})
		if want := tc.want + "Interrupted; 1 entries on plex.tv weren't tried.\n"; out.String() != want {
			t.Errorf("output %q; want %q", out.String(), want)
		}
		if !slices.Equal(res.failed, []string{"a", "b"}) || res.untried["a"] || !res.untried["b"] {
			t.Errorf("result %+v; want a failed and b untried", res)
		}
	}
}

// A delete the kill ended may have gone through: the output says so, and the
// record counts it as not deleted.
func TestClearHistory_KillDuringDelete(t *testing.T) {
	t.Run("server", func(t *testing.T) {
		r := newClearHistoryRun(t, "y")
		r.in = newInterrupter(t, "", false)
		r.pms.onDelete, r.pms.hold = func() { r.in.stop(); r.in.kill() }, true
		_ = r.run(t, "", "Bluey (2018)")
		assertContains(t, r.out.String(), `  interrupted: Bluey (2018) S01E01 "Magic Xylophone": it may still have been deleted: `, "INTERRUPTED. Deleted 0 of 2 history entries.")
		if recs := r.records(t); len(recs) != 1 || len(recs[0].Failed) != 2 || !recs[0].Complete {
			t.Errorf("records %+v; want both entries left", recs)
		}
	})
	t.Run("plex.tv", func(t *testing.T) {
		r := newCloudRun(t, "y")
		r.in = newInterrupter(t, "", false)
		r.tv.onRemove, r.tv.holdRemove = func() { r.in.stop(); r.in.kill() }, true
		_ = r.run(t, "", "Bluey (2018)")
		assertContains(t, r.out.String(), "it may still have been deleted: ", "Interrupted; 3 entries on plex.tv weren't tried.")
		if recs := r.records(t); len(recs) != 1 || len(recs[0].FailedPlexTV) != 4 || recs[0].PlexTVUnchecked != "interrupted" {
			t.Errorf("records %+v; want 4 items left and plex.tv unchecked", recs)
		}
	})
}

// A record that couldn't be updated is told apart, since it exits 1 even after
// a Ctrl+C.
func TestClearHistory_InterruptStaleRecord(t *testing.T) {
	setBeforeFinalSave(t, func() {})
	r := newCloudRun(t, "y")
	r.in = newInterrupter(t, "", false)
	r.pms.onDelete = func() {
		r.in.stop()
		path := historyRecordPath(r.recordDir, recordTime)
		if err := errors.Join(os.Remove(path), os.Mkdir(path, 0o755)); err != nil {
			t.Error(err)
		}
	}
	err := r.run(t, "", "Bluey (2018)")
	if _, ok := errors.AsType[staleRecordError](err); !ok {
		t.Errorf("err = %v; want a staleRecordError", err)
	}
}

func TestClearHistoryExitCode(t *testing.T) {
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	left := errors.New("5 history entries were not deleted")
	stale := errors.Join(left, staleRecordError{errors.New("record not updated")})
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want int
	}{
		{"done", t.Context(), nil, 0},
		{"entries left", t.Context(), left, 1},
		{"stale record", t.Context(), stale, 1},
		{"interrupted", stopped, errInterrupted, 130},
		{"interrupted, entries left", stopped, left, 130},
		{"interrupted, all done", stopped, nil, 130},
		{"interrupted, stale record", stopped, stale, 1},
	} {
		if got := clearHistoryExitCode(tc.ctx, tc.err); got != tc.want {
			t.Errorf("%s: exit code %d; want %d", tc.name, got, tc.want)
		}
	}
}

func TestSleepContext(t *testing.T) {
	if err := sleepContext(t.Context(), time.Millisecond); err != nil {
		t.Errorf("err = %v; want nil once the wait is over", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(10*time.Millisecond, cancel)
	if err := sleepContext(ctx, time.Hour); !errors.Is(err, errInterrupted) {
		t.Errorf("err = %v; want errInterrupted", err)
	}
	for range 1000 { // the wait is over too: select picks either
		if err := sleepContext(ctx, 0); !errors.Is(err, errInterrupted) {
			t.Fatalf("err = %v from a wait that was over at once; want errInterrupted", err)
		}
	}
}

// A kill between a TMDB reply's headers and its first bytes still reads as the
// kill, and a one-byte or empty body is left to the decoder.
func TestTMDB_KillBeforeBody(t *testing.T) {
	ctx, stop, kill := newInterruptContext()
	defer kill()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.AfterFunc(20*time.Millisecond, func() { stop(); kill() })
		<-r.Context().Done()
	}))
	defer srv.Close()
	if _, err := newHTTPTMDBClient("k", srv.URL).GetSeason(ctx, "1", 1); !killed(ctx, err) {
		t.Errorf("err = %v; want the kill's", err)
	}
	for _, body := range []string{"", "x"} {
		r, err := bodyReader(&http.Response{Body: http.NoBody, Header: http.Header{}})
		if body != "" {
			r, err = bodyReader(&http.Response{Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}})
		}
		if err != nil {
			t.Fatalf("body %q: %v", body, err)
		}
		if got, _ := bufio.NewReader(r).ReadString(0); got != body {
			t.Errorf("body %q read as %q", body, got)
		}
	}
}

func TestRunSetRating_Interrupt(t *testing.T) {
	base := t.TempDir()
	t.Setenv("APPDATA", base)
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("HOME", base)
	cfgDir, err := configDir()
	if err != nil {
		t.Fatal(err)
	}
	mediaDir := t.TempDir()
	makeShowDir(t, mediaDir, "Show A", "Show A - S01E01.mkv")
	ratingPath := filepath.Join(cfgDir, "rating_cache.json")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "show_cache.json"), []byte(`{"Show A": "111"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, at := range []string{"ask", "scan"} {
		in := newInterrupter(t, at, false)
		if at == "scan" {
			in.stop()
		}
		out := captureOutput(t, func() { runSetRating(in.ctx, "R16", mediaDir, intPrompter{in, "y"}) })
		if _, err := os.Stat(ratingPath); !os.IsNotExist(err) || !strings.Contains(out, "INTERRUPTED. No rating was set.") {
			t.Errorf("%s: rating cache stat = %v; want none written:\n%s", at, err, out)
		}
		if asked := len(in.steps) > 0; asked != (at == "ask") || strings.Contains(out, "Setting NZ rating") != asked {
			t.Errorf("%s: plan listed or asked about after the Ctrl+C:\n%s", at, out)
		}
	}
	stopped := newInterrupter(t, "", false)
	stopped.stop()
	if got := showFoldersWithMKV(stopped.ctx, mediaDir); len(got) != 0 {
		t.Errorf("the scan went on to %q after the Ctrl+C", got)
	}
}
