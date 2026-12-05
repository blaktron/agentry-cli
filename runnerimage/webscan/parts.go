package webscan

import (
	"context"
	"strings"
	"unicode/utf8"
)

// MaxParts is the most parts ScanInParts sends one text in: 1 MiB at
// MaxText a part, the most a job's read may be scanned in.
const MaxParts = 16

// MaxPartsText is the longest text ScanInParts takes.
const MaxPartsText = MaxParts * MaxText

// PartsAtOnce is how many of a text's parts are asked at once.
const PartsAtOnce = 4

// PartScanner scans one part of a longer text, numbered from 1.
type PartScanner interface {
	Scanner
	ScanPart(ctx context.Context, source Source, text string, n int) Result
}

// ScanInParts scans text with s. A text longer than one scan is cut into
// parts of at most MaxText, at line ends where it can be and never inside a
// character, and each part is scanned, PartsAtOnce at a time; the text
// passes only when every part passed. Once a part does not pass, the parts
// not yet asked are not asked. A scanner that does not take parts scans the
// text whole, and a text past MaxPartsText is not scanned.
func ScanInParts(ctx context.Context, s Scanner, source Source, text string) Result {
	ps, ok := s.(PartScanner)
	if !ok || len(text) <= MaxText {
		return s.Scan(ctx, source, text)
	}
	if len(text) > MaxPartsText {
		return Result{Verdict: NotScanned, Failure: FailureTooLarge}
	}
	parts := SplitParts(text, MaxText)
	if len(parts) > MaxParts {
		return Result{Verdict: NotScanned, Failure: FailureTooLarge}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]Result, len(parts))
	asked := make([]bool, len(parts))
	for start := 0; start < len(parts); start += PartsAtOnce {
		end := min(start+PartsAtOnce, len(parts))
		done := make(chan struct{}, end-start)
		for i := start; i < end; i++ {
			asked[i] = true
			go func(i int) {
				results[i] = ps.ScanPart(ctx, source, parts[i], i+1)
				done <- struct{}{}
			}(i)
		}
		for range end - start {
			<-done
		}
		stop := false
		for i := start; i < end; i++ {
			stop = stop || !results[i].Passed()
		}
		if stop {
			break
		}
	}
	return mergeParts(results, asked)
}

// mergeParts is the result of a text from its parts': withheld when any
// part was, else not scanned when any part was not (with the first such
// part's failure), else passed; the highest score, every flagged question
// and every part's cost.
func mergeParts(parts []Result, asked []bool) Result {
	var all Result
	flagged := map[string]bool{}
	var notScanned *Result
	withheld := false
	for i := range parts {
		if !asked[i] {
			continue
		}
		r := parts[i]
		all.Requests += r.Requests
		all.InputTokens += r.InputTokens
		all.Score = max(all.Score, r.Score)
		all.Model = cmpOr(all.Model, r.Model)
		all.QuestionSet = cmpOr(all.QuestionSet, r.QuestionSet)
		for _, f := range r.Flagged {
			flagged[f] = true
		}
		switch r.Verdict {
		case Withheld:
			withheld = true
		case Pass:
		default:
			if notScanned == nil {
				notScanned = &parts[i]
			}
		}
	}
	for f := range flagged {
		all.Flagged = append(all.Flagged, f)
	}
	all.Flagged = sortedCopy(all.Flagged)
	switch {
	case withheld:
		all.Verdict = Withheld
	case notScanned != nil:
		all.Verdict, all.Failure, all.Status = NotScanned, notScanned.Failure, notScanned.Status
		if all.Failure == "" {
			all.Failure = FailureUnavailable
		}
	default:
		all.Verdict = Pass
	}
	return all
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// SplitParts cuts text into parts of at most n bytes, each ending at a line
// end where one falls in its second half, else at a character boundary.
func SplitParts(text string, n int) []string {
	var parts []string
	for len(text) > n {
		cut := n
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		if nl := strings.LastIndexByte(text[:cut], '\n'); nl >= n/2 {
			cut = nl + 1
		}
		parts = append(parts, text[:cut])
		text = text[cut:]
	}
	return append(parts, text)
}
