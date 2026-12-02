package toolsrv

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// A path that names nothing is answered with what is there: the inputs
// whose paths end the way the path asked for ends, or the entries of the
// deepest folder of the path that exists. A model that left a folder off
// the front of a path, or wrote a file's name from memory, then has the
// name that works in the answer and does not have to search for it.

const (
	// nearPathCount is the most paths an answer suggests.
	nearPathCount = 3
	// nearEntryCount is the most entries of a folder an answer names.
	nearEntryCount = 5
	// nearWalkEntries is the most entries of the inputs folder a
	// suggestion looks at where the run has no index of them.
	nearWalkEntries = 20000
)

// nearPaths is up to n of the paths in all that end as want ends, the
// longest shared ending first: want whole (a path given without its first
// folders), then want without its own first folders (a first folder under
// another name), down to the file's name alone. A folder of all's paths is
// a candidate too, shown with a trailing slash. Within one ending the
// shortest path comes first.
func nearPaths(all []string, want string, n int) []string {
	want = strings.Trim(path.Clean(want), "/")
	if want == "" || want == "." {
		return nil
	}
	folders := map[string]bool{}
	for _, p := range all {
		for d := path.Dir(p); d != "." && d != "/" && !folders[d]; d = path.Dir(d) {
			folders[d] = true
		}
	}
	candidates := make([]string, 0, len(all)+len(folders))
	candidates = append(candidates, all...)
	for d := range folders {
		candidates = append(candidates, d+"/")
	}
	slices.SortFunc(candidates, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
	})
	var out []string
	segs := strings.Split(want, "/")
	for k := range segs {
		tail := strings.Join(segs[k:], "/")
		for _, c := range candidates {
			name := strings.TrimSuffix(c, "/")
			if name == want || slices.Contains(out, c) {
				continue
			}
			if name == tail || strings.HasSuffix(name, "/"+tail) {
				if out = append(out, c); len(out) == n {
					return out
				}
			}
		}
	}
	return out
}

// inputPaths is every input's path: the index's, or with no index the
// regular files under the inputs folder, as many as nearWalkEntries
// entries hold.
func (s *server) inputPaths(idx *InputsIndex) []string {
	var out []string
	if idx != nil {
		for _, e := range idx.Files {
			out = append(out, e.Path)
		}
		return out
	}
	seen := 0
	_ = filepath.WalkDir(s.spec.InputsDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if seen++; seen > nearWalkEntries {
			return fs.SkipAll
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if rel, err := filepath.Rel(s.spec.InputsDir, p); err == nil {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

// inputAt reports whether the cleaned path names an input or a folder of
// inputs.
func (s *server) inputAt(idx *InputsIndex, clean string) bool {
	if clean == "." {
		return true
	}
	if idx != nil {
		return len(idx.under(clean)) > 0
	}
	abs, err := resolveUnder(s.spec.InputsDir, clean)
	if err != nil {
		return false
	}
	_, err = os.Lstat(abs)
	return err == nil
}

// noInputAt is an input tool's answer to a cleaned path that names no
// input: the inputs it may have meant, when there are any. A path that
// names a report this run wrote says so instead, since no input tool
// reads one.
func (s *server) noInputAt(idx *InputsIndex, clean string) error {
	if near := nearPaths(s.inputPaths(idx), clean, nearPathCount); len(near) > 0 {
		return fmt.Errorf("no input at %q. The inputs nearest that path: %s", clean, strings.Join(near, ", "))
	}
	if rest, ok := strings.CutPrefix(clean, "reports/"); ok && s.spec.OutDir != "" {
		if abs, err := resolveUnder(filepath.Join(s.spec.OutDir, "reports"), rest); err == nil {
			if _, err := os.Lstat(abs); err == nil {
				return fmt.Errorf("no input at %q: it is a report this run wrote, which the input tools do not read. Write it again whole, or keep what you will read again in the scratch folder", clean)
			}
		}
	}
	return fmt.Errorf("no input at %q; %s lists the inputs", clean, ToolListInputs)
}

// folderLook is how nearby looks at a folder: whether a path beneath it is
// a folder, and the names in one (a folder's with a trailing slash).
type folderLook struct {
	isDir func(rel string) bool
	names func(rel string) []string
}

// osLook looks at the folder at root with resolveUnder's checks.
func osLook(root string) folderLook {
	return folderLook{
		isDir: func(rel string) bool {
			abs, err := resolveUnder(root, rel)
			if err != nil {
				return false
			}
			fi, err := os.Stat(abs)
			return err == nil && fi.IsDir()
		},
		names: func(rel string) []string {
			abs, err := resolveUnder(root, rel)
			if err != nil {
				return nil
			}
			entries, err := os.ReadDir(abs)
			if err != nil {
				return nil
			}
			return entryNames(entries)
		},
	}
}

func entryNames(entries []fs.DirEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		out = append(out, name)
	}
	return out
}

// nearby says what there is where rel, a cleaned path beneath a folder
// called what, names nothing: the deepest folder of rel that exists, how
// many entries it holds, and the ones named most like the name asked for.
func nearby(what, rel string, look folderLook) string {
	dir, missing := path.Dir(rel), path.Base(rel)
	for dir != "." && !look.isDir(dir) {
		dir, missing = path.Dir(dir), path.Base(dir)
	}
	where := what
	if dir != "." {
		where = fmt.Sprintf("%q", dir)
	}
	names := look.names(dir)
	if len(names) == 0 {
		return where + " is empty"
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(sharedPrefix(b, missing), sharedPrefix(a, missing)), cmp.Compare(a, b))
	})
	shown := names[:min(len(names), nearEntryCount)]
	if len(names) > len(shown) {
		return fmt.Sprintf("%s holds %d entries, the nearest in name: %s", where, len(names), strings.Join(shown, ", "))
	}
	return fmt.Sprintf("%s holds %s", where, strings.Join(shown, ", "))
}

// sharedPrefix is how many leading bytes a and b share, letter case aside.
func sharedPrefix(a, b string) int {
	a, b = strings.ToLower(a), strings.ToLower(b)
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// notThere is a tool's answer to a path beneath a folder called what that
// names nothing, or err itself when it says anything else.
func notThere(err error, what, rel string, look folderLook) error {
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return fmt.Errorf("nothing at %q; %s", rel, nearby(what, rel, look))
}
