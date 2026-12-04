package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pathIdentifier returns tracks by file extension: the source extension maps
// to srcTracks, anything else (the converted temp file) to outTracks.
type pathIdentifier struct {
	srcExt    string
	srcTracks int
	outTracks int
	srcErr    error
}

func (p *pathIdentifier) Identify(_ context.Context, path string) (*MKVInfo, error) {
	n := p.outTracks
	if strings.EqualFold(filepath.Ext(path), p.srcExt) {
		if p.srcErr != nil {
			return nil, p.srcErr
		}
		n = p.srcTracks
	}
	info := &MKVInfo{}
	for i := range n {
		info.Tracks = append(info.Tracks, Track{ID: i, Type: "video"})
	}
	return info, nil
}

func (p *pathIdentifier) ReadTagDate(context.Context, string) (time.Time, bool) {
	return time.Time{}, false
}

// writeMux stands in for mkvmerge: it writes dst.
func writeMux(_ context.Context, _, dst string) error {
	return os.WriteFile(dst, []byte("mkv"), 0o644)
}

// oldSource writes dir/name with a modification time in the past.
func oldSource(t *testing.T, dir, name string) (string, time.Time) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("mp4"), 0o644); err != nil {
		t.Fatal(err)
	}
	mod := time.Date(2019, 6, 1, 12, 0, 0, 0, time.Local)
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
	return path, mod
}

// assertOnly fails unless dir holds exactly the named files.
func assertOnly(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, ",") != strings.Join(names, ",") {
		t.Errorf("dir holds %v, want %v", got, names)
	}
}

func TestConvertToMKV_Success(t *testing.T) {
	dir := t.TempDir()
	src, mod := oldSource(t, dir, "Movie (2019).mp4")

	dst, err := convertToMKV(t.Context(), src, &pathIdentifier{srcExt: ".mp4", srcTracks: 2, outTracks: 2}, writeMux)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "Movie (2019).mkv"); dst != want {
		t.Errorf("dst = %s, want %s", dst, want)
	}
	assertOnly(t, dir, "Movie (2019).mkv")
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(mod) {
		t.Errorf("mtime = %v, want the source's %v", st.ModTime(), mod)
	}
}

func TestConvertToMKV_MKVExists_LeavesBoth(t *testing.T) {
	dir := t.TempDir()
	src, _ := oldSource(t, dir, "ep.avi")
	if err := os.WriteFile(filepath.Join(dir, "ep.mkv"), []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	muxed := false
	mux := func(context.Context, string, string) error { muxed = true; return nil }

	_, err := convertToMKV(t.Context(), src, &pathIdentifier{srcExt: ".avi", srcTracks: 1, outTracks: 1}, mux)
	if !errors.Is(err, errMKVExists) {
		t.Errorf("err = %v, want errMKVExists", err)
	}
	if muxed {
		t.Error("mkvmerge ran although the MKV exists")
	}
	assertOnly(t, dir, "ep.avi", "ep.mkv")
	assertContent(t, filepath.Join(dir, "ep.mkv"), "existing")
}

func TestConvertToMKV_UnsupportedContainer(t *testing.T) {
	dir := t.TempDir()
	src, _ := oldSource(t, dir, "clip.wmv")
	_, err := convertToMKV(t.Context(), src, &pathIdentifier{srcExt: ".wmv"}, writeMux)
	if !errors.Is(err, errUnsupportedContainer) {
		t.Errorf("err = %v, want errUnsupportedContainer", err)
	}
	assertOnly(t, dir, "clip.wmv")
}

// An Identify error means mkvmerge itself failed, not that it can't read the
// container, so it must not be reported as the (warning-only) unsupported case.
func TestConvertToMKV_IdentifyError_IsAFailure(t *testing.T) {
	dir := t.TempDir()
	src, _ := oldSource(t, dir, "clip.mp4")
	_, err := convertToMKV(t.Context(), src, &pathIdentifier{srcExt: ".mp4", srcErr: errors.New("mkvmerge not found")}, writeMux)
	if err == nil || errors.Is(err, errUnsupportedContainer) {
		t.Errorf("err = %v, want a plain failure", err)
	}
	assertOnly(t, dir, "clip.mp4")
}

// The MKV appearing while mkvmerge runs must not be overwritten: os.Rename
// replaces an existing file.
func TestConvertToMKV_MKVAppearsDuringMux_LeavesBoth(t *testing.T) {
	dir := t.TempDir()
	src, _ := oldSource(t, dir, "ep.mp4")
	racing := func(_ context.Context, _, dst string) error {
		if err := os.WriteFile(filepath.Join(dir, "ep.mkv"), []byte("existing"), 0o644); err != nil {
			return err
		}
		return os.WriteFile(dst, []byte("mkv"), 0o644)
	}

	_, err := convertToMKV(t.Context(), src, &pathIdentifier{srcExt: ".mp4", srcTracks: 1, outTracks: 1}, racing)
	if !errors.Is(err, errMKVExists) {
		t.Errorf("err = %v, want errMKVExists", err)
	}
	assertOnly(t, dir, "ep.mkv", "ep.mp4")
	assertContent(t, filepath.Join(dir, "ep.mkv"), "existing")
}

func TestConvertToMKV_IdentifyOutputFails_KeepsSource(t *testing.T) {
	dir := t.TempDir()
	src, _ := oldSource(t, dir, "ep.mp4")
	ident := &outErrIdentifier{pathIdentifier{srcExt: ".mp4", srcTracks: 2}}

	if _, err := convertToMKV(t.Context(), src, ident, writeMux); err == nil {
		t.Fatal("want an error")
	}
	assertOnly(t, dir, "ep.mp4")
}

// outErrIdentifier fails to identify anything but the source.
type outErrIdentifier struct{ pathIdentifier }

func (o *outErrIdentifier) Identify(ctx context.Context, path string) (*MKVInfo, error) {
	if !strings.EqualFold(filepath.Ext(path), o.srcExt) {
		return nil, errors.New("truncated output")
	}
	return o.pathIdentifier.Identify(ctx, path)
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s holds %q, want %q", filepath.Base(path), got, want)
	}
}

func TestConvertToMKV_MuxFails_KeepsSource(t *testing.T) {
	dir := t.TempDir()
	src, _ := oldSource(t, dir, "ep.mpg")
	partial := func(_ context.Context, _, dst string) error {
		_ = os.WriteFile(dst, []byte("half"), 0o644)
		return errors.New("mkvmerge: exit status 2")
	}

	if _, err := convertToMKV(t.Context(), src, &pathIdentifier{srcExt: ".mpg", srcTracks: 2, outTracks: 2}, partial); err == nil {
		t.Fatal("want an error")
	}
	assertOnly(t, dir, "ep.mpg")
}

func TestConvertToMKV_TrackCountMismatch_KeepsSource(t *testing.T) {
	dir := t.TempDir()
	src, _ := oldSource(t, dir, "ep.mov")

	_, err := convertToMKV(t.Context(), src, &pathIdentifier{srcExt: ".mov", srcTracks: 3, outTracks: 2}, writeMux)
	if err == nil || !strings.Contains(err.Error(), "2 tracks, source has 3") {
		t.Errorf("err = %v, want a track count mismatch", err)
	}
	assertOnly(t, dir, "ep.mov")
}

// End to end through mkvmerge: a real MP4 becomes an MKV with the same tracks
// and timestamps, and an unsupported WMV is left alone.
func TestRealMKVRunner_ConvertToMKV(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not in PATH")
	}
	runner, err := newRealMKVRunner()
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	makeClip := func(name, vcodec, acodec string) string {
		path := filepath.Join(dir, name)
		out, err := exec.CommandContext(t.Context(), ffmpeg, "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=duration=1:size=64x64:rate=5",
			"-f", "lavfi", "-i", "sine=duration=1", "-c:v", vcodec, "-c:a", acodec, "-shortest", path).CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg %s: %v\n%s", name, err, out)
		}
		return path
	}
	mp4 := makeClip("clip.mp4", "mpeg4", "aac")
	mod := time.Date(2019, 6, 1, 12, 0, 0, 0, time.Local)
	if err := os.Chtimes(mp4, mod, mod); err != nil {
		t.Fatal(err)
	}
	srcStat, err := os.Stat(mp4)
	if err != nil {
		t.Fatal(err)
	}

	dst, err := runner.ConvertToMKV(t.Context(), mp4)
	if err != nil {
		t.Fatal(err)
	}
	info, err := runner.Identify(t.Context(), dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Tracks) != 2 {
		t.Errorf("MKV has %d tracks, want 2", len(info.Tracks))
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(mod) {
		t.Errorf("mtime = %v, want %v", st.ModTime(), mod)
	}
	if ct, want := creationTime(st), creationTime(srcStat); !ct.Equal(want) {
		t.Errorf("creation time = %v, want the source's %v", ct, want)
	}

	wmv := makeClip("other.wmv", "wmv2", "wmav2")
	if _, err := runner.ConvertToMKV(t.Context(), wmv); !errors.Is(err, errUnsupportedContainer) {
		t.Errorf("wmv: err = %v, want errUnsupportedContainer", err)
	}
	assertOnly(t, dir, "clip.mkv", "other.wmv")
}
