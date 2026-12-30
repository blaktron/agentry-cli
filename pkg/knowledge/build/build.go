// Package build makes or extends a knowledge pack with the Knowledge
// Creator: it stages the documents, decodes them before any agent sees them
// (pkg/runner/decode), runs the built-in Creator over their text with the
// pack as it stands attached (pkg/runner/localrun, pkg/runner/engine), and
// applies the pages it wrote — with the documents themselves and their
// decoded text, which only this step, never the model, puts in the pack's
// sources/ — through pkg/knowledge's apply step. The CLI's `agentry
// knowledge create|add` drives it today; the desktop and the cloud build are
// its other callers.
//
// Locally the Creator runs against the model the runner policy names, for
// no credits, and neither the documents nor the pack are scanned: the pack
// records "not scanned". What the web tools bring back is read by AI
// Review before the model reads it.
//
// A build takes documents, a brief, or both: the brief is staged as one more
// text document (brief.md), so its claims are cited and kept like any
// document's. And a build may search the web, with the built-ins' web
// tools and every result read by AI Review first: Options.Web is that
// run's configuration, and a build without it runs the Creator without
// the tools.
package build

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/blaktron/agentry-cli/pkg/knowledge"
	"github.com/blaktron/agentry-cli/pkg/plainpath"
	"github.com/blaktron/agentry-cli/pkg/removal"
	"github.com/blaktron/agentry-cli/pkg/runner/clamdb"
	"github.com/blaktron/agentry-cli/pkg/runner/decode"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/gateway"
	"github.com/blaktron/agentry-cli/pkg/runner/hybrid"
	"github.com/blaktron/agentry-cli/pkg/runner/inference"
	"github.com/blaktron/agentry-cli/pkg/runner/localrun"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/sources"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage"
)

// ensureSignatures is clamdb.Ensure, a variable so the tests use a
// stand-in bundle rather than the registry.
var ensureSignatures = clamdb.Ensure

// hybridClient is hybrid.FromPolicy, a variable so the tests look up
// against a fake service.
var hybridClient = hybrid.FromPolicy

// Options configure one build.
type Options struct {
	// PackDir is the pack to extend, or where to make a new one.
	PackDir string
	// Name names a new pack; ignored when PackDir holds one.
	Name string
	// Documents are the files and directories to ingest.
	Documents []string
	// Brief is what the pack should cover and for whom, in the person's
	// words, at most MaxBriefBytes: kept as sources/brief.md (or
	// brief-N.md when the pack holds one already) and read as a document.
	// A build takes documents, a brief, or both.
	Brief string
	// Sources are the repositories and the files at web addresses to
	// ingest beside the documents (ParseSources), each with its token
	// resolved (sources.ResolveBuildTokens). They are fetched before the
	// decode and kept in the pack as documents are.
	Sources []*sources.Source
	// Web, when set, grants the Creator web_search and web_read for this
	// build, every result read by AI Review first (engine.WebRun); nil
	// runs it without them.
	Web *engine.WebRun

	Home       string
	Policy     *policy.Policy
	PolicySHA  string
	PolicyFile *policy.File
	// Build is the client's build identity: the receipt's and the pack's
	// record of what made it.
	Build string
	// Now dates the pages and the log entry.
	Now time.Time
	// OutDir receives the run's reports and receipts.
	OutDir string
	// Budgets, when set, replace the Creator plan's.
	Budgets *spec.Budgets
	// MaxBytes caps the pack, documents included: knowledge.MaxBytes when
	// zero, Agentry's cap, which a build In Agentry keeps; a build on this
	// computer passes knowledge.MaxLocalBytes.
	MaxBytes int64
	RunID    string
	Stderr   io.Writer
	OnUsage  func(receipt.Usage)
	// Hosted is a sandbox host's build, which never spends a model sign-in
	// (localrun.Run.Hosted).
	Hosted bool
	// Credits is the credits-session client for a policy that pays with
	// Agentry credits (model provider agentry); see localrun.Run.Credits.
	Credits *inference.Client
	// Render lets a hosted build render a page drawn by scripts: its host
	// dispatched it as a browser job. A build on this computer renders
	// without it.
	Render bool
}

// Result is what one build did.
type Result struct {
	// Envelope is the Creator run's receipt; nil when the run never began.
	Envelope *receipt.Envelope
	// Decoded is the decode step over the documents.
	Decoded *decode.Result
	// Applied is the apply step's account; nil when nothing was applied.
	Applied *knowledge.Result
	// Documents are the documents the Creator was given, by the name the
	// pack cites them under; Skipped are those no decoder could read.
	Documents, Skipped []string
	// Sources are the repositories and files the build fetched, each with
	// what it resolved to; nil when the build was given none.
	Sources []FetchedSource
	// NothingNew is the Creator's own one line of why it wrote no page: it
	// read the documents, and the pack held what they say already. The pack
	// then has the line in its log and the documents among its sources, and
	// Applied.Written names only sources it did not hold.
	NothingNew string
	// RunErr is the Creator run's own failure when the build applied what
	// it wrote before it stopped (a budget, a timeout); the pack is valid,
	// and a further build given the same (the documents, the brief, or both)
	// continues it.
	RunErr error
}

// MaxBriefBytes is the most a brief may hold: 8 KiB.
const MaxBriefBytes = 8 << 10

// The brief's document name, and the stem of the names a further brief
// takes (brief-2.md, …), so that an earlier brief's citations still open
// what they cited.
const (
	briefStem = "brief"
	briefName = briefStem + ".md"
)

// CheckBrief refuses a brief past MaxBriefBytes, and a build given neither
// documents nor a brief; the clients ask it before anything runs.
func CheckBrief(documents []string, brief string) error {
	if len(brief) > MaxBriefBytes {
		return fmt.Errorf("the brief is %d bytes; a brief is at most %d (8 KiB)", len(brief), MaxBriefBytes)
	}
	if len(documents) == 0 && strings.TrimSpace(brief) == "" {
		return ErrNothingToBuild
	}
	return nil
}

// ErrNothingToBuild is CheckBrief's answer for a build given neither
// documents nor a brief.
var ErrNothingToBuild = errors.New("a knowledge build needs documents, a brief, or both")

// Build makes or extends the pack.
func Build(ctx context.Context, d dockerx.Client, o Options) (*Result, error) {
	logw := o.Stderr
	if logw == nil {
		logw = io.Discard
	}
	res := &Result{}
	o.Brief = strings.TrimSpace(o.Brief)
	inputs := append([]string{}, o.Documents...)
	for _, s := range o.Sources {
		inputs = append(inputs, s.Shown())
	}
	if err := CheckBrief(inputs, o.Brief); err != nil {
		return nil, engine.Classify(engine.ExitUsage, err)
	}
	var current *knowledge.Pack
	if _, err := os.Stat(filepath.Join(o.PackDir, knowledge.ManifestFile)); err == nil {
		if current, err = knowledge.Load(o.PackDir); err != nil {
			return nil, engine.Classify(engine.ExitVerify, err)
		}
	} else {
		if err := knowledge.ValidName(o.Name); err != nil {
			return nil, engine.Classify(engine.ExitUsage, err)
		}
		if entries, err := os.ReadDir(o.PackDir); err == nil && len(entries) > 0 {
			return nil, engine.Classify(engine.ExitUsage, fmt.Errorf("%s exists and is not a knowledge pack; name a new directory or an existing pack", o.PackDir))
		}
	}
	name, held := o.Name, 0
	if current != nil {
		name, held = current.Manifest.Name, heldFiles(o.PackDir)
	}

	// The work directory is under the runner home, not the process's
	// temporary directory: the decode container binds from it, and the
	// daemon sees the runner home wherever the runner runs — a sandbox
	// host's runner is in a container whose /tmp the daemon cannot see.
	workRoot := filepath.Join(o.Home, "work")
	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		return nil, engine.Classify(engine.ExitCLI, err)
	}
	// A build killed before it could delete its work directory leaves the
	// documents and the pages in the clear there: the directories of builds
	// that are gone go first.
	engine.SweepWorkDirs(workRoot, workDirPrefix, workDirGrace, logw)
	work, err := os.MkdirTemp(workRoot, workDirPrefix)
	if err != nil {
		return nil, engine.Classify(engine.ExitCLI, err)
	}
	unlock, err := engine.HoldWorkDir(work)
	if err != nil {
		_ = removeWork(work, true)
		return nil, engine.Classify(engine.ExitCLI, err)
	}
	// It holds the documents' copies, their decoded text and the pages in
	// the clear: a delete that fails even after removal's retry (Windows)
	// is named, never passed over.
	defer func() {
		unlock()
		if err := removeWork(work, true); err != nil {
			var pe *fs.PathError
			if errors.As(err, &pe) {
				err = pe.Err // the path is named already
			}
			_, _ = fmt.Fprintf(logw, "warning: could not delete %s (%v): it holds the documents and the pages in the clear; delete it by hand\n", work, err)
		}
	}()
	docsDir, decodedDir, inputsDir, applyDir := filepath.Join(work, "docs"), filepath.Join(work, "decoded"), filepath.Join(work, "inputs"), filepath.Join(work, "apply")
	for _, dir := range []string{docsDir, decodedDir, inputsDir, applyDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, engine.Classify(engine.ExitCLI, err)
		}
	}
	limit := o.MaxBytes
	if limit <= 0 {
		limit = knowledge.MaxBytes
	}
	given, staged, err := stageDocuments(o.Documents, docsDir, limit)
	if err != nil {
		return nil, engine.Classify(engine.ExitUsage, err)
	}

	runnerTag := o.Policy.RunnerImageTag(runnerimage.ContentVersion())
	ctxDir := filepath.Join(o.Home, "image")
	if err := gateway.EnsureInstalled(ctx, d, o.Policy, runnerTag, ctxDir, logw, true); err != nil {
		return nil, engine.Classify(engine.ExitGateway, err)
	}
	img, err := decode.Ensure(ctx, d, runnerTag, o.Policy, ctxDir, logw)
	if err != nil {
		return nil, engine.Classify(engine.ExitGateway, err)
	}
	// The sources are fetched next, each by the step a run's own takes,
	// into the documents beside the files given, within the pack's cap.
	var repoIDs []string
	if len(o.Sources) > 0 {
		fetcher, err := engine.BuildSourceFetcher(ctx, d, runnerTag, img.Tag, o.Policy.Docker.Limits, o.RunID, filepath.Join(work, "sources"), filepath.Join(o.OutDir, "receipts"), logw)
		if err != nil {
			return nil, err
		}
		if res.Sources, repoIDs, err = fetchSources(ctx, o, fetcher, docsDir, stageState{held: held, given: given, staged: staged, limit: limit}); err != nil {
			return nil, err
		}
	}
	brief := ""
	if o.Brief != "" {
		if brief, err = stageBrief(o.Brief, o.PackDir, current, given, docsDir); err != nil {
			return nil, engine.Classify(engine.ExitCLI, err)
		}
	}
	// Every document is checked by ClamAV before it is decoded, and a
	// finding refuses the build.
	img.Signatures = ensureSignatures(ctx, o.Home, o.Policy.Images.ClamAVSignaturesRef(), logw)
	// A pack keeps every document as given, an archive's members too, so
	// the decode copies out each member it read. A repository is held to
	// the source rule, as a run holds one: its own file cap, and only its
	// executable and binary risky files sent to the malware check.
	dec, err := decode.RunWith(ctx, d, img, docsDir, decodedDir, o.Policy.Docker.Limits.WithDefaults(), decode.Options{KeepMembers: true, Sources: repoIDs}, logw)
	if err != nil {
		return nil, engine.Classify(engine.ExitGateway, err)
	}
	// The risky documents are looked up on Hybrid Analysis by hash, and a
	// malicious verdict refuses the build too.
	lookup, err := hybridClient(o.Policy)
	if err != nil {
		return nil, engine.Classify(engine.ExitPolicy, fmt.Errorf("the Hybrid Analysis key: %w", err))
	}
	dec.LookUp(ctx, lookup)
	if dec.Refused() {
		return nil, engine.Classify(engine.ExitPolicy, fmt.Errorf("the build was refused before the agent started: %s", dec.Refusal()))
	}
	res.Decoded = dec

	docs, inputs, err := dec.StageWith(given, inputsDir, decode.StageOptions{Members: true, Originals: true, Named: plainPath})
	if err != nil {
		return nil, engine.Classify(engine.ExitUsage, err)
	}
	// The pack keeps an archive's members, not the archive, so what it
	// keeps is held to the pack's cap again, before anything runs.
	if err := keptWithin(dec, docs, limit); err != nil {
		return nil, engine.Classify(engine.ExitUsage, err)
	}
	if len(o.Sources) > 0 {
		if err := keptFilesWithin(held, docs); err != nil {
			return nil, engine.Classify(engine.ExitUsage, err)
		}
	}
	res.Skipped = decode.Skipped(docs)
	var readable []decode.Document
	for _, doc := range docs {
		if doc.Read != "" {
			readable = append(readable, doc)
			res.Documents = append(res.Documents, doc.Name)
		}
	}
	docs = readable
	if len(docs) == 0 {
		return res, engine.Classify(engine.ExitUsage, fmt.Errorf("no document could be read: %s", strings.Join(res.Skipped, ", ")))
	}

	var attached []engine.AttachedPack
	if current != nil {
		attached = []engine.AttachedPack{engine.AttachPack(current)}
	}
	// The web tools for this build alone: a build that does not search the
	// web runs the Creator without them, so its plan grants none.
	creator := localrun.KnowledgeCreator()
	switch {
	case o.Web == nil:
		creator = creator.WithoutWebTools()
	case o.Hosted && !o.Render:
		// A sandbox host renders only a build it dispatched as a browser
		// job, whose slots count the renderer beside the build.
		creator = creator.WithoutRender()
	}
	env, runErr := localrun.Run{
		Builtin: creator, Home: o.Home, Policy: o.Policy, PolicySHA: o.PolicySHA,
		PolicyFile: o.PolicyFile, Build: o.Build, Task: strings.NewReader(task(name, current, docs, brief, o.Web != nil, o.Now) + sourcesTask(res.Sources)),
		Inputs: inputs, Knowledge: attached, Decoded: dec, Enforced: sourceLines(res.Sources, dec), OutDir: o.OutDir, Budgets: o.Budgets,
		RunID: o.RunID, Stderr: logw, OnUsage: o.OnUsage, Web: o.Web, Hosted: o.Hosted, HostedRender: o.Hosted && o.Render, Credits: o.Credits,
	}.Execute(ctx, d)
	res.Envelope = env

	// Whatever the run wrote is applied, even when it stopped early: each
	// page is checked on its own, and a pack that took some documents'
	// pages is a valid pack a further build continues.
	reports := filepath.Join(o.OutDir, "reports")
	n, err := collect(reports, dec, docs, brief, applyDir, runErr)
	if err != nil {
		return res, engine.Classify(engine.ExitCLI, err)
	}
	if n == 0 {
		if runErr != nil {
			return res, runErr
		}
		// No page and a note that says why, over a pack that has pages: the
		// Creator found nothing new. Without the note nothing tells that
		// from a run that broke, and a new pack with no page is no pack.
		if current != nil {
			res.NothingNew = nothingNewNote(reports)
		}
		if res.NothingNew == "" {
			return res, engine.Classify(engine.ExitHarness, errors.New("the Knowledge Creator wrote no page"))
		}
		if err := dropHeldSources(applyDir, o.PackDir); err != nil {
			return res, engine.Classify(engine.ExitCLI, err)
		}
	}
	applied, err := knowledge.Apply(o.PackDir, applyDir, knowledge.ApplyOptions{
		Name: name, Now: o.Now, Creator: knowledge.Creator{CLI: o.Build, Model: o.Policy.Model.Name}, MaxBytes: limit,
		WholeDeletes: res.NothingNew != "",
	})
	if err != nil {
		if errors.Is(err, knowledge.ErrDeleteKept) {
			// It said nothing was new and asked for removals the pack
			// cannot take: its account of the pack is not one to go by.
			res.NothingNew = ""
			return res, engine.Classify(engine.ExitHarness, fmt.Errorf("the Knowledge Creator wrote no page: %w", err))
		}
		if errors.Is(err, knowledge.ErrTooLarge) {
			return res, engine.Classify(engine.ExitBudget, err)
		}
		return res, engine.Classify(engine.ExitCLI, err)
	}
	res.Applied = applied
	res.RunErr = runErr
	return res, nil
}

// stageDocuments copies the documents under dst by names a citation can
// carry — letters, digits, '.', '-' and '_', anything else a '-' — so
// "Q3 report.pdf" is cited as doc:Q3-report.pdf; a directory keeps its
// layout below its own name. Two documents of one name are refused. It
// answers the documents by name and the bytes they come to.
func stageDocuments(paths []string, dst string, limit int64) (map[string]string, int64, error) {
	out := map[string]string{}
	// The documents together are held to the pack's cap before anything
	// runs: they are kept in the pack beside its pages.
	var total int64
	tooLarge := func(p string, size int64) error {
		if total += size; size > limit || total > limit {
			return fmt.Errorf("document %s brings the documents to %d bytes; a knowledge pack, its documents included, is at most %s", p, total, knowledge.FormatCap(limit))
		}
		return nil
	}
	add := func(rel, from string) error {
		if rel == decode.DocumentsFile {
			return fmt.Errorf("%s: a document may not be named %s, the Creator's own list; rename it", from, decode.DocumentsFile)
		}
		if prev, dup := out[rel]; dup {
			return fmt.Errorf("%s and %s would both be the document %s; rename one", prev, from, rel)
		}
		out[rel] = from
		return nil
	}
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, 0, err
		}
		fi, err := os.Stat(abs)
		if err != nil {
			return nil, 0, fmt.Errorf("document %s: %w", p, err)
		}
		base := safeName(filepath.Base(abs))
		if !fi.IsDir() {
			if err := tooLarge(p, fi.Size()); err != nil {
				return nil, 0, err
			}
		}
		if !fi.IsDir() {
			if err := add(base, p); err != nil {
				return nil, 0, err
			}
			if err := copyFile(abs, filepath.Join(dst, base)); err != nil {
				return nil, 0, err
			}
			continue
		}
		err = filepath.WalkDir(abs, func(q string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			if !e.Type().IsRegular() {
				return nil // a link is not a document
			}
			if info, err := e.Info(); err == nil {
				if err := tooLarge(q, info.Size()); err != nil {
					return err
				}
			}
			r, _ := filepath.Rel(abs, q)
			parts := strings.Split(filepath.ToSlash(r), "/")
			for i := range parts {
				parts[i] = safeName(parts[i])
			}
			rel := base + "/" + strings.Join(parts, "/")
			if err := add(rel, q); err != nil {
				return err
			}
			return copyFile(q, filepath.Join(dst, filepath.FromSlash(rel)))
		})
		if err != nil {
			return nil, 0, err
		}
	}
	if len(out) == 0 && len(paths) > 0 {
		return nil, 0, fmt.Errorf("no document was found in %s", strings.Join(paths, ", "))
	}
	return out, total, nil
}

// stageBrief writes the brief into dst as a text document and adds it to
// given, under brief.md, or brief-N.md when that name is a given document's
// or a source the pack keeps already: an earlier brief stays what its
// citations cite. It answers the name.
func stageBrief(brief, packDir string, current *knowledge.Pack, given map[string]string, dst string) (string, error) {
	used := map[string]bool{}
	for g := range given {
		used[strings.ToLower(g)] = true
	}
	name := briefName
	for n := 2; ; n++ {
		// A case-insensitive file system would make Brief.md and brief.md
		// one file in the stage.
		taken := used[strings.ToLower(name)]
		if !taken && current != nil {
			_, err := os.Lstat(filepath.Join(packDir, knowledge.SourcesDir, name))
			taken = err == nil
		}
		if !taken {
			break
		}
		name = fmt.Sprintf("%s-%d.md", briefStem, n)
	}
	if err := writeOut(filepath.Join(dst, name), []byte(brief+"\n")); err != nil {
		return "", err
	}
	given[name] = "the brief"
	return name, nil
}

// plainPath says whether every segment of a path is a plain name, one
// safeName leaves as it is: what a citation can carry.
func plainPath(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || safeName(seg) != seg {
			return false
		}
	}
	return true
}

// keptWithin holds what the pack will keep of the documents read, each as
// given, to the pack's cap.
func keptWithin(dec *decode.Result, docs []decode.Document, limit int64) error {
	var total int64
	for _, d := range docs {
		if d.Read == "" {
			continue
		}
		if n, ok := dec.OriginalSize(d.Name); ok {
			total += n
		}
		if total > limit {
			return fmt.Errorf("document %s brings the documents kept to more than %s, a knowledge pack's cap, its documents included", d.Name, knowledge.FormatCap(limit))
		}
	}
	return nil
}

func safeName(s string) string {
	b := []rune(s)
	for i, r := range b {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
		default:
			b[i] = '-'
		}
	}
	out := strings.Trim(string(b), ".")
	if out == "" {
		out = "document"
	}
	return out
}

// task is the Creator's task: the pack, the date, the documents, which of
// them is the brief, and whether this build may search the web.
func task(name string, current *knowledge.Pack, docs []decode.Document, brief string, web bool, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Knowledge pack: %s. ", name)
	if current != nil {
		fmt.Fprintf(&b, "It exists, with %s: read its index with knowledge_list before you write, and extend it. ", knowledge.CountPages(current.Manifest.Pages))
	} else {
		b.WriteString("It is new: this run makes its first pages. ")
	}
	fmt.Fprintf(&b, "Today is %s.\n\nIngest these %d documents (documents.json names the file to read for each):\n", now.UTC().Format("2006-01-02"), len(docs))
	for _, d := range docs {
		fmt.Fprintf(&b, "- %s\n", d.Name)
	}
	if brief != "" {
		fmt.Fprintf(&b, "\n%s is the brief: what the person wants this pack to cover, and for whom. Read it first and build the pack it asks for.", brief)
		if len(docs) == 1 {
			b.WriteString(" It is the only document: research what it asks for")
			if web {
				b.WriteString(" with web_search and web_read, and from your own knowledge where the web does not settle a point.")
			} else {
				b.WriteString(" from your own knowledge.")
			}
		}
		b.WriteString("\n")
	}
	if web {
		b.WriteString("\nThis build may search the web (web_search, then web_read on a result's address). Search only for what the documents and the pack as it stands do not already hold.\n")
	} else {
		b.WriteString("\nThis build has no web tools.\n")
	}
	return b.String()
}

// partly is the log's sentence of a stopped build: what it was given (docs,
// of which the one named brief is the brief) may be compiled only in part,
// and giving it again continues.
func partly(docs []decode.Document, brief string) string {
	documents := slices.ContainsFunc(docs, func(d decode.Document) bool { return d.Name != brief })
	switch {
	case brief == "":
		return "these documents may be only partly compiled, and a further add with them continues."
	case documents:
		return "these documents and the brief may be only partly compiled, and a further add with both continues."
	default:
		return "the brief may be only partly covered, and a further add with the same brief continues."
	}
}

// collect gathers what the Creator wrote under reports/ and the documents
// it read into applyDir with a changes.json: the pages it wrote, the page
// removals and the note its own changes.json asked for, and every document
// it read with its decoded text under sources/. Everything under reports/
// was written by the run, so it is read through an os.Root, regular files
// only, within the pack's cap. It returns how many of the pages the run
// wrote it kept: a page it also deleted is not counted.
func collect(reports string, dec *decode.Result, docs []decode.Document, brief, applyDir string, runErr error) (int, error) {
	ch := knowledge.Changes{Schema: knowledge.ChangesSchema}
	pages := 0
	if _, err := os.Lstat(reports); err == nil {
		root, err := os.OpenRoot(reports)
		if err != nil {
			return 0, err
		}
		defer func() { _ = root.Close() }()
		// The model removes pages and nothing else: sources/ is the
		// build's, and holds the documents as given. A page it wrote and
		// then deleted in the same run is deleted, not written, and a
		// delete it named twice is one: the apply step refuses a list
		// that names a path twice.
		deleted := map[string]bool{}
		if own, ok := ownChanges(root); ok {
			for _, rel := range own.Delete {
				if strings.HasPrefix(rel, knowledge.WikiDir+"/") && !deleted[rel] {
					deleted[rel] = true
					ch.Delete = append(ch.Delete, rel)
				}
			}
			ch.Summary = own.Summary
		}
		written, err := collectPages(root, deleted, applyDir)
		if err != nil {
			return 0, err
		}
		pages, ch.Write = len(written), written
	}
	if runErr != nil {
		// The log says so: what the run was given may be only partly in
		// the pages.
		ch.Summary = strings.TrimSpace("The Creator run stopped before it finished (" + runErr.Error() + "); " + partly(docs, brief) + " " + ch.Summary)
	}
	for _, doc := range docs {
		ch.Documents = append(ch.Documents, doc.Name)
		src := knowledge.SourcesDir + "/" + doc.Name
		ch.Write = append(ch.Write, src)
		if err := dec.CopyOriginal(doc.Name, filepath.Join(applyDir, filepath.FromSlash(src))); err != nil {
			return 0, err
		}
		if doc.DecodedBy != "" {
			ch.Write = append(ch.Write, src+".txt")
			if err := dec.CopyText(doc.Name, filepath.Join(applyDir, filepath.FromSlash(src+".txt"))); err != nil {
				return 0, err
			}
		}
	}
	sort.Strings(ch.Write)
	raw, err := json.MarshalIndent(ch, "", "  ")
	if err != nil {
		return 0, err
	}
	return pages, writeOut(filepath.Join(applyDir, knowledge.ChangesFile), raw)
}

// collectPages copies the pages under the reports' wiki/ into applyDir, all
// but those in deleted, and answers them. A link in the reports is never
// followed: a linked wiki/ is an error, since there is no tree to take the
// pages from; a linked page is skipped, as if the Creator had not written it.
func collectPages(root *os.Root, deleted map[string]bool, applyDir string) ([]string, error) {
	if _, err := root.Lstat(knowledge.WikiDir); err != nil {
		return nil, nil //nolint:nilerr // the run wrote no page
	}
	if err := plainpath.Dir(root, knowledge.WikiDir); err != nil {
		return nil, fmt.Errorf("the Creator's reports: %w", err)
	}
	var pages []string
	err := fs.WalkDir(root.FS(), knowledge.WikiDir, func(rel string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !e.Type().IsRegular() || !strings.HasSuffix(rel, ".md") {
			return err
		}
		if b := path.Base(rel); b == knowledge.IndexFile || rel == knowledge.WikiDir+"/"+knowledge.LogFile {
			return nil // the apply step writes these
		}
		if deleted[rel] {
			return nil // the Creator deleted it after writing it
		}
		fi, err := plainpath.File(root, rel)
		if err != nil {
			return nil //nolint:nilerr // a link on the way: skipped, never followed
		}
		if fi.Size() > knowledge.MaxBytes {
			return fmt.Errorf("the Creator wrote %s past the pack's cap", rel)
		}
		body, err := fs.ReadFile(root.FS(), rel)
		if err != nil {
			return err
		}
		if len(body) > knowledge.MaxBytes {
			return fmt.Errorf("the Creator wrote %s past %s, more than a page can be", rel, knowledge.FormatCap(knowledge.MaxBytes))
		}
		pages = append(pages, rel)
		return writeOut(filepath.Join(applyDir, filepath.FromSlash(rel)), body)
	})
	return pages, err
}

// nothingNewNote is the note of a run that wrote no page, from the
// changes.json it left: its summary as one line, bounded. Empty when it left
// none, or when it asked for a removal that is not a page's: only a run that
// read the pack and says so found nothing new.
func nothingNewNote(reports string) string {
	root, err := os.OpenRoot(reports)
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }()
	own, ok := ownChanges(root)
	if !ok || slices.ContainsFunc(own.Delete, func(rel string) bool { return !strings.HasPrefix(rel, knowledge.WikiDir+"/") }) {
		return ""
	}
	note := strings.Join(strings.FieldsFunc(own.Summary, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }), " ")
	if r := []rune(note); len(r) > maxNote {
		note = string(r[:maxNote]) + "…"
	}
	return note
}

// maxNote bounds the Creator's note as the clients show it, in characters.
const maxNote = 500

// dropHeldSources takes out of the changes.json in applyDir the documents
// the pack at packDir holds already, byte for byte: they are not written.
func dropHeldSources(applyDir, packDir string) error {
	p := filepath.Join(applyDir, knowledge.ChangesFile)
	raw, err := os.ReadFile(p) //nolint:gosec // the apply step's input, which this build wrote
	if err != nil {
		return err
	}
	var ch knowledge.Changes
	if err := json.Unmarshal(raw, &ch); err != nil {
		return err
	}
	ch.Write = slices.DeleteFunc(ch.Write, func(rel string) bool {
		given, err := os.ReadFile(filepath.Join(applyDir, filepath.FromSlash(rel))) //nolint:gosec // a document this build staged
		if err != nil {
			return false
		}
		held, err := os.ReadFile(filepath.Join(packDir, filepath.FromSlash(rel))) //nolint:gosec // the loaded pack's own copy
		return err == nil && bytes.Equal(given, held)
	})
	if raw, err = json.MarshalIndent(ch, "", "  "); err != nil {
		return err
	}
	return writeOut(p, raw)
}

// ownChanges reads the changes.json the Creator wrote, if it wrote one as
// a plain file within the pack's bound; a link is not read.
func ownChanges(root *os.Root) (knowledge.Changes, bool) {
	var own knowledge.Changes
	if _, err := plainpath.File(root, knowledge.ChangesFile); err != nil {
		return own, false
	}
	raw, err := fs.ReadFile(root.FS(), knowledge.ChangesFile)
	if err != nil || len(raw) > 1<<20 {
		return own, false
	}
	return own, json.Unmarshal(raw, &own) == nil
}

// removeWork is removal.Remove, a variable so a test can hold the
// directory the way Docker Desktop can.
var removeWork = removal.Remove

// workDirPrefix names a build's work directory under the runner home, and
// workDirGrace is how old a work directory with no lock is before the sweep
// takes it for a dead build's.
const (
	workDirPrefix = "knowledge-build-"
	workDirGrace  = time.Hour
)

func writeOut(dst string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644) //nolint:gosec // a page of the pack, or the apply step's input
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src) //nolint:gosec // a document or a file this build made
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644) //nolint:gosec // a document or a page of the pack
}
