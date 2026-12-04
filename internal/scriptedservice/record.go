package scriptedservice

import (
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Entry is what the service keeps of one request. It never holds a header,
// a key or any of the conversation: only enough to show which script
// answered which turn.
type Entry struct {
	Time time.Time `json:"time"`
	// Outcome is scripted, forwarded, models or refused.
	Outcome string `json:"outcome"`
	// Script is the script the request named, when it named one.
	Script string `json:"script,omitempty"`
	// Turn is the turn the script answered, from 0.
	Turn int `json:"turn"`
	// API is the wire API the request used.
	API string `json:"api,omitempty"`
	// Model is the model the request named.
	Model string `json:"model,omitempty"`
	// Tools are the names of the tools the request offered.
	Tools      []string `json:"tools,omitempty"`
	Status     int      `json:"status"`
	DurationMs int64    `json:"durationMs"`
}

// record is a ring of the most recent entries.
type record struct {
	mu      sync.Mutex
	entries []Entry
	next    int
	full    bool
}

func newRecord(size int) *record { return &record{entries: make([]Entry, size)} }

func (r *record) add(e Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[r.next] = e
	r.next = (r.next + 1) % len(r.entries)
	if r.next == 0 {
		r.full = true
	}
}

// list is the kept entries, oldest first.
func (r *record) list() []Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		return slices.Clone(r.entries[:r.next])
	}
	return append(slices.Clone(r.entries[r.next:]), r.entries[:r.next]...)
}

// Record is the service's record of recent requests, oldest first.
func (s *Service) Record() []Entry { return s.rec.list() }

// RecordHandler serves the record, for a listener of its own that only the
// host reaches. GET /requests lists the entries (?script=<name> keeps one
// script's), and GET /healthz names the scripts loaded.
func (s *Service) RecordHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /requests", func(w http.ResponseWriter, r *http.Request) {
		entries := s.Record()
		if name := r.URL.Query().Get("script"); name != "" {
			entries = slices.DeleteFunc(entries, func(e Entry) bool { return e.Script != name })
		}
		if entries == nil {
			entries = []Entry{}
		}
		writeJSON(w, entries)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		names := make([]string, 0, len(s.cfg.Scripts))
		for n := range s.cfg.Scripts {
			names = append(names, n)
		}
		slices.Sort(names)
		writeJSON(w, map[string]any{"scripts": names, "upstream": s.cfg.Upstream != nil})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
