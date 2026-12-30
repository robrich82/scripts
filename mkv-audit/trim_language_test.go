package main

import (
	"fmt"
	"strings"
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
		{"cn", "en", []string{"chi", "eng", "ger"}, []int{3}},
		{"no", "de", []string{"nob", "ger", "eng"}, []int{3}},
		{"de", "no", []string{"ger", "nno"}, nil},
		{"sh", "en", []string{"srp", "eng", "ger"}, []int{3}},
		{"tl", "en", []string{"fil", "eng", "ger"}, []int{3}},
		{"hr", "en", []string{"hrv", "eng", "ger"}, []int{3}},
		{"de", "nb", []string{"ger", "nor", "eng"}, []int{3}},
		{"sh", "", []string{"srp", "ger"}, []int{2}},
		{"sh", "", []string{"hrv", "ger"}, []int{2}},
		{"sh", "", []string{"bos", "ger"}, []int{2}},
		{"tl", "", []string{"fil", "ger"}, []int{2}},
		// TMDB lists these under the broader language.
		{"de", "", []string{"gsw", "ger", "eng"}, []int{3}},
		{"it", "", []string{"nap", "ita", "eng"}, []int{3}},
		{"it", "", []string{"scn", "ita", "eng"}, []int{3}},
		{"sr", "", []string{"cnr", "srp", "eng"}, []int{3}},
		{"ak", "", []string{"twi", "aka", "eng"}, []int{3}},
		{"fr", "", []string{"frm", "fre", "eng"}, []int{3}},
		{"es", "", []string{"spa", "mul", "eng"}, []int{3}},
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

// Commentary in the original language doesn't show that the film's own audio is
// tagged right, so nothing is removed and the commentary doesn't come first.
func TestPlanTrim_CommentaryIsNotTheOriginal(t *testing.T) {
	for _, lang := range []string{"spa", "und"} {
		for _, p := range []TrackProperties{
			{TrackName: "Director's Commentary"},
			{TrackName: "Audio Description"},
			{TrackName: "Descriptive Audio"},
			{Commentary: true},
			{HearingImpaired: true},
			{VisualImpaired: true},
		} {
			p.Language, p.CodecID, p.AudioChannels = lang, "A_AC3", 2
			extra := Track{ID: 2, Type: "audio", Properties: p}
			plan := PlanTrim(MKVInfo{Tracks: []Track{audioTrack(1, "eng", "A_AC3", 6, true), extra}}, "spa", nil)
			if got := trackIDs(plan.KeepAudio); !intsEqual(got, []int{1, 2}) {
				t.Errorf("%+v: KeepAudio = %v, want [1 2]", p, got)
			}
		}
	}
}

// English audio kept only because the original is missing keeps its signs track.
func TestPlanTrim_KeptEnglishAudioKeepsForcedSubs(t *testing.T) {
	for _, tc := range []struct {
		first   string
		removed []int
	}{{"ger", nil}, {"jpn", []int{4}}} {
		plan := PlanTrim(MKVInfo{Tracks: []Track{
			audioTrack(1, tc.first, "A_AC3", 6, true), audioTrack(2, "eng", "A_AC3", 6, false),
			subTrack(3, "eng", "S_TEXT/ASS", "Full", true, false), subTrack(4, "eng", "S_TEXT/ASS", "Signs", false, true),
		}}, "jpn", nil)
		if got := trackIDs(plan.RemoveSubs); !intsEqual(got, tc.removed) {
			t.Errorf("%s: RemoveSubs = %v, want %v", tc.first, got, tc.removed)
		}
	}
}

// An account that watches in English keeps the signs track even when the file has
// no English audio.
func TestPlanTrim_EnglishAccountKeepsForcedSubsWithoutEnglishAudio(t *testing.T) {
	info := MKVInfo{Tracks: []Track{audioTrack(1, "jpn", "A_AC3", 6, true), subTrack(2, "eng", "S_TEXT/ASS", "Signs", false, true)}}
	if got := trackIDs(PlanTrim(info, "jpn", []string{"eng"}).RemoveSubs); len(got) != 0 {
		t.Errorf("RemoveSubs = %v, want none", got)
	}
}

// With the exact original there, a related language is kept but comes second and
// isn't flagged. Without it, the related one is taken as the original.
func TestRelatedLanguage_ExactOriginalWins(t *testing.T) {
	both := MKVInfo{Tracks: []Track{audioTrack(1, "hrv", "A_AC3", 6, true), audioTrack(2, "srp", "A_AC3", 6, false)}}
	if got := trackIDs(PlanTrim(both, "srp", nil).KeepAudio); !intsEqual(got, []int{2, 1}) {
		t.Errorf("KeepAudio = %v, want [2 1]", got)
	}
	for _, tc := range []struct {
		tracks []Track
		want   int
	}{{both.Tracks, 2}, {both.Tracks[:1], 1}} {
		got := AnalyzeFile(MKVInfo{Tracks: tc.tracks}, AnalyzeOptions{OriginLang: "srp"}).Edits
		want := strings.Join(trackEdit(tc.want, "flag-original", "1"), " ")
		if countEdits(got, "flag-original=1") != 1 || !strings.Contains(strings.Join(got, " "), want) {
			t.Errorf("edits = %v, want only %s", got, want)
		}
	}
}

// The main track of a related language is the original when the exact one has
// only commentary or subtitles.
func TestAnalyzeFile_CommentaryDoesNotUnflagRelatedOriginal(t *testing.T) {
	commentary := audioTrack(2, "srp", "A_AC3", 2, false)
	commentary.Properties.TrackName = "Commentary"
	for _, extra := range []Track{commentary, subTrack(2, "srp", "S_TEXT/UTF8", "", false, false)} {
		got := AnalyzeFile(MKVInfo{Tracks: []Track{audioTrack(1, "hrv", "A_AC3", 6, true), extra}}, AnalyzeOptions{OriginLang: "srp"}).Edits
		if want := strings.Join(trackEdit(1, "flag-original", "1"), " "); !strings.Contains(strings.Join(got, " "), want) {
			t.Errorf("%s: edits = %v, want %s", extra.Type, got, want)
		}
	}
}

func countEdits(edits []string, needle string) int {
	n := 0
	for _, e := range edits {
		if strings.Contains(e, needle) {
			n++
		}
	}
	return n
}

// und_lang's region is written for a language without an IETF mapping, and a
// second run finds nothing to change.
func TestRunAll_UndLangKeepsRegion(t *testing.T) {
	for _, tc := range []struct{ undLang, wantLang, wantTag string }{
		{"pt-BR", "por", "pt-BR"},
		{"zh_TW", "chi", "zh-TW"},
		{"YUE", "chi", "yue"},
		{"cy-UK", "wel", "cy-GB"}, // mkvpropedit refuses "UK" and "in"
		{"in-ID", "ind", "id-ID"},
		{"pt-BRA", "por", ""},     // "bra" is Braj, not a region
		{"en-GB", "eng", "en-US"}, // the IETF map wins
		{"de", "ger", ""},
	} {
		dir := t.TempDir()
		makeMKVFile(t, dir, "film.mkv")
		run := func(lib *Library, lang, tag string) *editRecorder {
			track := subTrack(1, lang, "S_TEXT/UTF8", "", true, false)
			track.Properties.LanguageIETF = tag
			ed := &editRecorder{}
			captureStdout(t, func() {
				_, _ = RunAll(t.Context(), dir, t.TempDir(), lib, &fakeIdentifier{info: &MKVInfo{Tracks: []Track{track}}},
					ed, &prefixPrompter{}, nil, &recordingRemuxer{}, nil, time.Time{})
			})
			return ed
		}
		for _, lib := range []*Library{
			{Path: dir, UndLang: tc.undLang},
			{Path: dir, Overrides: []DirOverride{{Path: ".", UndLang: tc.undLang}}},
		} {
			ed := run(lib, "und", "und")
			if len(ed.edits) != 1 || !hasEdit(ed.edits[0], "language="+tc.wantLang) ||
				hasEdit(ed.edits[0], "language-ietf=") != (tc.wantTag != "") ||
				!hasEdit(ed.edits[0], tc.wantTag) {
				t.Errorf("%s: edits = %v, want %s %s", tc.undLang, ed.edits, tc.wantLang, tc.wantTag)
			}
			if again := run(lib, tc.wantLang, tc.wantTag); len(again.edits) != 0 {
				t.Errorf("%s: second run edits = %v, want none", tc.undLang, again.edits)
			}
		}
	}
}

// mkvmerge reads "hbs" back as "und", so a wrong tag isn't replaced with it.
func TestRunAll_NoRetagToSerboCroatian(t *testing.T) {
	for origin, want := range map[string]int{"sh": 0, "sr": 1} {
		dir := t.TempDir()
		makeMKVFile(t, dir, "film.mkv")
		lib := &Library{Path: dir, Overrides: []DirOverride{{Path: ".", OriginLang: origin}}}
		info := &MKVInfo{Tracks: []Track{audioTrack(1, "spa", "A_AC3", 6, true)}}
		ed, pr := &editRecorder{}, &prefixPrompter{answers: map[string]string{"[RETAG]": "y"}}
		captureStdout(t, func() {
			_, _ = RunAll(t.Context(), dir, t.TempDir(), lib, &fakeIdentifier{info: info}, ed, pr, nil, &recordingRemuxer{}, nil, time.Time{})
		})
		got := 0
		for _, e := range ed.edits {
			got += countEdits(e, "language=")
		}
		if got != want {
			t.Errorf("origin %s: %d language edits (%v), want %d", origin, got, ed.edits, want)
		}
	}
}
