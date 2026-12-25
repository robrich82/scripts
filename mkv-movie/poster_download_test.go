package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setTempDir points os.CreateTemp at a fresh dir so tests can check for leaks.
func setTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	t.Setenv("TMPDIR", dir)
	return dir
}

func TestDownloadPoster(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"jpeg", http.StatusOK, "\xff\xd8\xff\xe0\x00\x10JFIF\x00jpegdata", ""},
		{"png", http.StatusOK, "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR", ""},
		{"html page served with 200", http.StatusOK, "<!DOCTYPE html><html><body>Sign in to Wi-Fi</body></html>", "not an image"},
		{"server error", http.StatusServiceUnavailable, "busy", "unexpected status 503"},
		{"empty body", http.StatusOK, "", "empty response body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			dir := setTempDir(t)

			path, err := downloadPoster(t.Context(), srv.URL+"/poster.jpg")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v; want %q", err, tc.wantErr)
				}
				if path != "" {
					t.Errorf("path = %q on error; want empty", path)
				}
				if entries, _ := os.ReadDir(dir); len(entries) != 0 {
					t.Errorf("temp files left behind: %v", entries)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if filepath.Clean(filepath.Dir(path)) != filepath.Clean(dir) {
				t.Errorf("poster written to %q; want it in %q", path, dir)
			}
			got, _ := os.ReadFile(path)
			if string(got) != tc.body {
				t.Errorf("poster content = %q; want %q", got, tc.body)
			}
		})
	}
}

// A poster cut off early, within the sniffed bytes or after them, is an error,
// though what came looks like an image.
func TestDownloadPoster_CutOff(t *testing.T) {
	for _, more := range []int{0, 600} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00" + strings.Repeat("x", more)))
		}))
		defer srv.Close()
		dir := setTempDir(t)
		if path, err := downloadPoster(t.Context(), srv.URL); err == nil {
			t.Errorf("%d more bytes: saved %q; want an error", more, path)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("%d more bytes: temp files left behind: %v", more, entries)
		}
	}
}

func TestProcessFile_PosterDownloadFails_WarnsAndKeepsCover(t *testing.T) {
	cases := []struct {
		name, body, wantWarn string
		status               int
	}{
		{"server error", "", "unexpected status 503", http.StatusServiceUnavailable},
		{"html page served with 200", "<html><body>Sign in to Wi-Fi</body></html>", "response is text/html; charset=utf-8, not an image", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			orig := tmdbImageBase
			tmdbImageBase = srv.URL
			t.Cleanup(func() { tmdbImageBase = orig })

			details := testDetails()
			details.PosterPath = "/poster.jpg"
			path := makeTempMKVNamed(t, "Avengers.Endgame.2019.mkv")
			tmdb := &fakeTMDBMovieClient{tmdbID: "12345", details: details}
			applier := &fakeApplier{}

			out := captureStdout(t, func() {
				processFile(t.Context(), path, tmdb, applier, &fakeFileTimer{}, nil, makeCache(t), nil)
			})
			if !strings.Contains(out, "Poster download failed; cover unchanged: "+tc.wantWarn) {
				t.Errorf("missing poster warning:\n%s", out)
			}
			if len(applier.calls) != 1 || applier.calls[0].posterPath != "" {
				t.Errorf("applier calls = %+v; want one call with no poster", applier.calls)
			}
		})
	}
}
