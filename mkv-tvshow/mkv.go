package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
)

// AttachmentInfo describes which image types are already attached to an MKV file.
type AttachmentInfo struct {
	HasJPEG bool
	HasPNG  bool
}

// MKVRunner abstracts the mkvpropedit, mkvmerge and mkvextract calls so that the
// processor logic can be tested without invoking real binaries.
type MKVRunner interface {
	// Available returns true if mkvpropedit was found in PATH.
	Available() bool
	// ProbeAttachments inspects an MKV file for existing image attachments.
	ProbeAttachments(ctx context.Context, filePath string) (AttachmentInfo, error)
	// Apply runs mkvpropedit on filePath with the given extra arguments. It takes
	// no ctx: an edit in place must never be killed part-way.
	// Returns combined stdout+stderr, the process exit code, and any exec error.
	Apply(filePath string, extraArgs []string) (combined string, rc int, err error)
	// WriteTempTags writes XML to a temp file and returns its path.
	WriteTempTags(xml string) (string, error)
	// DownloadPoster fetches a poster image to a temp file and returns its path.
	// A non-200 status or an empty body is an error.
	DownloadPoster(ctx context.Context, url string) (string, error)
	// Cleanup removes the given temp file paths, ignoring errors.
	Cleanup(paths ...string)
	// ExtractTags returns all Matroska tags XML for filePath, per-track included.
	// Returns ("", nil) when the file has no tags.
	ExtractTags(ctx context.Context, filePath string) (string, error)
	// ReadTitle returns the file's segment title ("" when it has none), or
	// errNoMKVMerge when mkvmerge isn't in PATH, or another error when mkvmerge
	// can't read the file.
	ReadTitle(ctx context.Context, filePath string) (string, error)
}

// errNoMKVMerge lets ReadTitle's callers tell a missing mkvmerge from a file
// it can't read.
var errNoMKVMerge = errors.New("mkvmerge not found in PATH")

// realMKVRunner is the production MKVRunner.
type realMKVRunner struct {
	mkvpropedit string // path found via exec.LookPath
	mkvmerge    string // path found via exec.LookPath (empty if not found)
	mkvextract  string // path found via exec.LookPath (empty if not found)
}

func newRealMKVRunner() *realMKVRunner {
	r := &realMKVRunner{}
	r.mkvpropedit, _ = exec.LookPath("mkvpropedit")
	r.mkvmerge, _ = exec.LookPath("mkvmerge")
	r.mkvextract, _ = exec.LookPath("mkvextract")
	return r
}

func (r *realMKVRunner) Available() bool {
	return r.mkvpropedit != ""
}

func (r *realMKVRunner) ProbeAttachments(ctx context.Context, filePath string) (AttachmentInfo, error) {
	if r.mkvmerge == "" {
		return AttachmentInfo{}, nil
	}
	out, err := command(ctx, r.mkvmerge, "-i", filePath).CombinedOutput()
	if err != nil {
		// mkvmerge may exit non-zero for warnings; treat output as valid,
		// unless the kill may have cut it short.
		if err := commandErr(ctx, err); len(out) == 0 || killContext(ctx).Err() != nil {
			return AttachmentInfo{}, err
		}
	}
	combined := string(out)
	return AttachmentInfo{
		HasJPEG: strings.Contains(combined, "image/jpeg") || strings.Contains(combined, "type 'image/jpeg'"),
		HasPNG:  strings.Contains(combined, "image/png") || strings.Contains(combined, "type 'image/png'"),
	}, nil
}

func (r *realMKVRunner) Apply(filePath string, extraArgs []string) (string, int, error) {
	args := append([]string{filePath}, extraArgs...)
	// Never killed, but isolated so the terminal's Ctrl+C doesn't reach it.
	cmd := command(context.Background(), r.mkvpropedit, args...)
	out, err := cmd.CombinedOutput()
	combined := string(out)
	rc := 0
	if cmd.ProcessState != nil {
		rc = cmd.ProcessState.ExitCode()
	}
	// A non-zero exit is an *exec.ExitError; that is not an
	// "exec error" for our purposes — the caller inspects rc and combined.
	if err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); !ok {
			return combined, rc, err
		}
	}
	return combined, rc, nil
}

func (r *realMKVRunner) WriteTempTags(xml string) (string, error) {
	f, err := os.CreateTemp("", "mkv-tags-*.xml")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.WriteString(xml); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (r *realMKVRunner) DownloadPoster(ctx context.Context, posterURL string) (string, error) {
	client := &http.Client{Timeout: httpTimeout}
	req, err := http.NewRequestWithContext(killContext(ctx), http.MethodGet, posterURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status %s", resp.Status)
	}
	body, err := sniffImage(resp.Body)
	if err != nil {
		return "", err
	}

	f, err := os.CreateTemp("", "mkv-poster-*.jpg")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(f, body); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// sniffImage checks that body starts like an image, so an HTML page served with
// 200 (a captive portal, a CDN error page) isn't attached as the cover. It
// returns a reader that still yields the whole body.
func sniffImage(body io.Reader) (io.Reader, error) {
	br := bufio.NewReaderSize(body, 512)
	head, err := br.Peek(512)
	if len(head) == 0 {
		if err == nil || errors.Is(err, io.EOF) {
			return nil, errors.New("empty response body")
		}
		return nil, err
	}
	if ct := http.DetectContentType(head); !strings.HasPrefix(ct, "image/") {
		return nil, fmt.Errorf("response is %s, not an image", ct)
	}
	return br, nil
}

func (r *realMKVRunner) Cleanup(paths ...string) {
	for _, p := range paths {
		if p != "" {
			os.Remove(p)
		}
	}
}

func (r *realMKVRunner) ExtractTags(ctx context.Context, filePath string) (string, error) {
	if r.mkvextract == "" {
		return "", fmt.Errorf("mkvextract not found in PATH")
	}
	f, err := os.CreateTemp("", "mkv-tags-*.xml")
	if err != nil {
		return "", err
	}
	name := f.Name()
	f.Close()
	defer os.Remove(name)

	out, err := command(ctx, r.mkvextract, filePath, "tags", name).CombinedOutput()
	// A killed mkvextract can exit 1 (Windows), so the kill is checked first:
	// its tags may be cut short, and writing them back would drop the rest.
	if err = commandErr(ctx, err); err != nil {
		// Exit code 1 means warnings only — check output for actual errors.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() > 1 {
			return "", fmt.Errorf("mkvextract: %w: %s", err, out)
		}
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (r *realMKVRunner) ReadTitle(ctx context.Context, filePath string) (string, error) {
	if r.mkvmerge == "" {
		return "", errNoMKVMerge
	}
	out, err := command(ctx, r.mkvmerge, "-J", filePath).Output()
	err = commandErr(ctx, err) // a kill can look like an exit code
	rc := 0
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		rc = exitErr.ExitCode()
	case err != nil:
		return "", err
	}
	return titleFromIdentify(out, rc)
}

// titleFromIdentify returns the container title from mkvmerge -J's output and
// exit code, or an error naming why mkvmerge couldn't read the file.
func titleFromIdentify(out []byte, rc int) (string, error) {
	var info struct {
		Container struct {
			Recognized bool `json:"recognized"`
			Properties struct {
				Title string `json:"title"`
			} `json:"properties"`
		} `json:"container"`
		Errors []string `json:"errors"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return "", fmt.Errorf("mkvmerge -J (exit code %d) output: %w", rc, err)
	}
	errs := make([]string, len(info.Errors))
	for i, e := range info.Errors {
		errs[i] = strings.TrimSpace(e) // each ends in a newline
	}
	switch {
	case len(errs) > 0:
		return "", fmt.Errorf("mkvmerge: %s", strings.Join(errs, "; "))
	case rc != 0 && rc != 1: // 1 means warnings only
		return "", fmt.Errorf("mkvmerge -J: exit code %d", rc)
	case !info.Container.Recognized:
		return "", errors.New("mkvmerge didn't recognise the file")
	}
	return info.Container.Properties.Title, nil
}

// emptyTagsDoc is a tags document with no tags. mkvpropedit rejects an empty
// file but accepts this.
const emptyTagsDoc = "<Tags></Tags>"

// checkTagsDoc rejects XML that doesn't end with </Tags>. mkvpropedit would
// apply a self-closed <Tags/> as "no tags" and reject a truncated document.
func checkTagsDoc(tagsXML string) error {
	trimmed := strings.TrimSpace(tagsXML)
	if !strings.HasSuffix(trimmed, "</Tags>") {
		// The tail shows where it went wrong; the head is mkvextract's header.
		tail := []rune(trimmed)
		if len(tail) > 80 {
			tail = tail[len(tail)-80:]
		}
		return fmt.Errorf("not a Matroska tags document, ends with %q", string(tail))
	}
	return nil
}

// simpleTagRe matches the opening and closing tags of <Simple> elements.
var simpleTagRe = regexp.MustCompile(`</?Simple>`)

// topLevelSimples returns the [start, end) spans of the outermost <Simple>
// elements in s, skipping nested ones.
func topLevelSimples(s string) [][2]int {
	var spans [][2]int
	depth, start := 0, 0
	for _, loc := range simpleTagRe.FindAllStringIndex(s, -1) {
		if s[loc[0]+1] != '/' {
			if depth == 0 {
				start = loc[0]
			}
			depth++
			continue
		}
		if depth == 0 {
			continue // stray </Simple>
		}
		depth--
		if depth == 0 {
			spans = append(spans, [2]int{start, loc[1]})
		}
	}
	return spans
}

var (
	simpleNameRe   = regexp.MustCompile(`<Name>\s*([^<]*?)\s*</Name>`)
	simpleStringRe = regexp.MustCompile(`<String>\s*([^<]*?)\s*</String>`)
	lawRatingRe    = regexp.MustCompile(`<Name>\s*LAW_RATING\s*</Name>`)
)

// simpleEl is a <Simple>'s own <Name> and <String>, and its nested <Simple>s.
type simpleEl struct{ name, value, nested string }

func parseSimple(el string) simpleEl {
	inner := strings.TrimSuffix(strings.TrimPrefix(el, "<Simple>"), "</Simple>")
	var own, nested strings.Builder
	last := 0
	for _, s := range topLevelSimples(inner) {
		own.WriteString(inner[last:s[0]])
		nested.WriteString(inner[s[0]:s[1]])
		last = s[1]
	}
	own.WriteString(inner[last:])
	e := simpleEl{nested: nested.String()}
	if m := simpleNameRe.FindStringSubmatch(own.String()); m != nil {
		e.name = m[1]
	}
	if m := simpleStringRe.FindStringSubmatch(own.String()); m != nil {
		e.value = m[1]
	}
	return e
}

func isDebandElement(e simpleEl) bool { return e.name == "DEBAND" }

// isRatingElement reports whether e is the NZ COUNTRY element holding LAW_RATING.
func isRatingElement(e simpleEl) bool {
	return e.name == "COUNTRY" && e.value == "NZ" && lawRatingRe.MatchString(e.nested)
}

// isManagedElement reports whether e is one this tool writes.
func isManagedElement(e simpleEl) bool {
	switch e.name {
	case "DATE", "YEAR", "SUMMARY", "TMDB_ID", "DEBAND":
		return true
	}
	return isRatingElement(e)
}

// removeElements deletes from every <Tag> block the top-level <Simple>
// elements that drop selects, and deletes a block it leaves with no <Simple>,
// which mkvpropedit would reject.
func removeElements(tagsXML string, drop func(fileLevel bool, e simpleEl) bool) string {
	return tagBlockRe.ReplaceAllStringFunc(tagsXML, func(block string) string {
		fileLevel := isFileLevelTag(block)
		spans := topLevelSimples(block)
		kept := len(spans)
		for _, s := range slices.Backward(spans) {
			if drop(fileLevel, parseSimple(block[s[0]:s[1]])) {
				block = strings.TrimRight(block[:s[0]], " \t\r\n") + block[s[1]:]
				kept--
			}
		}
		if kept == 0 && len(spans) > 0 {
			return ""
		}
		return block
	})
}

// replaceElement removes every top-level element for which match returns
// true and, if el is not empty, adds el to the file-level tag block. Blank
// input is treated as a file with no tags.
func replaceElement(tagsXML string, match func(simpleEl) bool, el string) (string, error) {
	if strings.TrimSpace(tagsXML) == "" {
		tagsXML = emptyTagsDoc
	}
	if err := checkTagsDoc(tagsXML); err != nil {
		return "", err
	}
	updated := removeElements(tagsXML, func(_ bool, e simpleEl) bool { return match(e) })
	if el == "" {
		return updated, nil
	}
	return insertFileLevelElements(updated, el), nil
}

// updateDebandInXML removes the DEBAND element from a Matroska tags XML string
// and, if deband is true, adds it to the file-level tag block.
func updateDebandInXML(tagsXML string, deband bool) (string, error) {
	var el string
	if deband {
		el = "<Simple><Name>DEBAND</Name><String>true</String></Simple>"
	}
	return replaceElement(tagsXML, isDebandElement, el)
}

// updateRatingInXML removes the NZ COUNTRY/LAW_RATING element from a Matroska
// tags XML string and, unless rating is RatingNone, adds the new one to the
// file-level tag block.
func updateRatingInXML(tagsXML string, rating NZRating) (string, error) {
	var el string
	if rating != RatingNone {
		el = fmt.Sprintf(
			"<Simple><Name>COUNTRY</Name><String>NZ</String>"+
				"<Simple><Name>LAW_RATING</Name><String>%s</String></Simple></Simple>",
			rating)
	}
	return replaceElement(tagsXML, isRatingElement, el)
}

// tagBlockRe matches one <Tag> element; Matroska tags don't nest <Tag>.
var tagBlockRe = regexp.MustCompile(`(?s)<Tag>.*?</Tag>`)

// targetsRe matches a <Tag>'s <Targets>, capturing its contents.
var targetsRe = regexp.MustCompile(`(?s)<Targets\s*/>|<Targets>(.*?)</Targets>`)

var targetTypeValueRe = regexp.MustCompile(`<TargetTypeValue>\s*(\d+)\s*</TargetTypeValue>`)

// isFileLevelTag reports whether a <Tag> block applies to the whole file: no
// track, edition, chapter or attachment UID, and TargetTypeValue 50 or none.
// mkvextract omits the default 50 and writes <Targets />.
func isFileLevelTag(block string) bool {
	m := targetsRe.FindStringSubmatch(block)
	if m == nil {
		return true
	}
	if strings.Contains(m[1], "UID>") {
		return false
	}
	v := targetTypeValueRe.FindStringSubmatch(m[1])
	return v == nil || v[1] == "50"
}

// fileLevelTagCloseIndex returns the index of the </Tag> that closes the
// first file-level tag block, or -1 if there is none.
func fileLevelTagCloseIndex(xml string) int {
	for _, loc := range tagBlockRe.FindAllStringIndex(xml, -1) {
		if isFileLevelTag(xml[loc[0]:loc[1]]) {
			return loc[1] - len("</Tag>")
		}
	}
	return -1
}

// insertFileLevelElements adds els to the first file-level tag block, or to a
// new one before </Tags>: Plex doesn't read them from a per-track block.
// tagsXML must pass checkTagsDoc.
func insertFileLevelElements(tagsXML, els string) string {
	if pos := fileLevelTagCloseIndex(tagsXML); pos >= 0 {
		return tagsXML[:pos] + els + tagsXML[pos:]
	}
	idx := strings.LastIndex(tagsXML, "</Tags>")
	return tagsXML[:idx] + "<Tag><Targets><TargetTypeValue>50</TargetTypeValue></Targets>" + els + "</Tag>" + tagsXML[idx:]
}

// mergeEpisodeTags merges fresh (buildTagXML output) into existing (mkvextract output,
// "" when untagged), because "--tags all:" replaces every tag. It replaces
// this tool's file-level elements, clears DEBAND and the NZ rating from other
// blocks too, and keeps everything else.
func mergeEpisodeTags(existing, fresh string) (string, error) {
	fresh = strings.TrimSpace(fresh)
	if fresh == "" {
		return existing, nil
	}
	if strings.TrimSpace(existing) == "" {
		return fresh, nil
	}
	if err := checkTagsDoc(existing); err != nil {
		return "", err
	}
	targetsEnd := strings.Index(fresh, "</Targets>")
	tagEnd := strings.LastIndex(fresh, "</Tag>")
	if targetsEnd < 0 || tagEnd < targetsEnd {
		return "", fmt.Errorf("fresh tags have no <Tag> block: %q", fresh)
	}
	freshEls := fresh[targetsEnd+len("</Targets>") : tagEnd]

	stripped := removeElements(existing, func(fileLevel bool, e simpleEl) bool {
		if fileLevel {
			return isManagedElement(e)
		}
		return isDebandElement(e) || isRatingElement(e)
	})
	return insertFileLevelElements(stripped, freshEls), nil
}

// xmlEscape replaces XML special characters so they are safe inside tag values.
func xmlEscape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	return s
}

// buildTagXML constructs the Matroska tags XML string for the given metadata.
// Returns an empty string if there is nothing to tag.
func buildTagXML(summary, tmdbID, dateStr string, rating NZRating, deband bool) string {
	var elements []string

	if dateStr != "" {
		datePart, _, _ := strings.Cut(dateStr, "T")
		yearPart, _, _ := strings.Cut(dateStr, "-")
		elements = append(elements,
			fmt.Sprintf("<Simple><Name>DATE</Name><String>%s</String></Simple>", datePart),
			fmt.Sprintf("<Simple><Name>YEAR</Name><String>%s</String></Simple>", yearPart),
		)
	}
	if summary != "" {
		elements = append(elements,
			fmt.Sprintf("<Simple><Name>SUMMARY</Name><String>%s</String></Simple>", xmlEscape(summary)),
		)
	}
	if tmdbID != "" {
		elements = append(elements,
			fmt.Sprintf("<Simple><Name>TMDB_ID</Name><String>%s</String></Simple>", tmdbID),
		)
	}
	if rating != RatingNone {
		// COUNTRY is a nesting tag; LAW_RATING must be nested inside it.
		elements = append(elements, fmt.Sprintf(
			"<Simple><Name>COUNTRY</Name><String>NZ</String>"+
				"<Simple><Name>LAW_RATING</Name><String>%s</String></Simple></Simple>",
			rating))
	}
	if deband {
		elements = append(elements,
			"<Simple><Name>DEBAND</Name><String>true</String></Simple>",
		)
	}

	if len(elements) == 0 {
		return ""
	}
	return fmt.Sprintf(
		"<Tags><Tag><Targets><TargetTypeValue>50</TargetTypeValue></Targets>%s</Tag></Tags>",
		strings.Join(elements, ""),
	)
}
