package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestToISO639B(t *testing.T) {
	for key, want := range map[string]string{
		"eng": "eng", "en": "eng", "en-US": "eng", "ENG": "eng", " en ": "eng",
		"ja": "jpn", "fra": "fre", "es": "spa", "es-MX": "spa", "spa": "spa",
		"de": "ger", "deu": "ger", "ger": "ger", "zh": "chi", "und": "und",
		"en_US": "eng", "rum": "rum", "ron": "rum", "ro": "rum", "jav": "jav", "kok": "kok", "fry": "fry",
		"cmn": "cmn", "yue": "yue", "mo": "rum", "ruby": "",
		"xyz": "", "x": "", "": "", "klingon": "",
	} {
		got, ok := toISO639B(key)
		if got != want || ok != (want != "") {
			t.Errorf("toISO639B(%q) = %q, %v; want %q", key, got, ok, want)
		}
	}
}

func TestNormalizeIETFKeys_Collisions(t *testing.T) {
	ietf := map[string]string{"en": "en-CA", "eng": "en-GB", "de": "de-AT", "deu": "de-AT"}
	lib := &Library{Overrides: []DirOverride{{Path: "A", IETF: ietf}}}
	got, warnings := normalizeIETFKeys(lib)
	if want := map[string]string{"eng": "en-GB", "ger": "de-AT"}; !maps.Equal(got.Overrides[0].IETF, want) {
		t.Errorf("ietf = %v, want %v", got.Overrides[0].IETF, want)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], `"en"`) {
		t.Errorf("warnings = %q, want one about \"en\"", warnings)
	}
	if len(lib.Overrides[0].IETF) != 4 {
		t.Errorf("the caller's library was changed: %v", lib.Overrides[0].IETF)
	}
}

// ietfKeyRun runs RunAll on one eng/en-US file under an override with the given
// ietf map.
func ietfKeyRun(t *testing.T, ietf map[string]string) (*editRecorder, *prefixPrompter, string) {
	t.Helper()
	dir := t.TempDir()
	makeMKVFile(t, dir, "video.mkv")
	lib := &Library{Path: dir, Overrides: []DirOverride{{Path: ".", IETF: ietf}}}
	info := &MKVInfo{Tracks: []Track{
		{ID: 0, Type: "video", Properties: TrackProperties{Language: "eng", LanguageIETF: "en-US"}},
		{ID: 1, Type: "audio", Properties: TrackProperties{Language: "eng", LanguageIETF: "en-US", CodecID: "A_OPUS", AudioChannels: 2, DefaultTrack: true}},
	}}
	ed := &editRecorder{}
	pr := &prefixPrompter{answers: map[string]string{"[LANGFIX]": "y"}}
	out := captureStdout(t, func() {
		_, _ = RunAll(t.Context(), dir, t.TempDir(), lib, &fakeIdentifier{info: info}, ed, pr, nil, nil, nil, time.Time{})
	})
	return ed, pr, out
}

// An "en" key applies to eng tracks instead of offering to retag them as "en".
func TestRunAll_TwoLetterIETFKeyApplies(t *testing.T) {
	ed, pr, out := ietfKeyRun(t, map[string]string{"en": "en-CA"})
	if pr.count("[LANGFIX]") != 0 || strings.Contains(out, "[WARN]") {
		t.Errorf("prompts = %q, want no [LANGFIX] or [WARN]\n%s", pr.asked, out)
	}
	if got := len(ed.retagEdits("en")); got != 0 {
		t.Errorf("%d edits set language=en", got)
	}
	if !strings.Contains(fmt.Sprint(ed.edits), "language-ietf=en-CA") {
		t.Errorf("edits = %s, want language-ietf=en-CA", fmt.Sprint(ed.edits))
	}
}

// A key that is no language is warned about once and never offered as a fix.
func TestRunAll_UnknownIETFKeyIgnored(t *testing.T) {
	ed, pr, out := ietfKeyRun(t, map[string]string{"xyz": "en-CA"})
	if pr.count("[LANGFIX]") != 0 || strings.Contains(fmt.Sprint(ed.edits), "xyz") {
		t.Errorf("prompts = %q, edits = %s; want neither to use xyz", pr.asked, fmt.Sprint(ed.edits))
	}
	if strings.Count(out, "[WARN]") != 1 || !strings.Contains(out, `ignoring ietf key "xyz"`) {
		t.Errorf("want one [WARN] naming xyz, got:\n%s", out)
	}
}

// Converted keys that clash are ignored rather than one winning.
func TestNormalizeIETFKeys_ConvertedKeysClash(t *testing.T) {
	lib := &Library{Overrides: []DirOverride{{IETF: map[string]string{"pt-BR": "pt-BR", "pt-PT": "pt-PT", "en": "en-CA"}}}}
	got, warnings := normalizeIETFKeys(lib)
	if want := map[string]string{"eng": "en-CA"}; !maps.Equal(got.Overrides[0].IETF, want) {
		t.Errorf("ietf = %v, want %v", got.Overrides[0].IETF, want)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "pt-BR") || !strings.Contains(warnings[0], "pt-PT") {
		t.Errorf("warnings = %q, want one naming both keys", warnings)
	}
}

// Ignoring or merging a key must not make a two-key override look like it has
// one unambiguous language to retag other tracks to.
func TestRunAll_ReducedKeysOfferNoLangFix(t *testing.T) {
	for _, ietf := range []map[string]string{
		{"jpn": "ja-JP", "xyz": "xx"},
		{"jpn": "ja-JP", "ja": "ja-JP"},
	} {
		if _, pr, out := ietfKeyRun(t, ietf); pr.count("[LANGFIX]") != 0 || !strings.Contains(out, "not in override [jpn]") {
			t.Errorf("%v: prompts = %q, want a mismatch warning and no [LANGFIX]\n%s", ietf, pr.asked, out)
		}
	}
}

// A Romanian key must not touch Russian tracks, whose code shares its prefix.
func TestRunAll_RomanianKeyLeavesRussianAlone(t *testing.T) {
	dir := t.TempDir()
	makeMKVFile(t, dir, "video.mkv")
	lib := &Library{Path: dir, Overrides: []DirOverride{{Path: ".", IETF: map[string]string{"rum": "ro-RO"}}}}
	info := &MKVInfo{Tracks: []Track{{ID: 0, Type: "audio", Properties: TrackProperties{
		Language: "rus", LanguageIETF: "ru-RU", CodecID: "A_OPUS", AudioChannels: 2, DefaultTrack: true,
	}}}}
	ed := &editRecorder{}
	captureStdout(t, func() {
		_, _ = RunAll(t.Context(), dir, t.TempDir(), lib, &fakeIdentifier{info: info}, ed, &prefixPrompter{}, nil, nil, nil, time.Time{})
	})
	if edits := fmt.Sprint(ed.edits); strings.Contains(edits, "ro-RO") {
		t.Errorf("edits = %s, want no ro-RO", edits)
	}
}

// A two-letter und_lang still finds the converted key's tag.
func TestRunAll_TwoLetterUndLangMatchesKey(t *testing.T) {
	dir := t.TempDir()
	makeMKVFile(t, dir, "video.mkv")
	lib := &Library{Path: dir, Overrides: []DirOverride{{Path: ".", UndLang: "de", IETF: map[string]string{"de": "de-DE"}}}}
	info := &MKVInfo{Tracks: []Track{{ID: 0, Type: "video", Properties: TrackProperties{Language: "und"}}}}
	ed := &editRecorder{}
	captureStdout(t, func() {
		_, _ = RunAll(t.Context(), dir, t.TempDir(), lib, &fakeIdentifier{info: info}, ed, &prefixPrompter{}, nil, nil, nil, time.Time{})
	})
	if edits := fmt.Sprint(ed.edits); !strings.Contains(edits, "language-ietf=de-DE") {
		t.Errorf("edits = %s, want language-ietf=de-DE", edits)
	}
}

// TMDB's "de" finds the "de" key's tag when a file's only audio is retagged.
func TestRunAll_TwoLetterOriginRetagUsesKey(t *testing.T) {
	dir := t.TempDir()
	makeMKVFile(t, dir, "video.mkv")
	lib := &Library{Path: dir, Overrides: []DirOverride{{Path: ".", OriginLang: "de", IETF: map[string]string{"de": "de-AT"}}}}
	info := &MKVInfo{Tracks: []Track{{ID: 0, Type: "audio", Properties: TrackProperties{
		Language: "eng", LanguageIETF: "en-US", CodecID: "A_AC3", AudioChannels: 6, DefaultTrack: true,
	}}}}
	ed := &editRecorder{}
	pr := &prefixPrompter{answers: map[string]string{"[RETAG]": "y"}}
	out := captureStdout(t, func() {
		_, _ = RunAll(t.Context(), dir, t.TempDir(), lib, &fakeIdentifier{info: info}, ed, pr, nil, &recordingRemuxer{}, nil, time.Time{})
	})
	if pr.count("[RETAG]") != 1 || !strings.Contains(fmt.Sprint(ed.edits), "language-ietf=de-AT") {
		t.Errorf("prompts = %q, edits = %v; want one [RETAG] writing de-AT\n%s", pr.asked, ed.edits, out)
	}
}

// --clean rewrites config.json but leaves the ietf keys as the user wrote them.
func TestRunClean_KeepsIETFKeys(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("APPDATA", cfgHome)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("HOME", cfgHome)
	cfgDir, err := configDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lib := t.TempDir()
	if err := os.Mkdir(filepath.Join(lib, "Kept"), 0o755); err != nil {
		t.Fatal(err)
	}
	ietf := map[string]string{"en": "en-CA", "xyz": "xx"}
	if err := saveGlobalConfig(&GlobalConfig{Libraries: []Library{{Name: "L", Path: lib, Overrides: []DirOverride{
		{Path: "Kept", IETF: ietf}, {Path: "Gone"},
	}}}}); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, runClean)
	got, err := loadGlobalConfig()
	if err != nil {
		t.Fatal(err)
	}
	if ovs := got.Libraries[0].Overrides; len(ovs) != 1 || !maps.Equal(ovs[0].IETF, ietf) {
		t.Errorf("overrides = %+v, want only Kept with %v", ovs, ietf)
	}
}
