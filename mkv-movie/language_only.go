package main

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// walkLanguageOnly sets the Plex audio and subtitle streams of every movie the
// cache maps a file to, without reading the files, so an offline drive doesn't
// matter. Movies go in case-insensitive order of their first file name, and
// the cache is saved after each one. Once ctx is cancelled no further movie is
// started. plex must not be nil.
func walkLanguageOnly(ctx context.Context, tmdb TMDBMovieClient, plex PlexMovieClient, cache *MovieRatingCache, manualData map[string]MovieManualEntry, overwrite bool) Stats {
	byName := func(a, b string) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a), strings.ToLower(b)), cmp.Compare(a, b))
	}
	movies := make(map[string][]string) // TMDB ID → its files' stems, sorted
	for id, paths := range cache.FilesByMovie() {
		if id == "" { // only in a hand-edited cache; it can match an unrelated Plex item
			continue
		}
		for _, p := range paths {
			base := filepath.Base(p)
			movies[id] = append(movies[id], strings.TrimSuffix(base, filepath.Ext(base)))
		}
		slices.SortFunc(movies[id], byName)
	}
	ids := make([]string, 0, len(movies))
	for id := range movies {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(byName(movies[a][0], movies[b][0]), cmp.Compare(a, b))
	})

	var stats Stats
	saver := cacheSaver{cache: cache}
	for i, id := range ids {
		if ctx.Err() != nil {
			stats.NotReached += len(ids) - i
			break
		}
		stats.add(processLanguageOnly(ctx, id, movies[id], tmdb, plex, cache, manualData, overwrite))
		saver.save(movies[id][0])
	}
	stats.LostSave = saver.finish()
	return stats
}

// mergedLanguageEntry takes each language key from the first stem whose
// manual_data.json entry sets it. stem names the entry that set "language",
// or is the first stem when none did.
func mergedLanguageEntry(stems []string, manualData map[string]MovieManualEntry) (entry MovieManualEntry, stem string) {
	stem = stems[0]
	for _, s := range stems {
		e := manualData[s]
		if entry.Language == "" && e.Language != "" {
			entry.Language, stem = e.Language, s
		}
		entry.AltLanguage = cmp.Or(entry.AltLanguage, e.AltLanguage)
		entry.Alt2Language = cmp.Or(entry.Alt2Language, e.Alt2Language)
	}
	return entry, stem
}

// processLanguageOnly sets the streams of the movie tmdbID, whose files have
// the given stems, and prints its result line, named by the first stem. Each
// of its languages comes from the first stem whose manual_data.json entry sets
// it. TMDB is called only when none sets "language", or the streams are due.
// The first Ctrl+C lets the movie finish; one the kill ends is ResultNotReached.
func processLanguageOnly(ctx context.Context, tmdbID string, stems []string, tmdb TMDBMovieClient, plex PlexMovieClient, cache *MovieRatingCache, manualData map[string]MovieManualEntry, overwrite bool) FileResult {
	name := stems[0]
	entry, entryStem := mergedLanguageEntry(stems, manualData)

	stopped := func() FileResult {
		fmt.Printf("[STOP]    %s (interrupted; streams not fully set)\n", name)
		return ResultNotReached
	}
	var details *MovieDetails
	// fetchDetails is false, with the result to return, when TMDB's are missing.
	fetchDetails := func() (FileResult, bool) {
		if details != nil {
			return 0, true
		}
		d, err := tmdb.GetMovieDetails(ctx, tmdbID)
		if killed(ctx, err) {
			return stopped(), false
		}
		if err != nil {
			fmt.Printf("[ERR]     %s: TMDB details: %v\n", name, err)
			return ResultError, false
		}
		details = &d
		return 0, true
	}

	tmdbLang := ""
	if entry.Language == "" {
		if res, ok := fetchDetails(); !ok {
			return res
		}
		tmdbLang = details.OriginalLanguage
	}
	langs := entry.audioLangs(tmdbLang)
	if langs.Default == "" {
		fmt.Printf("[SKIP]    %s (TMDB has no original language; set \"language\" for %q in manual_data.json)\n", name, entryStem)
		return ResultSkipped
	}
	if !streamsDue(plex, cache, tmdbID, langs, overwrite) {
		fmt.Printf("[SKIP]    %s (streams set earlier)\n", name)
		return ResultSkipped
	}

	// Plex is searched by TMDB's title, so a remake can't match.
	if res, ok := fetchDetails(); !ok {
		return res
	}
	year := releaseYear(details.ReleaseDate)
	if year == "" {
		year = extractYear(name)
	}
	rk, failed, lookupStopped := lookupPlexMovie(ctx, plex, tmdbID, details.Title, year, "streams not set", "--language-only")
	if lookupStopped {
		return stopped()
	}
	if failed != "" {
		fmt.Printf("[ERR]     %s (failed: %s)\n", name, failed)
		return ResultError
	}
	if rk == "" {
		fmt.Printf("[SKIP]    %s (not in Plex)\n", name)
		return ResultSkipped
	}

	langSet, altSuffix, ok, pushStopped := pushPlexStreams(ctx, plex, cache, rk, tmdbID, entryStem, langs, overwrite)
	if pushStopped {
		return stopped()
	}
	if !ok {
		fmt.Printf("[ERR]     %s (failed: Plex streams)\n", name)
		return ResultError
	}
	if langSet == "" {
		fmt.Printf("[SKIP]    %s (lang: unchanged%s)\n", name, altSuffix)
		return ResultSkipped
	}
	fmt.Printf("[UPDATED] %s (lang: %s%s)\n", name, langSet, altSuffix)
	return ResultUpdated
}
