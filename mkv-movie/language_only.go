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
// the cache is saved after each one. plex must not be nil.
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
	for _, id := range ids {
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
func processLanguageOnly(ctx context.Context, tmdbID string, stems []string, tmdb TMDBMovieClient, plex PlexMovieClient, cache *MovieRatingCache, manualData map[string]MovieManualEntry, overwrite bool) FileResult {
	name := stems[0]
	entry, entryStem := mergedLanguageEntry(stems, manualData)

	var details *MovieDetails
	fetchDetails := func() bool {
		if details != nil {
			return true
		}
		d, err := tmdb.GetMovieDetails(ctx, tmdbID)
		if err != nil {
			fmt.Printf("[ERR]     %s: TMDB details: %v\n", name, err)
			return false
		}
		details = &d
		return true
	}

	tmdbLang := ""
	if entry.Language == "" {
		if !fetchDetails() {
			return ResultError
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
	if !fetchDetails() {
		return ResultError
	}
	year := releaseYear(details.ReleaseDate)
	if year == "" {
		year = extractYear(name)
	}
	rk, failed, _ := lookupPlexMovie(ctx, plex, tmdbID, details.Title, year, "streams not set", "--language-only")
	if failed != "" {
		fmt.Printf("[ERR]     %s (failed: %s)\n", name, failed)
		return ResultError
	}
	if rk == "" {
		fmt.Printf("[SKIP]    %s (not in Plex)\n", name)
		return ResultSkipped
	}

	langSet, altSuffix, ok, _ := pushPlexStreams(ctx, plex, cache, rk, tmdbID, entryStem, langs, overwrite)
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
