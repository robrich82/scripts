package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// newLanguageRun is newInterruptRun with its movies in the cache, as "A", "B"
// and "C", and each language from TMDB.
func newLanguageRun(t *testing.T, at string, kills bool) *interruptRun {
	t.Helper()
	r := newInterruptRun(t, at, kills)
	r.cache = languageCache(t, map[string]string{"Alpha (2001).mkv": "A", "Beta (2001).mkv": "B", "Gamma (2001).mkv": "C"})
	return r
}

func (r *interruptRun) runLanguage(t *testing.T) {
	t.Helper()
	r.out = captureStdout(t, func() {
		r.stats = walkLanguageOnly(r.in.ctx, r.tmdb, r.plex, r.cache, nil, false)
	})
}

// The first Ctrl+C lets the movie in progress finish and starts no other; the
// kill leaves it, and its result line says so.
func TestLanguageOnly_Interrupted(t *testing.T) {
	for _, tc := range []struct {
		at    string
		kills bool
		want  Stats
	}{
		{"details", false, Stats{Skipped: 1, NotReached: 2}},
		{"details", true, Stats{NotReached: 3}},
		{"find", false, Stats{Skipped: 1, NotReached: 2}},
		{"find", true, Stats{NotReached: 3}},
		{"streams", false, Stats{Skipped: 1, NotReached: 2}},
		{"streams", true, Stats{NotReached: 3}},
		{"", false, Stats{Skipped: 3}}, // the fake never reports a change
	} {
		name := tc.at
		if tc.kills {
			name += " killed"
		}
		t.Run(name, func(t *testing.T) {
			r := newLanguageRun(t, tc.at, tc.kills)
			r.runLanguage(t)
			if r.stats != tc.want {
				t.Errorf("stats = %+v; want %+v:\n%s", r.stats, tc.want, r.out)
			}
			if got := strings.Contains(r.out, "[STOP]    Alpha (2001) (interrupted; streams not fully set)\n"); got != tc.kills {
				t.Errorf("movie reported as stopped = %v; want %v:\n%s", got, tc.kills, r.out)
			}
			if strings.Contains(r.out, "[ERR]") || strings.Contains(r.out, "[!]") {
				t.Errorf("the interrupt was reported as a failure:\n%s", r.out)
			}
			if _, ok := r.cache.GetStreamsApplied("A"); ok == tc.kills {
				t.Errorf("streams recorded = %v with killed = %v", ok, tc.kills)
			}
		})
	}
}

// With the language in manual_data.json, TMDB is asked only once the streams
// are due: a kill there stops the movie too.
func TestLanguageOnly_KilledLateDetails(t *testing.T) {
	r := newLanguageRun(t, "details", true)
	manual := map[string]MovieManualEntry{"Alpha (2001)": {Language: "ja"}}
	r.out = captureStdout(t, func() {
		r.stats = walkLanguageOnly(r.in.ctx, r.tmdb, r.plex, r.cache, manual, false)
	})
	if r.stats != (Stats{NotReached: 3}) || strings.Contains(r.out, "[ERR]") {
		t.Errorf("stats = %+v; want 3 not reached and no failure:\n%s", r.stats, r.out)
	}
}

// A real failure as the kill lands is still a failure.
func TestLanguageOnly_FailureDuringKill(t *testing.T) {
	r := newLanguageRun(t, "", false)
	r.plex = failAsKilled{r.plex, r.in}
	r.runLanguage(t)
	if r.stats != (Stats{Errors: 1, NotReached: 2}) || !strings.Contains(r.out, "[ERR]     Alpha (2001) (failed: Plex streams)") {
		t.Errorf("stats = %+v; want one error and 2 not reached:\n%s", r.stats, r.out)
	}
}

// failAsKilled is a Plex whose stream update fails by itself as the kill lands.
type failAsKilled struct {
	PlexMovieClient
	in *interrupter
}

func (f failAsKilled) SetMovieStreams(context.Context, string, AudioLangs) (bool, bool, error) {
	f.in.stop()
	f.in.kill()
	return false, false, errors.New("boom")
}

// A lost save is still reported after a Ctrl+C, so the run exits 1, not 130.
func TestLanguageOnly_InterruptedLostSave(t *testing.T) {
	setBeforeFinalSave(t, func() {})
	r := newLanguageRun(t, "streams", false)
	if err := os.Mkdir(r.cache.path, 0o755); err != nil { // a save can't replace a directory
		t.Fatal(err)
	}
	r.runLanguage(t)
	if want := (Stats{Skipped: 1, NotReached: 2, LostSave: true}); r.stats != want {
		t.Errorf("stats = %+v; want %+v:\n%s", r.stats, want, r.out)
	}
}

// A kill during an alt account's push keeps and saves the primary's record.
func TestLanguageOnly_KilledAlt(t *testing.T) {
	r := newLanguageRun(t, "alt streams", true)
	r.plex = newMultiPlexMovieClient(r.plex,
		namedPlexMovieClient{name: altAccount, client: intPlex{&fakePlexMovieClient{tmdbRatingKey: "10"}, r.in, "alt "}})
	r.runLanguage(t)
	if r.stats != (Stats{NotReached: 3}) {
		t.Errorf("stats = %+v; want 3 not reached:\n%s", r.stats, r.out)
	}
	if got, _ := reloaded(t, r.cache).GetStreamsApplied("A"); got != "ja" {
		t.Errorf("saved record = %q; want the primary's, ja", got)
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
			if err := r.run(t, "", "Heat (1995)"); !errors.Is(err, errInterrupted) {
				t.Errorf("err = %v; want errInterrupted", err)
			}
			r.assertUntouched(t)
			if name != "prompt" && strings.Contains(r.out.String(), "Heat") {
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
		err := clearHistory(in.ctx, []string{"Heat"}, "", clearHistoryDeps{server: planHistoryClient{in: in, failure: down}, out: &out})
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
		writeJSON(w, map[string]any{"MediaContainer": map[string]any{"totalSize": 9, "Metadata": heatPlays(2)}})
	}))
	defer srv.Close()
	if _, err := newHTTPPlexMovieClient(srv.URL, secretToken).WatchHistory(ctx, 1); !errors.Is(err, errInterrupted) || pages != 1 {
		t.Errorf("server: err = %v after %d pages; want errInterrupted after 1", err, pages)
	}

	ctx, cancel = context.WithCancel(t.Context())
	f := newFakePlexTV(t)
	f.pageSize = 1
	f.history = []cloudEntry{cloudPlay("a", "A", 0, ""), cloudPlay("b", "B", 0, "")}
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
	err := r.run(t, "", "Heat (1995)")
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
	err := r.run(t, "", "Heat (1995)")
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
	_ = r.run(t, "", "Heat (1995)")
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
	_ = r.run(t, "", "Heat (1995)")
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
	_ = r.run(t, "", "Heat (1995)")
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
		_ = r.run(t, "", "Heat (1995)")
		assertContains(t, r.out.String(), "  interrupted: Heat (1995), last watched ", ": it may still have been deleted: ", "INTERRUPTED. Deleted 0 of 2 history entries.")
		if recs := r.records(t); len(recs) != 1 || len(recs[0].Failed) != 2 || !recs[0].Complete {
			t.Errorf("records %+v; want both entries left", recs)
		}
	})
	t.Run("plex.tv", func(t *testing.T) {
		r := newCloudRun(t, "y")
		r.in = newInterrupter(t, "", false)
		r.tv.onRemove, r.tv.holdRemove = func() { r.in.stop(); r.in.kill() }, true
		_ = r.run(t, "", "Heat (1995)")
		assertContains(t, r.out.String(), "it may still have been deleted: ", "Interrupted; 3 entries on plex.tv weren't tried.")
		if recs := r.records(t); len(recs) != 1 || len(recs[0].FailedPlexTV) != 4 || recs[0].PlexTVUnchecked != "interrupted" {
			t.Errorf("records %+v; want 4 plays left and plex.tv unchecked", recs)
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
	err := r.run(t, "", "Heat (1995)")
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

// A Ctrl+C during the scan or at the prompt sets nothing, whatever was typed,
// and one during the scan doesn't list a partial plan.
func TestRunSetRating_Interrupted(t *testing.T) {
	base := t.TempDir()
	t.Setenv("APPDATA", base)
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("HOME", base) // os.UserConfigDir on macOS
	cfgDir, err := configDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(cfgDir, "movie_rating_cache.json")
	cache, err := LoadMovieRatingCache(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	cache.SetTMDBID("Coco:2017", "354912")
	cache.Set("354912", RatingPG)
	if err := cache.Save(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeMovieFile(t, dir, "Coco (2017).mkv")

	for _, at := range []string{"ask", "scan"} {
		in := newInterrupter(t, at, false)
		if at == "scan" {
			in.stop()
		}
		out := captureStdout(t, func() {
			runSetRating(in.ctx, "R16", dir, func(string) (string, error) { _ = in.step("ask"); return "y", nil })
		})
		if !strings.Contains(out, "INTERRUPTED. No rating was set.") {
			t.Errorf("%s: output doesn't say nothing was set:\n%s", at, out)
		}
		saved, err := LoadMovieRatingCache(cachePath)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := saved.Get("354912"); got != RatingPG {
			t.Errorf("%s: rating = %q; want PG kept", at, got)
		}
		if asked := len(in.steps) > 0; asked != (at == "ask") || strings.Contains(out, "Setting NZ rating") != asked {
			t.Errorf("%s: plan listed or asked about after the Ctrl+C:\n%s", at, out)
		}
	}

	stopped := newInterrupter(t, "", false)
	stopped.stop()
	if plans, unknown := planSetRating(stopped.ctx, dir, cache); len(plans)+len(unknown) != 0 {
		t.Errorf("the scan went on to %v and %q after the Ctrl+C", plans, unknown)
	}
}
