package main

import (
	"fmt"
	"testing"
	"time"
)

// Each case gives TMDB's original language and the accounts' languages as the
// sources write them, with audio tracks as mkvmerge reports them.
func TestPlanTrim_LanguageForms(t *testing.T) {
	for _, tc := range []struct {
		origin, account string
		audio           []string
		removed         []int
	}{
		{"es", "", []string{"spa", "eng"}, []int{2}},
		{"es", "en", []string{"spa", "eng", "ger"}, []int{3}},
		{"ja", "es", []string{"jpn", "spa", "ger"}, []int{3}},
		{"ro", "de", []string{"rum", "ger", "rus"}, []int{3}},
		{"cn", "en", []string{"chi", "eng"}, nil},
		{"no", "de", []string{"nob", "ger", "eng"}, []int{3}},
		{"de", "no", []string{"ger", "nno"}, nil},
		{"sh", "en", []string{"srp", "eng"}, nil},
		{"tl", "en", []string{"fil", "eng"}, nil},
		// The original isn't there, so any track may be it with a wrong tag.
		{"ja", "en", []string{"eng", "ger"}, nil},
		{"xx", "en", []string{"eng", "ger"}, nil},
		// An untagged track may be the original, and is kept.
		{"ja", "en", []string{"und", "eng", "ger"}, []int{3}},
	} {
		t.Run(fmt.Sprint(tc.origin, tc.account, tc.audio), func(t *testing.T) {
			var info MKVInfo
			for i, lang := range tc.audio {
				info.Tracks = append(info.Tracks, audioTrack(i+1, lang, "A_AC3", 6, i == 0))
			}
			langs := parseAccountLangs(fmt.Appendf(nil, `{"T": {"alt-language": %q}}`, tc.account))["T"]
			plan := PlanTrim(info, OriginInfo{OrigLang: tc.origin}.OrigLangISO(), langs)
			if got := trackIDs(plan.RemoveAudio); !intsEqual(got, tc.removed) {
				t.Errorf("RemoveAudio = %v, want %v", got, tc.removed)
			}
			if len(plan.MismatchedAudio) != 0 {
				t.Errorf("MismatchedAudio = %v, want none", trackIDs(plan.MismatchedAudio))
			}
		})
	}
}

func TestPlanTrim_GroupedOriginalComesFirst(t *testing.T) {
	info := MKVInfo{Tracks: []Track{audioTrack(1, "eng", "A_AC3", 6, true), audioTrack(2, "nob", "A_AC3", 6, false)}}
	if got := trackIDs(PlanTrim(info, "nor", []string{"eng"}).KeepAudio); !intsEqual(got, []int{2, 1}) {
		t.Errorf("KeepAudio = %v, want [2 1]", got)
	}
}

// A Romanian film keeps its Romanian tag and audio, and is flagged original.
func TestRunAll_RomanianIsNotRussian(t *testing.T) {
	dir := t.TempDir()
	makeMKVFile(t, dir, "film.mkv")
	lib := &Library{Path: dir, Overrides: []DirOverride{{Path: ".", OriginLang: "ro"}}}
	info := &MKVInfo{Tracks: []Track{
		{ID: 0, Type: "video", Properties: TrackProperties{Language: "rum", LanguageIETF: "ro"}},
		audioTrack(1, "rum", "A_AC3", 6, true),
		audioTrack(2, "eng", "A_AC3", 6, false),
	}}
	ed, rem := &editRecorder{}, &recordingRemuxer{}
	pr := &prefixPrompter{answers: map[string]string{"[TRIM]": "y"}}
	captureStdout(t, func() {
		_, _ = RunAll(t.Context(), dir, t.TempDir(), lib, &fakeIdentifier{info: info}, ed, pr, nil, rem, nil, time.Time{})
	})
	if got := ed.retagEdits("rus"); len(got) != 0 {
		t.Errorf("edits retag Romanian as Russian: %v", got)
	}
	if len(ed.edits) != 1 || !hasEdit(ed.edits[0], "flag-original=1") {
		t.Errorf("edits = %v, want flag-original=1", ed.edits)
	}
	if len(rem.plans) != 1 || !intsEqual(trackIDs(rem.plans[0].RemoveAudio), []int{2}) {
		t.Errorf("plans = %+v, want one removing track 2", rem.plans)
	}
}
