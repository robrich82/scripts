package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"golang.org/x/text/language"
)

// iso639B maps codes to the ISO 639-2/B code mkvmerge reports for them: the
// ISO 639-2/T codes that differ from their /B form, and "mol", now Romanian.
// "cmn" and "yue" stay out: mkvmerge reports both as "chi", so a key for one
// would retag the other's tracks.
var iso639B = map[string]string{
	"bod": "tib", "ces": "cze", "cym": "wel", "deu": "ger", "ell": "gre",
	"eus": "baq", "fas": "per", "fra": "fre", "hye": "arm", "isl": "ice",
	"kat": "geo", "mkd": "mac", "mri": "mao", "msa": "may", "mya": "bur",
	"nld": "dut", "ron": "rum", "slk": "slo", "sqi": "alb", "zho": "chi",
	"mol": "rum",
}

// toISO639B converts a language code or tag to its ISO 639-2/B code, so "en",
// "en-US" and "ENG" all give "eng". It reports false for anything that isn't a
// known language code. Unlike normalizeLanguage it doesn't match by prefix,
// which would turn "rum" (Romanian) into "rus".
func toISO639B(lang string) (string, bool) {
	code := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(lang), "_", "-"))
	code, _, _ = strings.Cut(code, "-")
	base, err := language.ParseBase(code)
	if err != nil {
		return "", false
	}
	if len(code) == 2 {
		code = base.ISO3()
	}
	if b, ok := iso639B[code]; ok {
		code = b
	}
	return code, true
}

// lookupIETF returns the tag m has for lang. m's keys are ISO 639-2/B, but lang
// may come from und_lang or TMDB as "de" or "deu", so those forms match too.
func lookupIETF(m map[string]string, lang string) (string, bool) {
	if tag, ok := m[lang]; ok {
		return tag, true
	}
	code, ok := toISO639B(lang)
	if !ok {
		return "", false
	}
	tag, ok := m[code]
	return tag, ok
}

// normalizeIETFKeys returns a copy of lib whose "ietf" override keys are ISO
// 639-2/B codes, and a warning for each key it had to ignore. lib itself is
// left alone. A key already in that form wins over one converted to it;
// converted keys that clash are all ignored, as "pt-BR" and "pt-PT" would be.
func normalizeIETFKeys(lib *Library) (*Library, []string) {
	if lib == nil {
		return nil, nil
	}
	var warnings []string
	out := *lib
	out.Overrides = slices.Clone(lib.Overrides)
	for i := range out.Overrides {
		ov := &out.Overrides[i]
		if len(ov.IETF) == 0 {
			continue
		}
		fixed := make(map[string]string, len(ov.IETF))
		converted := map[string][]string{} // code → the keys converted to it
		for _, key := range slices.Sorted(maps.Keys(ov.IETF)) {
			code, ok := toISO639B(key)
			switch {
			case !ok:
				warnings = append(warnings, fmt.Sprintf("config.json: override %q: ignoring ietf key %q: not a language code (use ISO 639-2/B, e.g. \"eng\")", ov.Path, key))
			case code == key:
				fixed[key] = ov.IETF[key]
			default:
				converted[code] = append(converted[code], key)
			}
		}
		for _, code := range slices.Sorted(maps.Keys(converted)) {
			keys := converted[code]
			tag, exact := fixed[code]
			if !exact {
				tag = ov.IETF[keys[0]]
			}
			if slices.ContainsFunc(keys, func(k string) bool { return ov.IETF[k] != tag }) {
				warnings = append(warnings, fmt.Sprintf("config.json: override %q: ignoring ietf keys %q: conflicting tags for %q; use one %q key", ov.Path, keys, code, code))
				continue
			}
			fixed[code] = tag
		}
		ov.IETF = fixed
	}
	return &out, warnings
}
