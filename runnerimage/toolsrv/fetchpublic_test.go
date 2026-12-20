package toolsrv

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/webscan"
)

// publicFetchServer is a tools server with a person's fetch granted
// (public addresses, the hosts the test names, reviewed or not), the web
// state's address rule and name resolution standing in for the network.
func publicFetchServer(t *testing.T, sc webscan.Scanner, hosts map[string]*httptest.Server, list []string, review bool) (*server, *Spec) {
	t.Helper()
	s, spec := webServer(t, sc, hosts)
	spec.Web.Enabled = false
	spec.Fetch = Fetch{Enabled: true, Public: true, Hosts: list, Review: review}
	spec.Web.Scan = WebScanJev
	s.spec = spec
	return s, spec
}

func fetchURL(t *testing.T, s *server, url string, extra map[string]any) (string, bool) {
	t.Helper()
	args := map[string]any{"url": url}
	for k, v := range extra {
		args[k] = v
	}
	return s.toolFetch(rawArgs(t, args))
}

// TestPersistentFetchDialsOnlyPublicAddresses: an address that is not
// public is refused before any connection, at the connection, and at every
// redirect hop, and nothing is scanned or fetched.
func TestPersistentFetchDialsOnlyPublicAddresses(t *testing.T) {
	hit := atomic.Int32{}
	internal := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Add(1) }))
	defer internal.Close()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-metadata":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case "/to-private":
			http.Redirect(w, r, "http://192.168.1.1/", http.StatusFound)
		case "/to-port":
			http.Redirect(w, r, "http://site.test:8080/", http.StatusFound)
		}
	}))
	defer site.Close()
	for _, review := range []bool{true, false} {
		sc := &fakeScanner{verdict: passAll}
		s, _ := publicFetchServer(t, sc, map[string]*httptest.Server{"site.test": site}, nil, review)
		for _, target := range []string{
			"http://127.0.0.1/", "http://localhost/admin", "http://10.1.2.3/", "http://192.168.1.1/", "http://100.64.0.1/",
			"http://169.254.169.254/latest/meta-data/", "http://[::1]/", "http://[fd00:ec2::254]/", "http://0.0.0.0/",
			"https://example.com:22/", "https://example.com:8443/", "ftp://example.com/", "file:///etc/passwd", "http://user:pass@example.com/",
			internal.URL + "/", "http://site.test/to-metadata", "http://site.test/to-private", "http://site.test/to-port",
		} {
			text, isErr := fetchURL(t, s, target, nil)
			if !isErr {
				t.Errorf("review %v: %s: want a refusal, got %q", review, target, text)
			}
		}
		if hit.Load() != 0 {
			t.Fatal("a request reached the server the rule refuses")
		}
		if len(sc.calls()) != 0 {
			t.Fatalf("scanned %d texts of refused requests", len(sc.calls()))
		}
	}
	// A name that resolves to an address the rule refuses is refused where
	// the connection is made.
	sc := &fakeScanner{verdict: passAll}
	s, _ := publicFetchServer(t, sc, nil, nil, true)
	s.webState.mapAddr = func(string) string { return strings.TrimPrefix(internal.URL, "http://") }
	s.webState.allow = func(ap netip.AddrPort) error { return publicAddrPort(ap) }
	if text, isErr := fetchURL(t, s, "http://rebind.test/", nil); !isErr || hit.Load() != 0 {
		t.Fatalf("a name that resolves to loopback: %v %q (hits %d)", isErr, text, hit.Load())
	}
}

// TestPersistentFetchSendsNoCredentialAndKeepsToAList: no cookie or
// credential header, no auth, no saveTo while AI Review reads; a site list
// admits exact hosts and "*." suffixes, on the request and every redirect.
func TestPersistentFetchSendsNoCredentialAndKeepsToAList(t *testing.T) {
	var gotAuth atomic.Value
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization") + r.Header.Get("Cookie"))
		if r.URL.Path == "/away" {
			http.Redirect(w, r, "http://other.test/x", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer site.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("other")) }))
	defer other.Close()
	sc := &fakeScanner{verdict: passAll}
	s, _ := publicFetchServer(t, sc, map[string]*httptest.Server{"api.site.test": site, "other.test": other}, []string{"*.site.test"}, true)

	text, isErr := fetchURL(t, s, "http://api.site.test/data", nil)
	if isErr || !strings.Contains(text, `{"ok":true}`) || !strings.HasPrefix(text, "HTTP 200") {
		t.Fatalf("a listed host: %v %q", isErr, text)
	}
	if v, _ := gotAuth.Load().(string); v != "" {
		t.Fatalf("a credential reached the host: %q", v)
	}
	for _, c := range []struct {
		name  string
		url   string
		extra map[string]any
		want  string
	}{
		{"a host off the list", "http://other.test/", nil, "not in the egress allowlist"},
		{"the bare name a suffix does not admit", "http://site.test/", nil, "not in the egress allowlist"},
		{"a redirect off the list", "http://api.site.test/away", nil, "off the list"},
		{"an authorization header", "http://api.site.test/data", map[string]any{"headers": map[string]string{"Authorization": "Bearer x"}}, "refused"},
		{"a cookie header", "http://api.site.test/data", map[string]any{"headers": map[string]string{"Cookie": "a=b"}}, "refused"},
		{"an auth", "http://api.site.test/data", map[string]any{"auth": map[string]any{"env": "TOKEN"}}, "no credential"},
		{"saveTo", "http://api.site.test/data", map[string]any{"saveTo": "/scratch/x"}, "saveTo is not available"},
	} {
		text, isErr := fetchURL(t, s, c.url, c.extra)
		if !isErr || (c.want != "off the list" && !strings.Contains(text, c.want)) {
			t.Errorf("%s: %v %q", c.name, isErr, text)
		}
	}
}

// TestPersistentFetchResponsesAreReadByAIReview: a text response is read
// before the agent sees it and withheld when flagged; one AI Review cannot
// read (a binary, an oversize body, no scanner) never reaches the agent; and
// removing the review leaves every one of them readable, which is the
// bypass alone.
func TestPersistentFetchResponsesAreReadByAIReview(t *testing.T) {
	big := strings.Repeat("line of text\n", 200000)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/text":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("hello from the host"))
		case "/png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG"))
		case "/big":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(big))
		}
	}))
	defer site.Close()
	hosts := map[string]*httptest.Server{"site.test": site}

	sc := &fakeScanner{verdict: passAll}
	s, spec := publicFetchServer(t, sc, hosts, nil, true)
	if text, isErr := fetchURL(t, s, "http://site.test/text", nil); isErr || !strings.Contains(text, "hello from the host") {
		t.Fatalf("a passed text: %v %q", isErr, text)
	}
	if got := sc.calls(); len(got) != 1 || got[0].source != webscan.SourcePage || !strings.Contains(got[0].text, "hello from the host") {
		t.Fatalf("scanned %+v", got)
	}
	if e := ledgerOf(t, spec); len(e) == 0 || e[len(e)-1].Tool != ToolFetch || e[len(e)-1].Verdict != webscan.Pass {
		t.Fatalf("the ledger: %+v", e)
	}
	for _, p := range []string{"/png", "/big"} {
		before := len(sc.calls())
		if text, isErr := fetchURL(t, s, "http://site.test"+p, nil); !isErr || !strings.Contains(text, "refused") || strings.Contains(text, "PNG") || strings.Contains(text, "line of text") {
			t.Errorf("%s: %v %q", p, isErr, text)
		}
		if len(sc.calls()) != before {
			t.Errorf("%s: a response AI Review could not read was scanned", p)
		}
	}

	// A flagged response is withheld, with its address and the reason.
	flagged := &fakeScanner{verdict: webscan.Result{Verdict: webscan.Withheld, Flagged: []string{"prompt_injection"}}}
	s, _ = publicFetchServer(t, flagged, hosts, nil, true)
	text, isErr := fetchURL(t, s, "http://site.test/text", nil)
	if isErr || strings.Contains(text, "hello from the host") || !strings.Contains(text, "withheld") || !strings.Contains(text, "http://site.test/text") {
		t.Fatalf("a flagged response: %v %q", isErr, text)
	}

	// No scanner: everything is withheld, never passed.
	s, _ = publicFetchServer(t, nil, hosts, nil, true)
	s.webState.scanner = nil
	text, _ = fetchURL(t, s, "http://site.test/text", nil)
	if strings.Contains(text, "hello from the host") || !strings.Contains(text, "withheld") {
		t.Fatalf("no scanner: %q", text)
	}

	// The bypass: no review is asked, and an image is given as fetch gives it.
	none := &fakeScanner{verdict: passAll}
	s, _ = publicFetchServer(t, none, hosts, nil, false)
	if text, isErr := fetchURL(t, s, "http://site.test/text", nil); isErr || !strings.Contains(text, "hello from the host") || len(none.calls()) != 0 {
		t.Fatalf("without review: %v %q (scanned %d)", isErr, text, len(none.calls()))
	}
}
