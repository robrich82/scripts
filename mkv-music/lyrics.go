package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
