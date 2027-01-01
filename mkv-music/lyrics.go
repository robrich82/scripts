package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const lyricsExt = ".lrc"

// LyricsStats holds counters for the lyrics timestamp pass.
type LyricsStats struct {
	Updated int
	Failed  int
}

// isLyrics reports whether name is a lyrics file.
func isLyrics(name string) bool {
	return strings.EqualFold(filepath.Ext(name), lyricsExt)
}

// songFor returns the audio file in dirFiles that lyricsFile belongs to: the
// one with the same name bar the extension. An exact match beats one differing
// in case; audioExts order settles a song held in two formats.
func songFor(lyricsFile string, dirFiles []string) (string, bool) {
	base := strings.TrimSuffix(lyricsFile, filepath.Ext(lyricsFile))
	best, bestRank := "", 2*len(audioExts)
	for _, f := range dirFiles {
		ext := filepath.Ext(f)
		fBase := strings.TrimSuffix(f, ext)
		if !strings.EqualFold(fBase, base) {
			continue
		}
		for i, audioExt := range audioExts {
			if !strings.EqualFold(ext, audioExt) {
				continue
			}
			rank := i
			if fBase != base {
				rank += len(audioExts)
			}
			if rank < bestRank {
				best, bestRank = f, rank
			}
		}
	}
	return best, best != ""
}

// LyricsOutcome is a run's lyrics-renaming result.
type LyricsOutcome struct {
	Renamed    int
	NotRenamed []string // paths whose rename was skipped, refused or failed
	Unmatched  []string // paths of lyrics with no song to go to
}

// Lyrics returns the lyrics-renaming outcome of the runs so far.
func (p *Processor) Lyrics() LyricsOutcome {
	return p.lyrics
}

// renameLyrics finds each lyrics file in dir that no other file shares a name
// with, as after its song was renamed, and offers to rename it to a song that has no
// lyrics yet. It takes no cutoff: renaming a song doesn't change its
// modification date. Once ctx is cancelled it starts no more files.
func (p *Processor) renameLyrics(ctx context.Context, dir string) {
	entries, err := os.ReadDir(dir) // afresh: videos may just have been renamed
	if err != nil {
		fmt.Printf("[WARN] Skipping lyrics in unreadable %s: %v\n", dir, err)
		return
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() {
			files = append(files, e.Name())
		}
	}
	leftovers := slices.DeleteFunc(slices.Clone(files), func(f string) bool {
		return !isLyrics(f) || hasOwner(f, files)
	})
	// Lyrics whose exact title is free go first, so that others can't take the song.
	var rest []string
	for _, f := range leftovers {
		_, free := songNames(files)
		if _, ok := sameTitle(f, free); !ok {
			rest = append(rest, f)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		files = p.renameLeftover(ctx, dir, f, files)
	}
	for _, f := range rest {
		if ctx.Err() != nil {
			return
		}
		files = p.renameLeftover(ctx, dir, f, files)
	}
}

// renameLeftover offers to rename dir's lyrics file f to its best match, and
// records the outcome. It returns files, dir's file names, with any rename
// made, so that the song now counts as having lyrics.
func (p *Processor) renameLeftover(ctx context.Context, dir, f string, files []string) []string {
	path := filepath.Join(dir, f)
	songBase, ok := matchLyrics(f, files)
	if !ok {
		fmt.Printf("[WARN] No song found for lyrics: %s\n", f)
		p.lyrics.Unmatched = append(p.lyrics.Unmatched, path)
		return files
	}
	target := songBase + filepath.Ext(f)
	switch p.renameLyricsFile(ctx, dir, f, target) {
	case "renamed":
		files[slices.Index(files, f)] = target
		p.lyrics.Renamed++
		p.markArtistTouched(dir)
	case "skipped":
		p.lyrics.NotRenamed = append(p.lyrics.NotRenamed, path)
	}
	return files
}

// baseName returns name without its extension.
func baseName(name string) string {
	return strings.TrimSuffix(name, filepath.Ext(name))
}

// hasOwner reports whether a file in dirFiles that isn't lyrics shares
// lyricsFile's name: a song, a music video, or a format not in audioExts.
func hasOwner(lyricsFile string, dirFiles []string) bool {
	return slices.ContainsFunc(dirFiles, func(f string) bool {
		return !isLyrics(f) && strings.EqualFold(baseName(f), baseName(lyricsFile))
	})
}

// lyricsTitleCutoff is how alike two titles must be to suggest a match. It is
// stricter than for videos: lyrics are checked on every run, and the songs
// left without any are often unrelated instrumentals.
const lyricsTitleCutoff = 0.5

// songNames returns the names, without extension, of the songs in dirFiles, and
// of those with no lyrics yet. free is sorted, so the same song wins a tie on
// every run.
func songNames(dirFiles []string) (songs, free []string) {
	for _, f := range dirFiles {
		base := baseName(f)
		if !containsStr(audioExts, strings.ToLower(filepath.Ext(f))) || slices.Contains(songs, base) {
			continue
		}
		songs = append(songs, base)
		if !slices.ContainsFunc(dirFiles, func(l string) bool { return isLyrics(l) && strings.EqualFold(baseName(l), base) }) {
			free = append(free, base)
		}
	}
	slices.Sort(free)
	return songs, free
}

// sameTitle returns the first of songs with lyricsFile's title, ignoring case
// and track numbers.
func sameTitle(lyricsFile string, songs []string) (string, bool) {
	_, title := splitTrack(baseName(lyricsFile))
	for _, song := range songs {
		if _, songTitle := splitTrack(song); strings.EqualFold(songTitle, title) {
			return song, true
		}
	}
	return "", false
}

// matchLyrics returns the name, without extension, of the song in dirFiles
// that lyricsFile most likely belongs to, among those with no lyrics yet: one
// with the same title, as after a renumbering; else one with the same track
// number, unless every song has that number (a lone song still wins); else the
// one with the closest title.
func matchLyrics(lyricsFile string, dirFiles []string) (string, bool) {
	songs, free := songNames(dirFiles)
	if song, ok := sameTitle(lyricsFile, free); ok {
		return song, true
	}
	track, title := splitTrack(baseName(lyricsFile))
	hasTrack := func(song string) bool {
		t, _ := splitTrack(song)
		return t == track
	}
	otherTrack := slices.ContainsFunc(songs, func(song string) bool { return !hasTrack(song) })
	if track != "" && (otherTrack || len(songs) == 1) {
		numbered := slices.DeleteFunc(slices.Clone(free), func(song string) bool { return !hasTrack(song) })
		if song, ok := closestTitle(title, numbered, 0); ok {
			return song, true
		}
	}
	return closestTitle(title, free, lyricsTitleCutoff)
}

// splitTrack splits "01 - Title" into its track number and title. A name with
// no track number is all title.
func splitTrack(name string) (track, title string) {
	if t := trackNumber(name); isTrackNumber(t) {
		return t, name[len(t)+len(" - "):]
	}
	return "", name
}

// closestTitle returns the song whose title is most like title, ignoring case,
// if it is at least cutoff alike.
func closestTitle(title string, songs []string, cutoff float64) (string, bool) {
	best, bestRatio := "", -1.0
	for _, song := range songs {
		_, songTitle := splitTrack(song)
		a, b := strings.ToLower(title), strings.ToLower(songTitle)
		// An artist both names start with says nothing about the title.
		if artist, rest, ok := strings.Cut(a, " - "); ok && strings.HasPrefix(b, artist+" - ") {
			a, b = rest, strings.TrimPrefix(b, artist+" - ")
		}
		if r := sequenceRatio(a, b); r > bestRatio {
			best, bestRatio = song, r
		}
	}
	if bestRatio < cutoff {
		return "", false
	}
	return best, true
}

// renameLyricsFile asks whether to rename dir's lyrics file to target, and
// does so. Returns "renamed", "skipped" (also when refused or failed) or
// "stopped" (interrupted at the prompt).
func (p *Processor) renameLyricsFile(ctx context.Context, dir, file, target string) string {
	fmt.Printf("\n[?] LYRICS WITHOUT A SONG: %s\n", file)
	fmt.Printf("    SUGGESTED MATCH: %s\n", target)
	choice, err := p.prompter.Ask("    (r)ename, (s)kip: ")
	if ctx.Err() != nil { // the Ctrl+C may land just after an answer
		return promptStopped()
	}
	if err != nil {
		return noAnswer(err)
	}
	if strings.ToLower(strings.TrimSpace(choice)) != "r" {
		fmt.Println("    [SKIP] Kept original name.")
		return "skipped"
	}
	newPath := filepath.Join(dir, target)
	// os.Rename would silently replace an existing file.
	if _, err := os.Lstat(newPath); err == nil {
		fmt.Printf("    [SKIP] Target already exists, not overwriting: %s\n", target)
		return "skipped"
	} else if !errors.Is(err, fs.ErrNotExist) {
		fmt.Printf("    [ERROR] Could not check target: %v\n", err)
		return "skipped"
	}
	if err := p.renamer(filepath.Join(dir, file), newPath); err != nil {
		fmt.Printf("    [ERROR] Could not rename: %v\n", err)
		return "skipped"
	}
	fmt.Printf("    [OK] Renamed to: %s\n", target)
	return "renamed"
}

// printLyricsSummary prints a run's lyrics-renaming outcome, or nothing when
// every lyrics file already had its song.
func printLyricsSummary(lyrics LyricsOutcome) {
	for _, list := range []struct {
		heading string
		paths   []string
	}{
		{"LYRICS WITHOUT A SONG", lyrics.Unmatched},
		{"LYRICS NOT RENAMED", lyrics.NotRenamed},
	} {
		if len(list.paths) == 0 {
			continue
		}
		fmt.Printf("\n--- %s (%d) ---\n", list.heading, len(list.paths))
		for _, path := range list.paths {
			fmt.Println(path)
		}
	}
	if lyrics.Renamed > 0 {
		fmt.Printf("\nLyrics renamed: %d\n", lyrics.Renamed)
	}
}

// SetLyricsTimestamps walks root and gives each lyrics file its song's modified
// and creation times. It takes no cutoff: new lyrics often belong to an old
// song. Once ctx is cancelled it starts no more files and returns ctx's error.
func SetLyricsTimestamps(ctx context.Context, root string, timer FileTimer) (LyricsStats, error) {
	var stats LyricsStats
	var lyrics []string // paths
	dirFiles := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			fmt.Printf("[LYRICS] Skipping unreadable %s: %v\n", path, err)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		dir := filepath.Dir(path)
		dirFiles[dir] = append(dirFiles[dir], d.Name())
		if isLyrics(d.Name()) && d.Type().IsRegular() { // a link would date its target
			lyrics = append(lyrics, path)
		}
		return nil
	})
	if err != nil {
		return stats, err
	}
	for _, path := range lyrics {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		dir, name := filepath.Split(path)
		song, ok := songFor(name, dirFiles[filepath.Dir(path)])
		if !ok {
			continue
		}
		updated, err := copyTimestamps(filepath.Join(dir, song), path, timer)
		switch {
		case err != nil:
			fmt.Printf("[LYRICS] Error: %s: %v\n", name, err)
			stats.Failed++
		case updated:
			fmt.Printf("[LYRICS] Updated: %s\n", name)
			stats.Updated++
		}
	}
	return stats, nil
}

// copyTimestamps gives dst src's modified and creation times, and reports
// whether either differed by more than a second.
func copyTimestamps(src, dst string, timer FileTimer) (updated bool, err error) {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return false, err
	}
	dstInfo, err := os.Stat(dst)
	if err != nil {
		return false, err
	}
	if srcInfo.ModTime().Sub(dstInfo.ModTime()).Abs() > time.Second {
		if err := timer.SetTimes(dst, srcInfo.ModTime()); err != nil {
			return false, err
		}
		updated = true
	}
	created, ok, err := timer.CreationTime(src)
	if err != nil {
		return false, err
	}
	if ok && timer.CreationTimeNeedsUpdate(dst, created.Unix()) {
		if err := timer.SetCreationTime(dst, created); err != nil {
			return false, err
		}
		updated = true
	}
	return updated, nil
}

// syncLyrics runs the lyrics timestamp pass, after syncAudio so that it copies
// the songs' final dates. It prints a total only when a file was updated or
// failed, or the pass was interrupted.
func syncLyrics(ctx context.Context, root string, timer FileTimer) {
	if ctx.Err() != nil {
		fmt.Println("\nLyrics timestamp sync skipped (interrupted)")
		return
	}
	stats, err := SetLyricsTimestamps(ctx, root, timer)
	interrupted := ""
	if err != nil {
		interrupted = " (interrupted)"
	}
	if stats != (LyricsStats{}) || err != nil {
		fmt.Printf("\nLyrics timestamps%s: %d updated, %d failed\n", interrupted, stats.Updated, stats.Failed)
	}
}
