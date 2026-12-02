package toolsrv

// The decoded inputs. The engine's decode step runs before any agent starts
// and writes, under the read-only InputsTextDir, an index of every input
// (InputsIndexFile) and the text decoded from each input that is not text
// already (InputsTextSubdir/<path>), and HTML's Markdown
// (InputsConvertedSubdir/ <path>). list_inputs answers from the index, with
// the views each input has. read_input and search_inputs read either view:
// the text, which is the decoded text of a document, HTML's Markdown, or the
// file itself; or the original, the file as uploaded, a binary one as a
// base64 page, which a file no reader took has too. A document is read as its
// text by default, anything else as its original. Without an index (a
// built-in whose caller decoded its documents itself, or a run with no
// inputs) list_inputs and read_input answer from /inputs as they always have,
// a binary file as base64 only when the original is asked for, and
// search_inputs searches the inputs that are UTF-8 text.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The decoded-inputs layout the engine writes and this server reads.
const (
	InputsIndexFile   = "inputs.json"
	InputsIndexSchema = "inputs/v1"
	InputsTextSubdir  = "text"
	// InputsConvertedSubdir holds the Markdown view of a file read as
	// text: HTML converted by pandoc.
	InputsConvertedSubdir = "converted"
)

// The two views of an input.
const (
	ViewText     = "text"
	ViewOriginal = "original"
)

// validView holds a view the model asked for to the two; empty asks for
// each input's default.
func validView(view string) error {
	if view == "" || view == ViewText || view == ViewOriginal {
		return nil
	}
	return fmt.Errorf("view must be %q or %q, not %q", ViewText, ViewOriginal, view)
}

// InputsIndex is every input of the run and what the decode step made of
// it, in path order.
type InputsIndex struct {
	Schema string `json:"schema"`
	// DefaultView is the release's own default (its manifest's
	// inputs.view): ViewText or ViewOriginal, which each
	// input that has that view is read in when the model asks for none.
	// Empty keeps each input's own default.
	DefaultView string       `json:"defaultView,omitempty"`
	Files       []InputEntry `json:"files"`
}

// InputEntry is one input. Its Type and outcome restate the decode
// report's own (runnerimage/decode) as plain strings: this package is
// stdlib-only and independent of its siblings, and the engine fills them
// only from the decode's fixed vocabulary.
type InputEntry struct {
	// Path is the input's slash path under InputsDir.
	Path string `json:"path"`
	// Type is the kind of file the decode step detected (pdf, document,
	// image, text, …).
	Type string `json:"type"`
	// Bytes is the size of the input as given.
	Bytes int64 `json:"bytes"`
	// Unread, when set, is why the input could not be read; empty means
	// it was read.
	Unread string `json:"unread,omitempty"`
	// Decoded says its text is at InputsTextSubdir/<Path>; a read input
	// that was not decoded is text, read as it is.
	Decoded   bool   `json:"decoded,omitempty"`
	DecodedBy string `json:"decodedBy,omitempty"`
	// TextBytes is the size of the text read_input serves for it.
	TextBytes int64 `json:"textBytes,omitempty"`
	// InArchive is the archive it was unpacked from: its Path is
	// <archive>/<member>, it is not under InputsDir, and its text, decoded or
	// read as it is, is at InputsTextSubdir/<Path>.
	InArchive string `json:"inArchive,omitempty"`
	// Unpacked says it is an archive whose members are entries of their
	// own; Partial, when set, is why only part of it was unpacked.
	Unpacked bool   `json:"unpacked,omitempty"`
	Partial  string `json:"partial,omitempty"`
	// MIME is the type the decode step detected it as, from its fixed
	// vocabulary's shape; a binary original's page names it.
	MIME string `json:"mime,omitempty"`
	// Converted says a file read as text also has a Markdown text view at
	// InputsConvertedSubdir/<Path>, written by ConvertedBy (pandoc, for
	// HTML), ConvertedBytes long.
	Converted      bool   `json:"converted,omitempty"`
	ConvertedBy    string `json:"convertedBy,omitempty"`
	ConvertedBytes int64  `json:"convertedBytes,omitempty"`
	// Original says an input that is Unread, since no decoder reads it,
	// can still be read as uploaded: a file as staged that no reader
	// took, never one ClamAV found, refused, or inside a .git folder.
	Original bool `json:"original,omitempty"`
	// releaseView is the index's DefaultView, stamped on each entry as
	// the index is read; never part of the file.
	releaseView string
}

// hasOriginal says whether the file as uploaded can be read: an input as
// staged is under InputsDir, whether or not a decoder read it, and a
// member read as text was copied out unchanged; a member decoded from a
// document stayed in the decode container.
func (e InputEntry) hasOriginal() bool {
	return e.Original || (e.hasText() && (e.InArchive == "" || !e.Decoded))
}

// viewOrDefault is the view asked for, or, when none was, the one
// read_input and search_inputs read: the release's default where the input
// has that view else its own, a document's
// text and anything else as uploaded, HTML included.
func (e InputEntry) viewOrDefault(view string) string {
	switch {
	case view != "":
		return view
	case e.releaseView == ViewText && e.hasText():
		return ViewText
	case e.releaseView == ViewOriginal && e.hasOriginal():
		return ViewOriginal
	case e.Decoded:
		return ViewText
	}
	return ViewOriginal
}

// views is list_inputs' word for the views an input has, the default first.
func (e InputEntry) views() string {
	switch {
	case e.Original:
		return "original (no text)"
	case !e.hasText():
		return "-"
	case e.Decoded && e.hasOriginal():
		if e.viewOrDefault("") == ViewOriginal {
			return "original (default), text"
		}
		return "text (default), original"
	case e.Decoded:
		return "text"
	case e.Converted:
		if e.viewOrDefault("") == ViewText {
			return "text (Markdown; default), original"
		}
		return "original (default), text (Markdown)"
	}
	return "original (default; the text is the same)"
}

// viewOf is where one view of an entry lives, resolved under its own root
// by rs, or why the entry has no such view.
func (s *server) viewOf(rs *resolvers, e InputEntry, view string) (string, error) {
	if err := validView(view); err != nil {
		return "", err
	}
	switch e.viewOrDefault(view) {
	case ViewText:
		if e.Unread != "" {
			return "", fmt.Errorf("%s has no text: %s", e.Path, e.Unread)
		}
		if e.Converted {
			return rs.under(filepath.Join(s.spec.InputsTextDir, InputsConvertedSubdir), e.Path)
		}
		return s.textOf(rs, e)
	case ViewOriginal:
		if !e.hasOriginal() {
			return "", fmt.Errorf("%s has no original view: it was decoded from a document inside %s, which stayed in the decode step; read its text", e.Path, e.InArchive)
		}
		if e.InArchive != "" && !e.Original {
			return s.textOf(rs, e)
		}
	}
	return rs.under(s.spec.InputsDir, e.Path)
}

// Outcome is the entry's outcome as list_inputs says it.
func (e InputEntry) Outcome() string {
	switch {
	case e.Unread != "":
		return "unread: " + e.Unread
	case e.Unpacked && e.Partial != "":
		return "unpacked in part: " + e.Partial
	case e.Unpacked:
		return "unpacked"
	}
	return "read"
}

// hasText says whether read_input and search_inputs serve a text for it.
func (e InputEntry) hasText() bool {
	return e.Unread == "" && !e.Unpacked
}

// The bounds on what the decoded-inputs tools read.
const (
	maxInputsIndexBytes = 4 << 20
	// maxSearchFileBytes is the most of one text search_inputs reads: the
	// decode step's own cut.
	maxSearchFileBytes = 10 << 20
	maxSearchQuery     = 256
	defaultSearchHits  = 20
	maxSearchHits      = 100
	searchExcerptBytes = 160
)

// inputsIndex reads the run's index: nil with no error when there is none.
func (s *server) inputsIndex() (*InputsIndex, error) {
	if s.spec.InputsTextDir == "" {
		return nil, nil
	}
	abs, err := resolveUnder(s.spec.InputsTextDir, InputsIndexFile)
	if err != nil {
		return nil, err
	}
	data, err := readCapped(abs, maxInputsIndexBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the inputs index: %w", err)
	}
	var idx InputsIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("the inputs index: %w", err)
	}
	if idx.Schema != InputsIndexSchema {
		return nil, fmt.Errorf("the inputs index has schema %q, not %q", idx.Schema, InputsIndexSchema)
	}
	if idx.DefaultView != "" && validView(idx.DefaultView) != nil {
		return nil, fmt.Errorf("the inputs index names an unknown default view %q", idx.DefaultView)
	}
	for i := range idx.Files {
		idx.Files[i].releaseView = idx.DefaultView
	}
	return &idx, nil
}

// textOf is where the text read_input serves for an entry lives, resolved
// under its own root by rs: the decoded text, or the original when it is
// text.
func (s *server) textOf(rs *resolvers, e InputEntry) (string, error) {
	if e.Decoded || e.InArchive != "" {
		return rs.under(filepath.Join(s.spec.InputsTextDir, InputsTextSubdir), e.Path)
	}
	return rs.under(s.spec.InputsDir, e.Path)
}

// lookup finds the entry for a cleaned path.
func (idx *InputsIndex) lookup(clean string) (InputEntry, bool) {
	for _, e := range idx.Files {
		if e.Path == clean {
			return e, true
		}
	}
	return InputEntry{}, false
}

// under is the entries at or below a cleaned path ("." is every one).
func (idx *InputsIndex) under(clean string) []InputEntry {
	if clean == "." {
		return idx.Files
	}
	var out []InputEntry
	for _, e := range idx.Files {
		if e.Path == clean || strings.HasPrefix(e.Path, clean+"/") {
			out = append(out, e)
		}
	}
	return out
}

// listIndexed is list_inputs from the index: one input a line, under a
// header naming the columns, from the entry offset and within the result
// budget (page.go).
func listIndexed(idx *InputsIndex, clean string, offset int, bud budget) (string, bool) {
	entries := idx.under(clean)
	if len(entries) == 0 {
		if clean == "." {
			return "(no input files provided for this run)", false
		}
		return fmt.Sprintf("list_inputs: no input at %q", clean), true
	}
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		text := "-"
		if e.hasText() {
			text = strconv.FormatInt(e.TextBytes, 10)
			if e.Converted {
				text = strconv.FormatInt(e.ConvertedBytes, 10)
			}
		}
		lines = append(lines, fmt.Sprintf("%s\t%s\t%d\t%s\t%s\t%s", e.Path, e.Type, e.Bytes, e.Outcome(), text, e.views()))
	}
	return bud.listPage("path\ttype\tbytes\toutcome\ttext bytes\tviews", lines, offset, "pass path to list one folder"), false
}

func searchInputsSchema() map[string]any {
	return objSchema(map[string]any{
		"query":      strProp("the word or phrase to find, matched without regard to case"),
		"path":       strProp("inputs-relative file or directory to search; empty or \".\" searches every input"),
		"maxResults": intProp(fmt.Sprintf("most matching lines to return (default %d, at most %d)", defaultSearchHits, maxSearchHits)),
		"view":       viewProp(),
	}, "query")
}

// searchTarget is one text search_inputs reads: the input's path as the
// model names it, and where its text is.
type searchTarget struct {
	path, abs string
}

func (s *server) toolSearchInputs(raw json.RawMessage) (string, bool) {
	var a struct {
		Query      string `json:"query"`
		Path       string `json:"path"`
		MaxResults int    `json:"maxResults"`
		View       string `json:"view"`
	}
	if err := unmarshalArgs(raw, &a); err != nil {
		return s.failed("search_inputs", err)
	}
	needle, limit, refused := searchQuery(ToolSearchInputs, a.Query, a.MaxResults)
	switch {
	case refused != "":
		return refused, true
	case s.spec.InputsDir == "":
		return "search_inputs: no inputs channel configured", true
	}
	if err := validView(a.View); err != nil {
		return "search_inputs: " + err.Error(), true
	}
	clean := "."
	if a.Path != "" {
		rel, err := s.folderRel(s.spec.InputsDir, a.Path)
		if err != nil {
			return s.failed("search_inputs", err)
		}
		clean = path.Clean(rel)
		if _, err := resolveUnder(s.spec.InputsDir, clean); err != nil {
			return s.failed("search_inputs", err)
		}
	}
	// One deadline for the whole call, so the answer arrives while the
	// harness still waits for it, and part of it for the listing, so what
	// was listed is read.
	start := time.Now()
	deadline := start.Add(s.searchTimeout)
	targets, cut, err := s.searchTargets(clean, a.View, nil, s.listBy(start))
	if err != nil {
		return s.failed("search_inputs", err)
	}
	if len(targets) == 0 && !cut {
		if idx, err := s.inputsIndex(); err == nil && !s.inputAt(idx, clean) {
			return s.failed("search_inputs", s.noInputAt(idx, clean))
		}
	}
	s.noteInputSearch(clean, targets)
	var m matches
	for _, t := range targets {
		if time.Now().After(deadline) {
			cut = true
			break
		}
		data, err := readPrefix(t.abs, maxSearchFileBytes)
		if err != nil {
			continue
		}
		m.add(t.path, data, needle, limit)
	}
	tail := ""
	if cut {
		tail = fmt.Sprintf("\n[the search stopped at its %s limit, so this is part of the answer; narrow it with path]", s.searchTimeout)
	}
	if m.total == 0 {
		return fmt.Sprintf("no input text matches %q", strings.TrimSpace(a.Query)) + tail, false
	}
	return searchAnswer(m.hits, m.total, s.spec.Limits.budget().less(tail)) + tail, false
}

// searchQuery holds a search's query and count to their bounds: the
// lower-cased query to match, the most hits to keep, or the refusal.
func searchQuery(tool, query string, maxResults int) (needle string, limit int, refused string) {
	query = strings.TrimSpace(query)
	switch {
	case query == "":
		return "", 0, tool + ": query is required"
	case len(query) > maxSearchQuery:
		return "", 0, fmt.Sprintf("%s: query is longer than %d bytes", tool, maxSearchQuery)
	}
	limit = maxResults
	if limit <= 0 {
		limit = defaultSearchHits
	}
	return strings.ToLower(query), min(limit, maxSearchHits), ""
}

// matches is a search's matching lines: the first ones kept as
// path:line: excerpt, and how many there were in all.
type matches struct {
	hits  []string
	total int
}

// add matches each line of one file's text (a text that is not UTF-8 is
// not searched), keeping at most limit hits in all.
func (m *matches) add(name string, data []byte, needle string, limit int) {
	if !utf8.Valid(data) {
		return
	}
	for i, line := range strings.Split(string(data), "\n") {
		at := indexFold(line, needle)
		if at < 0 {
			continue
		}
		if m.total++; len(m.hits) < limit {
			m.hits = append(m.hits, fmt.Sprintf("%s:%d: %s", name, i+1, excerpt(line, at)))
		}
	}
}

// searchAnswer is a search's hits, one a line, as many as fit the result
// budget (page.go), and a line saying how many matching lines it left out.
func searchAnswer(hits []string, total int, b budget) string {
	room := b.room()
	var out strings.Builder
	shown := 0
	for _, h := range hits {
		if int64(out.Len()+len(h)+1) > room.bytes || shown+1 > room.lines {
			break
		}
		if shown > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(h)
		shown++
	}
	if total > shown {
		fmt.Fprintf(&out, "\n[%d more matching lines not shown; narrow the query or pass path]", total-shown)
	}
	return out.String()
}

// searchTargets is the texts under a cleaned path, in the view asked for
// (each input's default when none is): from the index when there is one,
// an input without that view left out, else every regular file under
// /inputs (a link is never followed), which is both views at once. keep,
// when set, is asked about each input's path before anything about it is
// read from the disk, so a search narrowed by name checks only the inputs
// it searches. Listing stops at deadline, and cut says it stopped: what
// it listed by then is searched.
func (s *server) searchTargets(clean, view string, keep func(string) bool, deadline time.Time) (out []searchTarget, cut bool, err error) {
	idx, err := s.inputsIndex()
	if err != nil {
		return nil, false, err
	}
	if idx != nil {
		rs := newResolvers(s.fsCalls)
		for _, e := range idx.under(clean) {
			if !e.hasText() || (keep != nil && !keep(e.Path)) {
				continue
			}
			if time.Now().After(deadline) {
				return out, true, nil
			}
			v := view
			if v == "" && e.Decoded {
				// A decoded document's original is binary and never
				// searched, so with no view asked its text is, whatever
				// the release's default.
				v = ViewText
			}
			abs, err := s.viewOf(rs, e, v)
			if err != nil {
				continue
			}
			out = append(out, searchTarget{path: e.Path, abs: abs})
		}
		return out, false, nil
	}
	root, err := resolveUnder(s.spec.InputsDir, clean)
	if err != nil {
		return nil, false, err
	}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if time.Now().After(deadline) {
			cut = true
			return fs.SkipAll
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(s.spec.InputsDir, p)
		if err != nil {
			return err
		}
		if rel = filepath.ToSlash(rel); keep == nil || keep(rel) {
			out = append(out, searchTarget{path: rel, abs: p})
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, s.noInputAt(nil, clean)
	}
	return out, cut, err
}

// noteInputSearch tallies a search whose path names one input, the only
// target, for the notice of a file searched piece by piece (repeat.go).
func (s *server) noteInputSearch(clean string, targets []searchTarget) {
	if len(targets) != 1 || targets[0].path != clean {
		return
	}
	if fi, err := os.Stat(targets[0].abs); err == nil {
		s.noteFileSearch(searchedFile{read: ToolReadInput, rel: clean, shown: path.Join(filepath.ToSlash(s.spec.InputsDir), clean), bytes: fi.Size()})
	}
}

// readPrefix reads at most limit bytes of a file, cut back to a rune
// boundary when the file is longer.
func readPrefix(abs string, limit int64) ([]byte, error) {
	data, more, err := readUpTo(abs, limit)
	if more {
		data = trimToRuneEnd(data)
	}
	return data, err
}

// indexFold is the byte offset in s of the first match of needle, a
// lower-cased query, without regard to case; -1 when there is none.
// Lower-casing can change a rune's length, so the offset is found in s
// itself, not in its lower-cased copy.
func indexFold(s, needle string) int {
	if !strings.Contains(strings.ToLower(s), needle) {
		return -1
	}
	for i := range s {
		if hasPrefixFold(s[i:], needle) {
			return i
		}
	}
	return -1
}

// hasPrefixFold says whether s begins with needle, a lower-cased string,
// without regard to case.
func hasPrefixFold(s, needle string) bool {
	for _, want := range needle {
		got, size := utf8.DecodeRuneInString(s)
		if size == 0 || unicode.ToLower(got) != want {
			return false
		}
		s = s[size:]
	}
	return true
}

// excerpt is up to searchExcerptBytes of a line around the match at byte
// at, cut at rune boundaries, with an ellipsis where it was cut.
func excerpt(line string, at int) string {
	line = strings.TrimRight(line, "\r")
	start := max(0, min(at, len(line))-searchExcerptBytes/3)
	for start > 0 && !utf8.RuneStart(line[start]) {
		start--
	}
	end := min(len(line), start+searchExcerptBytes)
	for end < len(line) && !utf8.RuneStart(line[end]) {
		end--
	}
	out := strings.TrimSpace(strings.ReplaceAll(line[start:end], "\t", " "))
	if start > 0 {
		out = "…" + out
	}
	if end < len(line) {
		out += "…"
	}
	return out
}
