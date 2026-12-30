// Trust-layer tests: real DSSE envelopes signed by in-test ECDSA keys, a
// fake registry serving the well-known key set and attestation endpoints,
// and an isolated pin store — so every AttestationResult state is
// produced by the genuine verification path, not by stubbing outcomes.
// The signing side deliberately reuses pkg/attest's own PAE/payload
// encoding so these tests break if the formats ever drift.
package trust

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blaktron/agentry/pkg/attest"
	"github.com/blaktron/agentry/pkg/keyhandover"

	"github.com/blaktron/agentry-cli/pkg/configdir"
)

// isolatePins points the shared pin store at a per-test directory so no
// test touches (or is confused by) the developer's real ~/.config/agentry.
func isolatePins(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(configdir.EnvVar, dir)
	t.Setenv("HOME", t.TempDir()) // belt and braces: nothing should fall through
	return dir
}

// makeReadOnly strips write permission from dir (restored on cleanup so
// TempDir removal works) and skips the test where that means nothing.
func makeReadOnly(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("running as root: directory permissions do not refuse writes")
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

// signer is one in-test registry identity: an ECDSA P-256 key pair (the
// algorithm attest.VerifyEnvelope implements) plus its wire forms.
type signer struct {
	priv   *ecdsa.PrivateKey
	keyID  string
	pubPEM string
}

// newSigner generates a fresh signing identity.
func newSigner(t *testing.T) *signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return &signer{
		priv:   priv,
		keyID:  attest.KeyIDFor(&priv.PublicKey),
		pubPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
	}
}

// keySet renders the signer as a registry-advertised key set.
func (s *signer) keySet() KeySet {
	return KeySet{Keys: []SigningKey{{KeyID: s.keyID, Algorithm: "ecdsa-p256", PublicKey: s.pubPEM}}}
}

// envelope builds and signs a real DSSE envelope whose subject digest is
// digestHex (no "sha256:" prefix), exactly the way the registry does.
func (s *signer) envelope(t *testing.T, digestHex string) attest.DSSEEnvelope {
	t.Helper()
	stmt := attest.BuildStatement(
		"https://registry.test", "demo/agent", "1.2.3",
		"sha256:"+digestHex, "cafe1234", "github.com/demo/agent",
		attest.ScanRunRef{ID: "scan-1", RulesetVer: "rules-7", ReportDigest: "sha256:rep", JudgeModel: "judge-x"},
		4,
	)
	payload, err := json.Marshal(stmt)
	if err != nil {
		t.Fatal(err)
	}
	pae := attest.PAE(attest.PayloadType, payload)
	sum := sha256.Sum256(pae)
	sig, err := ecdsa.SignASN1(rand.Reader, s.priv, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return attest.DSSEEnvelope{
		PayloadType: attest.PayloadType,
		Payload:     base64.StdEncoding.EncodeToString(payload),
		Signatures:  []attest.DSSESignature{{KeyID: s.keyID, Sig: base64.StdEncoding.EncodeToString(sig)}},
	}
}

// signPayload signs payload as a DSSE envelope, the way envelope does for a
// statement of its own making.
func (s *signer) signPayload(t *testing.T, payload []byte) attest.DSSEEnvelope {
	t.Helper()
	sum := sha256.Sum256(attest.PAE(attest.PayloadType, payload))
	sig, err := ecdsa.SignASN1(rand.Reader, s.priv, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return attest.DSSEEnvelope{
		PayloadType: attest.PayloadType,
		Payload:     base64.StdEncoding.EncodeToString(payload),
		Signatures:  []attest.DSSESignature{{KeyID: s.keyID, Sig: base64.StdEncoding.EncodeToString(sig)}},
	}
}

// subjectlessPayload is a well-formed statement that names no subject.
const subjectlessPayload = `{"_type":"https://in-toto.io/Statement/v1","subject":[],"predicateType":"https://example.test/p","predicate":{}}`

// registryFixture is a fake registry: the well-known key document plus one
// attestation path, both mutable mid-test so rotation stories can be told.
type registryFixture struct {
	mu        chan struct{} // 1-slot mutex; keeps the fixture stdlib-simple
	keys      KeySet
	keyStatus int    // 0 = 200
	keyBody   string // non-empty overrides the marshaled key set
	envelope  *attest.DSSEEnvelope
	envStatus int // 0 = 200
	envBody   string
	authSeen  []string           // Authorization header values on /att requests
	handovers *keyhandover.Chain // served at the handovers path; nil is 404
	srv       *httptest.Server
}

// newRegistry serves keys and (optionally) an envelope at /att.
func newRegistry(t *testing.T, keys KeySet, env *attest.DSSEEnvelope) *registryFixture {
	t.Helper()
	f := &registryFixture{mu: make(chan struct{}, 1), keys: keys, envelope: env}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu <- struct{}{}
		defer func() { <-f.mu }()
		switch r.URL.Path {
		case "/.well-known/agentry/signing-keys.json":
			if f.keyStatus != 0 {
				w.WriteHeader(f.keyStatus)
				return
			}
			if f.keyBody != "" {
				_, _ = w.Write([]byte(f.keyBody))
				return
			}
			_ = json.NewEncoder(w).Encode(f.keys)
		case "/.well-known/agentry/signing-key-handovers.json":
			if f.handovers == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(f.handovers)
		case "/att":
			f.authSeen = append(f.authSeen, r.Header.Get("Authorization"))
			if f.envStatus != 0 {
				w.WriteHeader(f.envStatus)
				return
			}
			if f.envBody != "" {
				_, _ = w.Write([]byte(f.envBody))
				return
			}
			if f.envelope == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(f.envelope)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// set mutates fixture fields under the lock (the http handler races the
// test goroutine otherwise).
func (f *registryFixture) set(fn func(*registryFixture)) {
	f.mu <- struct{}{}
	defer func() { <-f.mu }()
	fn(f)
}

// auths snapshots the Authorization headers seen so far.
func (f *registryFixture) auths() []string {
	f.mu <- struct{}{}
	defer func() { <-f.mu }()
	return append([]string(nil), f.authSeen...)
}

const testDigestHex = "0011223344556677889900112233445566778899001122334455667788990011"

func TestFetchKeys(t *testing.T) {
	isolatePins(t)
	s := newSigner(t)

	t.Run("ok with nil client", func(t *testing.T) {
		reg := newRegistry(t, s.keySet(), nil)
		got, err := FetchKeys(context.Background(), nil, reg.srv.URL+"/") // trailing slash must not double up
		if err != nil {
			t.Fatalf("FetchKeys: %v", err)
		}
		if len(got.Keys) != 1 || got.Keys[0].KeyID != s.keyID || got.Keys[0].PublicKey != s.pubPEM {
			t.Fatalf("fetched set = %+v", got)
		}
	})
	t.Run("http error status", func(t *testing.T) {
		reg := newRegistry(t, s.keySet(), nil)
		reg.set(func(f *registryFixture) { f.keyStatus = http.StatusNotFound })
		_, err := FetchKeys(context.Background(), http.DefaultClient, reg.srv.URL)
		if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
			t.Fatalf("err = %v, want HTTP 404", err)
		}
	})
	t.Run("bad json", func(t *testing.T) {
		reg := newRegistry(t, s.keySet(), nil)
		reg.set(func(f *registryFixture) { f.keyBody = "{not json" })
		_, err := FetchKeys(context.Background(), http.DefaultClient, reg.srv.URL)
		if err == nil || !strings.Contains(err.Error(), "decode signing keys") {
			t.Fatalf("err = %v, want decode failure", err)
		}
	})
	t.Run("unreachable registry", func(t *testing.T) {
		_, err := FetchKeys(context.Background(), http.DefaultClient, "http://127.0.0.1:1")
		if err == nil || !strings.Contains(err.Error(), "fetch signing keys") {
			t.Fatalf("err = %v, want transport failure", err)
		}
	})
	t.Run("unbuildable request", func(t *testing.T) {
		if _, err := FetchKeys(context.Background(), http.DefaultClient, "http://bad host"); err == nil {
			t.Fatal("URL with a space must refuse")
		}
	})
}

func TestPinnedKeysPath(t *testing.T) {
	cfg := isolatePins(t)
	tests := []struct {
		url  string
		file string // the readable part of the name
	}{
		{"https://registry.example", "registry.example-"},
		{"http://registry.example:8443/", "registry.example_8443-"},
		{"https://reg.example/sub/path/", "reg.example_sub_path-"},
		{"reg.example", "reg.example-"}, // schemeless stays usable
		{"https://my-reg.example", "my-reg.example-"},
		{" https://reg.example/ ", "reg.example-"},
	}
	for _, tc := range tests {
		got, err := PinnedKeysPath(tc.url)
		if err != nil {
			t.Fatalf("PinnedKeysPath(%q): %v", tc.url, err)
		}
		if dir, name := filepath.Split(got); dir != filepath.Join(cfg, "keys")+string(filepath.Separator) ||
			!strings.HasPrefix(name, tc.file) || !strings.HasSuffix(name, ".yaml") || len(name) != len(tc.file)+len("0123456789abcdef.yaml") {
			t.Errorf("PinnedKeysPath(%q) = %q, want a name %q + 16 hex digits + .yaml in %s", tc.url, got, tc.file, cfg)
		}
	}

	// With no config-dir override and no HOME, the path cannot resolve.
	t.Setenv(configdir.EnvVar, "")
	t.Setenv("HOME", "")
	if _, err := PinnedKeysPath("https://x.test"); err == nil {
		t.Fatal("PinnedKeysPath with no HOME must error")
	}
}

// TestPinFilesTellRegistryAddressesApart: addresses the legacy name folded
// together (a scheme, "/" against "_", ":" against "_") each have a file of
// their own, while spellings of one address that differ only in the case of
// the scheme and host, or a trailing slash, share one.
func TestPinFilesTellRegistryAddressesApart(t *testing.T) {
	isolatePins(t)
	distinct := [][]string{
		{"https://a/x_y", "https://a/x/y"},
		{"http://h", "https://h"},
		{"https://h:8080", "https://h_8080"},
		{"https://h/Path", "https://h/path"},
		{"https://h", "h"},
		{"https://a/b", "https://a/b?c"},
	}
	for _, pair := range distinct {
		a, _ := PinnedKeysPath(pair[0])
		b, _ := PinnedKeysPath(pair[1])
		if a == b {
			t.Errorf("%q and %q share the pin file %s", pair[0], pair[1], a)
		}
	}
	// The first three pairs are the ones the legacy name folded together.
	for _, pair := range distinct[:3] {
		if legacyPinFileName(pair[0]) != legacyPinFileName(pair[1]) {
			t.Errorf("%q and %q no longer fold to one legacy name", pair[0], pair[1])
		}
	}
	same := [][]string{
		{"https://Reg.Example", "https://reg.example/"},
		{"HTTPS://reg.example/a/", "https://reg.example/a"},
		{" https://reg.example ", "https://reg.example"},
	}
	for _, pair := range same {
		a, _ := PinnedKeysPath(pair[0])
		b, _ := PinnedKeysPath(pair[1])
		if a != b {
			t.Errorf("%q and %q have different pin files %s and %s", pair[0], pair[1], a, b)
		}
	}
	long := "https://reg.example/" + strings.Repeat("a", 300)
	if name, _ := PinnedKeysPath(long); len(filepath.Base(name)) > 100 {
		t.Errorf("a long address makes a %d-character file name", len(filepath.Base(name)))
	}
	// The readable part is cut at 48 characters: 48, a hyphen, 16 hex digits
	// of the address's digest and the extension.
	if name, _ := PinnedKeysPath(long); len(filepath.Base(name)) != 48+1+16+len(".yaml") {
		t.Errorf("a long address makes a %d-character file name, want %d", len(filepath.Base(name)), 48+1+16+len(".yaml"))
	}
	// The legacy name is what older clients wrote: it is found by that
	// name, so the name itself is fixed.
	for in, want := range map[string]string{
		"https://reg.example/api": "reg.example_api.yaml",
		"http://h:8080/":          "h_8080.yaml",
		"reg.example":             "reg.example.yaml",
	} {
		if got := legacyPinFileName(in); got != want {
			t.Errorf("legacyPinFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

// writeLegacyPin writes a pin file under the name the legacy form gave
// registryURL.
func writeLegacyPin(t *testing.T, cfg, registryURL string, set KeySet) string {
	t.Helper()
	path := filepath.Join(cfg, "keys", legacyPinFileName(registryURL))
	if err := savePinnedFile(path, set); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLegacyPinsAreCarriedOver: a pin under the legacy name is read through
// the new name, copied to it (0600) with the legacy file left, never copied
// over a pin the new name already has, and a pin that differs from what the
// registry advertises is still reported at login rather than replaced.
func TestLegacyPinsAreCarriedOver(t *testing.T) {
	s := newSigner(t)
	other := newSigner(t)
	const reg = "https://reg.example/api"

	t.Run("a pin survives the rename", func(t *testing.T) {
		cfg := isolatePins(t)
		legacy := writeLegacyPin(t, cfg, reg, s.keySet())
		got, err := LoadPinned(reg)
		if err != nil || len(got.Keys) != 1 || got.Keys[0] != s.keySet().Keys[0] {
			t.Fatalf("LoadPinned = (%+v, %v), want the legacy pin", got, err)
		}
		own, _ := PinnedKeysPath(reg)
		if fi, err := os.Stat(own); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("the carried pin file = (%v, %v), want mode 0600", fi, err)
		}
		if _, err := os.Stat(legacy); err != nil {
			t.Errorf("the legacy file was removed: %v", err)
		}
		if left, _ := filepath.Glob(filepath.Join(cfg, "keys", ".pin-*")); len(left) != 0 {
			t.Errorf("temporary files left: %v", left)
		}
	})

	t.Run("an address that folded to the same name adopts it too", func(t *testing.T) {
		cfg := isolatePins(t)
		writeLegacyPin(t, cfg, "https://a/x_y", s.keySet())
		for _, u := range []string{"https://a/x_y", "https://a/x/y"} {
			if got, _ := LoadPinned(u); len(got.Keys) != 1 {
				t.Errorf("%s lost the pin it shared: %+v", u, got)
			}
		}
	})

	t.Run("the new name's own pin wins", func(t *testing.T) {
		cfg := isolatePins(t)
		writeLegacyPin(t, cfg, reg, s.keySet())
		if err := SavePinned(reg, other.keySet()); err != nil {
			t.Fatal(err)
		}
		got, _ := LoadPinned(reg)
		if len(got.Keys) != 1 || got.Keys[0] != other.keySet().Keys[0] {
			t.Fatalf("LoadPinned = %+v, want the new file's pin", got)
		}
	})

	t.Run("login keeps the carried pin and reports a changed key", func(t *testing.T) {
		cfg := isolatePins(t)
		registry := newRegistry(t, other.keySet(), nil)
		writeLegacyPin(t, cfg, registry.srv.URL, s.keySet())
		res := PinAtLoginResult(context.Background(), http.DefaultClient, registry.srv.URL)
		if res.Status != "mismatch" {
			t.Fatalf("login = %+v, want a mismatch against the carried pin, not a first-use pin", res)
		}
		if !strings.Contains(res.Note, legacyPinFileName(registry.srv.URL)) {
			t.Errorf("the re-pin advice does not name the legacy file that would be carried over again: %q", res.Note)
		}
		got, _ := LoadPinned(registry.srv.URL)
		if len(got.Keys) != 1 || got.Keys[0] != s.keySet().Keys[0] {
			t.Errorf("the pin was replaced: %+v", got)
		}
	})

	t.Run("an unreadable legacy file is an error, not an empty pin", func(t *testing.T) {
		cfg := isolatePins(t)
		legacy := filepath.Join(cfg, "keys", legacyPinFileName(reg))
		if err := os.MkdirAll(legacy, 0o700); err != nil { // a folder where the file would be
			t.Fatal(err)
		}
		if _, err := LoadPinned(reg); err == nil {
			t.Fatal("LoadPinned over an unreadable legacy pin must error")
		}
	})
}

func TestPinRoundTrip(t *testing.T) {
	isolatePins(t)
	const reg = "https://reg.example"

	// Nothing pinned yet: empty set, nil error.
	empty, err := LoadPinned(reg)
	if err != nil || len(empty.Keys) != 0 {
		t.Fatalf("LoadPinned fresh = (%+v, %v), want empty", empty, err)
	}

	s := newSigner(t)
	if err := SavePinned(reg, s.keySet()); err != nil {
		t.Fatalf("SavePinned: %v", err)
	}
	path, _ := PinnedKeysPath(reg)
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("pin file stat = (%v, %v), want mode 0600", fi, err)
	}
	if di, err := os.Stat(filepath.Dir(path)); err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("pin directory stat = (%v, %v), want mode 0700", di, err)
	}
	got, err := LoadPinned(reg)
	if err != nil {
		t.Fatalf("LoadPinned: %v", err)
	}
	if len(got.Keys) != 1 || got.Keys[0] != s.keySet().Keys[0] {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	// Corrupt pin file is an error, not silently-empty trust.
	if err := os.WriteFile(path, []byte(":\tnot yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPinned(reg); err == nil || !strings.Contains(err.Error(), "pinned keys") {
		t.Fatalf("corrupt pin file: err = %v", err)
	}
}

// A pin file that is there and holds no key is an error that names the file,
// for a sign-in and a verification alike: keys the registry serves are
// pinned on first use only when nothing was ever pinned, and the file is
// left as it is.
func TestAPinFileWithoutAKeyIsRefused(t *testing.T) {
	pinned, served := newSigner(t), newSigner(t)
	env := served.envelope(t, testDigestHex)
	ctx := context.Background()
	for name, content := range map[string]string{"empty": "", "blank": "\n\n", "an empty list": "keys: []\n", "a list cut short": "keys:\n", "another document": "registry: x\n"} {
		t.Run(name, func(t *testing.T) {
			cfg := isolatePins(t)
			reg := newRegistry(t, served.keySet(), &env)
			if err := SavePinned(reg.srv.URL, pinned.keySet()); err != nil {
				t.Fatal(err)
			}
			path, _ := PinnedKeysPath(reg.srv.URL)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if set, err := LoadPinned(reg.srv.URL); err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("LoadPinned = (%+v, %v), want an error that names %s", set, err, path)
			}
			res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
			if res.State != StateUnverifiable || res.FirstUse || !strings.Contains(res.Detail, path) {
				t.Errorf("verify = %+v, want unverifiable, naming %s", res, path)
			}
			if res := PinAtLoginResult(ctx, http.DefaultClient, reg.srv.URL); res.Status != "unavailable" || !strings.Contains(res.Note, path) {
				t.Errorf("login = %+v, want unavailable, naming %s", res, path)
			}
			if note, err := AdoptHandedOverKeys(ctx, http.DefaultClient, reg.srv.URL); err == nil || note != "" {
				t.Errorf("adopting handovers = (%q, %v), want an error", note, err)
			}
			if got, _ := os.ReadFile(path); string(got) != content {
				t.Errorf("the pin file was rewritten: %q", got)
			}

			// Under the legacy name it is refused there, and not copied.
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			legacy := filepath.Join(cfg, "keys", legacyPinFileName(reg.srv.URL))
			if err := os.WriteFile(legacy, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadPinned(reg.srv.URL); err == nil || !strings.Contains(err.Error(), legacy) {
				t.Errorf("LoadPinned over the legacy file: %v, want an error that names %s", err, legacy)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("the legacy file was carried over: %v", err)
			}
		})
	}
	if err := SavePinned("https://reg.example", KeySet{}); err == nil {
		t.Error("a pin file without a key was written")
	}
}

// Pinned keys are written whole or not at all: when the new set cannot be
// written, the earlier one is still there.
func TestPinnedKeysAreReplacedWhole(t *testing.T) {
	cfg := isolatePins(t)
	const reg = "https://reg.example"
	s := newSigner(t)
	if err := SavePinned(reg, s.keySet()); err != nil {
		t.Fatal(err)
	}
	path, _ := PinnedKeysPath(reg)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := SavePinned(reg, newSigner(t).keySet()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Error("the pin file was written in place")
	}
	if entries, _ := os.ReadDir(filepath.Join(cfg, "keys")); len(entries) != 1 {
		t.Errorf("files left beside the pins: %v", entries)
	}
}

func TestPinAtLogin(t *testing.T) {
	s := newSigner(t)
	rotated := newSigner(t)

	t.Run("first use pins", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, s.keySet(), nil)
		first := PinAtLoginResult(context.Background(), http.DefaultClient, reg.srv.URL)
		note := first.Note
		if first.Status != "pinned" || !strings.Contains(note, "pinned 1 signing key(s) on first use") {
			t.Fatalf("result = %+v", first)
		}
		if res := PinAtLoginResult(context.Background(), http.DefaultClient, reg.srv.URL); res.Status != "unchanged" {
			t.Fatalf("a second login's status = %q, want unchanged", res.Status)
		}
		pinned, err := LoadPinned(reg.srv.URL)
		if err != nil || len(pinned.Keys) != 1 || pinned.Keys[0].KeyID != s.keyID {
			t.Fatalf("pin store after login = (%+v, %v)", pinned, err)
		}
	})
	t.Run("unchanged keys", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, s.keySet(), nil)
		_ = PinAtLogin(context.Background(), http.DefaultClient, reg.srv.URL)
		note := PinAtLogin(context.Background(), http.DefaultClient, reg.srv.URL)
		if !strings.Contains(note, "signing keys unchanged (1 pinned)") {
			t.Fatalf("note = %q", note)
		}
		if res := PinAtLoginResult(context.Background(), http.DefaultClient, reg.srv.URL); res.Status != "unchanged" || res.Note != note {
			t.Fatalf("result = %+v, want unchanged with the same note", res)
		}
	})
	t.Run("rotation warns and keeps the pin", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, s.keySet(), nil)
		_ = PinAtLogin(context.Background(), http.DefaultClient, reg.srv.URL)
		reg.set(func(f *registryFixture) { f.keys = rotated.keySet() })
		res := PinAtLoginResult(context.Background(), http.DefaultClient, reg.srv.URL)
		note := res.Note
		path, _ := PinnedKeysPath(reg.srv.URL)
		if res.Status != "mismatch" {
			t.Fatalf("status = %q, want mismatch", res.Status)
		}
		if !strings.Contains(note, "WARNING") || !strings.Contains(note, path) {
			t.Fatalf("note = %q, want a warning naming %s", note, path)
		}
		pinned, _ := LoadPinned(reg.srv.URL)
		if len(pinned.Keys) != 1 || pinned.Keys[0].KeyID != s.keyID {
			t.Fatal("rotation at login must not silently re-pin")
		}
	})
	t.Run("empty key set is legitimate", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, KeySet{}, nil)
		res := PinAtLoginResult(context.Background(), http.DefaultClient, reg.srv.URL)
		note := res.Note
		if res.Status != "unsigned" || !strings.Contains(note, "publishes no signing keys") {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("fetch failure defers pinning", func(t *testing.T) {
		isolatePins(t)
		res := PinAtLoginResult(context.Background(), http.DefaultClient, "http://127.0.0.1:1")
		note := res.Note
		if res.Status != "unavailable" {
			t.Fatalf("status = %q, want unavailable", res.Status)
		}
		if !strings.Contains(note, "could not fetch signing keys") || !strings.Contains(note, "pinned on first verify") {
			t.Fatalf("note = %q", note)
		}
	})
	t.Run("unreadable pin store reported", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, s.keySet(), nil)
		path, _ := PinnedKeysPath(reg.srv.URL)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(":\tnot yaml"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := PinAtLoginResult(context.Background(), http.DefaultClient, reg.srv.URL)
		note := res.Note
		if res.Status != "unavailable" || !strings.Contains(note, "could not read pinned signing keys") {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("pin write failure reported", func(t *testing.T) {
		cfg := isolatePins(t)
		makeReadOnly(t, cfg) // LoadPinned still sees a clean not-exist; SavePinned cannot mkdir
		reg := newRegistry(t, s.keySet(), nil)
		note := PinAtLogin(context.Background(), http.DefaultClient, reg.srv.URL)
		if !strings.Contains(note, "could not pin signing keys") {
			t.Fatalf("note = %q", note)
		}
	})
}

func TestVerifyAttestationVerifiedAndPinning(t *testing.T) {
	isolatePins(t)
	s := newSigner(t)
	env := s.envelope(t, testDigestHex)
	reg := newRegistry(t, s.keySet(), &env)
	ctx := context.Background()

	// First verify: TOFU-pins the fetched keys and verifies.
	res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
	if res.State != StateVerified {
		t.Fatalf("state = %s (%s), want verified", res.State, res.Detail)
	}
	if res.KeyRetired || res.RetiredNote() != "" {
		t.Errorf("an active key was reported retired: %+v", res)
	}
	if !res.FirstUse {
		t.Error("first verification must report FirstUse (TOFU pin)")
	}
	if res.KeyID != s.keyID {
		t.Errorf("keyID = %q, want %q", res.KeyID, s.keyID)
	}
	// Predicate summary decoded from the signed statement.
	if res.Agent != "demo/agent" || res.Version != "1.2.3" || res.Source != "github.com/demo/agent" {
		t.Errorf("predicate identity = %q %q %q", res.Agent, res.Version, res.Source)
	}
	if res.RulesetVer != "rules-7" || res.ReportDigest != "sha256:rep" || res.JudgeModel != "judge-x" {
		t.Errorf("scan-run fields = %q %q %q", res.RulesetVer, res.ReportDigest, res.JudgeModel)
	}
	pinned, err := LoadPinned(reg.srv.URL)
	if err != nil || len(pinned.Keys) != 1 {
		t.Fatalf("keys not pinned by first verify: (%+v, %v)", pinned, err)
	}

	// Second verify: reuses the pin, no FirstUse.
	res2 := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
	if res2.State != StateVerified || res2.FirstUse {
		t.Fatalf("second verify = %+v, want verified via existing pin", res2)
	}

	// Digest without the sha256: prefix must verify identically.
	res3 := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", testDigestHex)
	if res3.State != StateVerified {
		t.Fatalf("bare-digest verify = %+v", res3)
	}
}

func TestVerifyAttestationUnsigned(t *testing.T) {
	isolatePins(t)
	s := newSigner(t)
	ctx := context.Background()

	t.Run("no attestation URL", func(t *testing.T) {
		res := VerifyAttestation(ctx, http.DefaultClient, "https://reg.example", "", "", "sha256:"+testDigestHex)
		if res.State != StateUnsigned || !strings.Contains(res.Detail, "no attestation") {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("404 attestation", func(t *testing.T) {
		reg := newRegistry(t, s.keySet(), nil) // nil envelope: /att answers 404
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
		if res.State != StateUnsigned || !strings.Contains(res.Detail, "no attestation recorded") {
			t.Fatalf("res = %+v", res)
		}
	})
}

func TestVerifyAttestationUnverifiable(t *testing.T) {
	s := newSigner(t)
	env := s.envelope(t, testDigestHex)
	ctx := context.Background()

	t.Run("attestation endpoint unreachable", func(t *testing.T) {
		isolatePins(t)
		res := VerifyAttestation(ctx, http.DefaultClient, "http://127.0.0.1:1", "", "/att", "sha256:"+testDigestHex)
		if res.State != StateUnverifiable || !strings.Contains(res.Detail, "fetch attestation") {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("attestation http error", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, s.keySet(), &env)
		reg.set(func(f *registryFixture) { f.envStatus = http.StatusInternalServerError })
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
		if res.State != StateUnverifiable || !strings.Contains(res.Detail, "HTTP 500") {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("attestation body not an envelope", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, s.keySet(), &env)
		reg.set(func(f *registryFixture) { f.envBody = "{broken" })
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
		if res.State != StateUnverifiable || !strings.Contains(res.Detail, "decode envelope") {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("attestation url unbuildable", func(t *testing.T) {
		isolatePins(t)
		res := VerifyAttestation(ctx, http.DefaultClient, "https://reg.example", "", "http://bad host/att", "sha256:"+testDigestHex)
		if res.State != StateUnverifiable {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("key endpoint unreachable with nothing pinned", func(t *testing.T) {
		isolatePins(t)
		cdn := newRegistry(t, s.keySet(), &env) // serves the envelope only
		res := VerifyAttestation(ctx, http.DefaultClient, "http://127.0.0.1:1", "", cdn.srv.URL+"/att", "sha256:"+testDigestHex)
		if res.State != StateUnverifiable {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("registry publishes no keys", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, KeySet{}, &env)
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
		if res.State != StateUnverifiable || !strings.Contains(res.Detail, "no signing keys") {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("pin store unwritable", func(t *testing.T) {
		cfg := isolatePins(t)
		makeReadOnly(t, cfg)
		reg := newRegistry(t, s.keySet(), &env)
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
		if res.State != StateUnverifiable || !strings.Contains(res.Detail, "pin keys") {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("pin store unreadable", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, s.keySet(), &env)
		path, _ := PinnedKeysPath(reg.srv.URL)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(":\tnot yaml"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
		if res.State != StateUnverifiable {
			t.Fatalf("res = %+v", res)
		}
	})
}

func TestVerifyAttestationMismatchAndRotation(t *testing.T) {
	pinnedKey := newSigner(t)
	otherKey := newSigner(t)
	ctx := context.Background()

	t.Run("signature by an unpinned key, key ids unchanged", func(t *testing.T) {
		isolatePins(t)
		env := otherKey.envelope(t, testDigestHex)
		reg := newRegistry(t, pinnedKey.keySet(), &env)
		if err := SavePinned(reg.srv.URL, pinnedKey.keySet()); err != nil {
			t.Fatal(err)
		}
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
		if res.State != StateMismatch || res.KeyRotated {
			t.Fatalf("res = %+v, want plain mismatch", res)
		}
		if !strings.Contains(res.Detail, "no pinned key verifies") {
			t.Fatalf("detail = %q", res.Detail)
		}
	})
	t.Run("signature by a rotated key is flagged, never adopted", func(t *testing.T) {
		isolatePins(t)
		env := otherKey.envelope(t, testDigestHex)
		reg := newRegistry(t, otherKey.keySet(), &env) // registry now advertises the NEW key
		if err := SavePinned(reg.srv.URL, pinnedKey.keySet()); err != nil {
			t.Fatal(err)
		}
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
		if res.State != StateUnverifiable || !res.KeyRotated {
			t.Fatalf("res = %+v, want unverifiable+KeyRotated", res)
		}
		if !strings.Contains(res.Detail, "re-pin deliberately") {
			t.Fatalf("detail = %q", res.Detail)
		}
		// The registry dropped the pinned key as it added the new one, which a
		// rotation does not do: the words are those of a possible compromise.
		wantChange := "the registry's key set changed (added key id(s) " + otherKey.keyID + "; removed key id(s) " + pinnedKey.keyID + "), which a rotation does not do"
		if !strings.Contains(res.Detail, wantChange) || !strings.Contains(res.Detail, "possible compromise") || strings.Contains(res.Detail, "consistent with a key rotation") {
			t.Fatalf("detail = %q, want %q", res.Detail, wantChange)
		}
		pinned, _ := LoadPinned(reg.srv.URL)
		if len(pinned.Keys) != 1 || pinned.Keys[0].KeyID != pinnedKey.keyID {
			t.Fatal("rotation must not overwrite the pinned set")
		}
	})
	t.Run("a signed statement that names no subject binds to nothing", func(t *testing.T) {
		isolatePins(t)
		env := pinnedKey.signPayload(t, []byte(subjectlessPayload))
		reg := newRegistry(t, pinnedKey.keySet(), &env)
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att", "sha256:"+testDigestHex)
		if res.State != StateMismatch || !strings.Contains(res.Detail, "subject digest") {
			t.Fatalf("res = %+v, want a mismatch on the subject digest", res)
		}
	})
	t.Run("valid signature over a different digest", func(t *testing.T) {
		isolatePins(t)
		env := pinnedKey.envelope(t, testDigestHex)
		reg := newRegistry(t, pinnedKey.keySet(), &env)
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "", "/att",
			"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		if res.State != StateMismatch {
			t.Fatalf("res = %+v, want mismatch: a signature must bind to the downloaded bytes", res)
		}
		if !strings.Contains(res.Detail, "subject digest") || res.KeyID != pinnedKey.keyID {
			t.Fatalf("res = %+v", res)
		}
	})
}

func TestVerifyAttestationTokenScoping(t *testing.T) {
	s := newSigner(t)
	env := s.envelope(t, testDigestHex)
	ctx := context.Background()

	t.Run("registry-host attestation gets the bearer token", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, s.keySet(), &env)
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "tok-123", "/att", "sha256:"+testDigestHex)
		if res.State != StateVerified {
			t.Fatalf("res = %+v", res)
		}
		auths := reg.auths()
		if len(auths) != 1 || auths[0] != "Bearer tok-123" {
			t.Fatalf("registry saw Authorization %v, want the bearer token", auths)
		}
	})
	t.Run("cdn-host attestation never gets the token", func(t *testing.T) {
		isolatePins(t)
		reg := newRegistry(t, s.keySet(), nil) // keys live here
		cdn := newRegistry(t, KeySet{}, &env)  // envelope lives on another host:port
		res := VerifyAttestation(ctx, http.DefaultClient, reg.srv.URL, "tok-123", cdn.srv.URL+"/att", "sha256:"+testDigestHex)
		if res.State != StateVerified {
			t.Fatalf("res = %+v", res)
		}
		for _, a := range cdn.auths() {
			if a != "" {
				t.Fatalf("token leaked to a non-registry host: %q", a)
			}
		}
	})
}

// recordingTransport answers every request 404 and keeps what each one
// asked for and carried, so a test sees where a token went without a
// server on every origin it names.
type recordingTransport struct {
	urls, auths []string
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.urls = append(r.urls, req.URL.String())
	r.auths = append(r.auths, req.Header.Get("Authorization"))
	return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: req}, nil
}

func TestVerifyAttestationTokenOnlyToRegistryOrigin(t *testing.T) {
	const registry = "https://reg.example"
	tests := []struct {
		name, attestation, wantURL string
		wantToken                  bool
	}{
		{"same origin", "https://reg.example/att/1", "https://reg.example/att/1", true},
		{"relative URL", "/att/1", "https://reg.example/att/1", true},
		{"http spelling of the registry's host", "http://reg.example/att/1", "http://reg.example/att/1", false},
		{"other port", "https://reg.example:8443/att/1", "https://reg.example:8443/att/1", false},
		{"other host", "https://cdn.example/att/1", "https://cdn.example/att/1", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt := &recordingTransport{}
			res := VerifyAttestation(context.Background(), &http.Client{Transport: rt}, registry, "tok-123", tc.attestation, "sha256:"+testDigestHex)
			if res.State != StateUnsigned {
				t.Fatalf("res = %+v, want unsigned from the 404", res)
			}
			if len(rt.urls) != 1 || rt.urls[0] != tc.wantURL {
				t.Fatalf("requested %v, want [%s]", rt.urls, tc.wantURL)
			}
			want := ""
			if tc.wantToken {
				want = "Bearer tok-123"
			}
			if rt.auths[0] != want {
				t.Fatalf("Authorization = %q, want %q", rt.auths[0], want)
			}
		})
	}
}

// redirectingTransport answers the first request with a redirect to
// location and every later one 404, keeping what each carried.
type redirectingTransport struct {
	location    string
	urls, auths []string
}

func (r *redirectingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.urls = append(r.urls, req.URL.String())
	r.auths = append(r.auths, req.Header.Get("Authorization"))
	resp := &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: http.NoBody, Request: req}
	if len(r.urls) == 1 {
		resp.StatusCode = http.StatusFound
		resp.Header.Set("Location", r.location)
	}
	return resp, nil
}

func TestVerifyAttestationTokenStaysOnRegistryOriginAcrossRedirects(t *testing.T) {
	const registry = "https://reg.example"
	tests := []struct {
		name, location string
		wantToken      bool
	}{
		{"same origin", "https://reg.example/att/2", true},
		{"scheme downgrade on the registry's host", "http://reg.example/att/1", false},
		{"other port", "https://reg.example:8443/att/1", false},
		{"other host", "https://cdn.example/att/1", false},
		{"subdomain of the registry's host", "https://cdn.reg.example/att/1", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt := &redirectingTransport{location: tc.location}
			res := VerifyAttestation(context.Background(), &http.Client{Transport: rt}, registry, "tok-123", "/att/1", "sha256:"+testDigestHex)
			if res.State != StateUnsigned {
				t.Fatalf("res = %+v, want unsigned from the 404 after the redirect", res)
			}
			if len(rt.urls) != 2 || rt.urls[1] != tc.location {
				t.Fatalf("requested %v, want the redirect to %s followed", rt.urls, tc.location)
			}
			want := ""
			if tc.wantToken {
				want = "Bearer tok-123"
			}
			if rt.auths[0] != "Bearer tok-123" || rt.auths[1] != want {
				t.Fatalf("Authorization on the two hops = %q, want [\"Bearer tok-123\" %q]", rt.auths, want)
			}
		})
	}
}

func TestSameKeyIDs(t *testing.T) {
	a := newSigner(t)
	b := newSigner(t)
	setOf := func(sgs ...*signer) KeySet {
		var ks KeySet
		for _, s := range sgs {
			ks.Keys = append(ks.Keys, s.keySet().Keys...)
		}
		return ks
	}
	tests := []struct {
		name string
		x, y KeySet
		want bool
	}{
		{"identical", setOf(a), setOf(a), true},
		{"order-insensitive", setOf(a, b), setOf(b, a), true},
		{"different ids", setOf(a), setOf(b), false},
		{"different sizes", setOf(a, b), setOf(a), false},
		{"both empty", KeySet{}, KeySet{}, true},
	}
	for _, tc := range tests {
		if got := SameKeyIDs(tc.x, tc.y); got != tc.want {
			t.Errorf("%s: SameKeyIDs = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDecodePredicate(t *testing.T) {
	t.Run("typed fields recovered from a generic map", func(t *testing.T) {
		stmt := attest.InTotoStatement{Predicate: map[string]any{
			"agent": "demo/agent", "version": "9.9.9",
			"scanRun": map[string]any{"rulesetVersion": "rv"},
		}}
		pred, err := decodePredicate(stmt)
		if err != nil {
			t.Fatal(err)
		}
		if pred.Agent != "demo/agent" || pred.Version != "9.9.9" || pred.ScanRun.RulesetVer != "rv" {
			t.Fatalf("pred = %+v", pred)
		}
	})
	t.Run("unmarshalable predicate", func(t *testing.T) {
		if _, err := decodePredicate(attest.InTotoStatement{Predicate: make(chan int)}); err == nil {
			t.Fatal("channel predicate must fail to marshal")
		}
	})
	t.Run("wrong-shaped predicate", func(t *testing.T) {
		if _, err := decodePredicate(attest.InTotoStatement{Predicate: "just a string"}); err == nil {
			t.Fatal("non-object predicate must fail to decode")
		}
	})
}

// AGENTRY_PIN_REGISTRY names whose pins verify: a run-scoped prefix of
// a registry uses the registry's own pin file, and without it every URL
// keeps its own.
func TestPinRegistryNamesThePinFile(t *testing.T) {
	t.Setenv("AGENTRY_CONFIG_DIR", t.TempDir())
	root, _ := PinnedKeysPath("https://reg.example")
	prefix, _ := PinnedKeysPath("https://reg.example/api/v1/x/runs/rel")
	if root == prefix {
		t.Fatalf("without the override a prefix shares the root's pins: %s", prefix)
	}
	t.Setenv(EnvPinRegistry, "https://reg.example")
	if got, _ := PinnedKeysPath("https://reg.example/api/v1/x/runs/rel"); got != root {
		t.Fatalf("with the override the prefix pins at %s, want %s", got, root)
	}
}

// With AGENTRY_PIN_REGISTRY set and nothing pinned for it, verification
// refuses rather than trusting --registry on first use, and writes no pin
// file for the named registry.
func TestPinRegistryWithoutPinsRefusesFirstUse(t *testing.T) {
	t.Setenv("AGENTRY_CONFIG_DIR", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/attestation"):
			_, _ = w.Write([]byte(`{"payloadType":"application/vnd.in-toto+json","payload":"e30=","signatures":[{"keyid":"k","sig":"AA=="}]}`))
		case strings.HasSuffix(r.URL.Path, "signing-keys.json"):
			_, _ = w.Write([]byte(`{"keys":[{"keyId":"planted","algorithm":"ecdsa-p256-sha256","publicKeyPem":"x"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv(EnvPinRegistry, "https://reg.example")
	res := VerifyAttestation(t.Context(), srv.Client(), srv.URL+"/api/v1/x/runs/rel", "", "/attestation", "sha256:00")
	if res.State != StateUnverifiable || !strings.Contains(res.Detail, "AGENTRY_PIN_REGISTRY") {
		t.Fatalf("result = %+v, want unverifiable naming the override", res)
	}
	if set, _ := LoadPinned("https://reg.example"); len(set.Keys) != 0 {
		t.Fatalf("keys were planted into the named registry's pin file: %+v", set)
	}
}

// Login pins the registry it was pointed at, whatever AGENTRY_PIN_REGISTRY
// names: a prefix's keys never land in another registry's pin file.
func TestLoginIgnoresThePinRegistry(t *testing.T) {
	t.Setenv("AGENTRY_CONFIG_DIR", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[{"keyId":"prefix-key","algorithm":"ecdsa-p256-sha256","publicKeyPem":"x"}]}`))
	}))
	defer srv.Close()
	t.Setenv(EnvPinRegistry, "https://reg.example")
	_ = PinAtLogin(t.Context(), srv.Client(), srv.URL+"/api/v1/x/runs/rel")
	t.Setenv(EnvPinRegistry, "")
	if set, _ := LoadPinned("https://reg.example"); len(set.Keys) != 0 {
		t.Fatalf("login wrote into the named registry's pins: %+v", set)
	}
	if set, _ := LoadPinned(srv.URL + "/api/v1/x/runs/rel"); len(set.Keys) != 1 {
		t.Fatalf("login did not pin the registry it was pointed at: %+v", set)
	}
}

// An envelope in hand verifies against the set given and binds to the
// archive's digest; another key, another digest and a changed payload are
// each refused.
func TestVerifyEnvelopeInHand(t *testing.T) {
	s, other := newSigner(t), newSigner(t)
	env := s.envelope(t, testDigestHex)
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if res := VerifyEnvelope(raw, s.keySet(), "sha256:"+testDigestHex); res.State != StateVerified || res.KeyID != s.keyID || res.Agent != "demo/agent" {
		t.Fatalf("verified = %+v", res)
	}
	if res := VerifyEnvelope(raw, other.keySet(), "sha256:"+testDigestHex); res.State != StateMismatch {
		t.Errorf("another key = %+v", res)
	}
	if res := VerifyEnvelope(raw, s.keySet(), "sha256:"+strings.Repeat("0", 64)); res.State != StateMismatch || res.KeyID != s.keyID || !strings.Contains(res.Detail, "subject digest") {
		t.Errorf("another digest = %+v", res)
	}
	// A key the registry records as retired still verifies, and says so; an
	// active one does not.
	if res := VerifyEnvelope(raw, setOfKeys(s.withStatus(KeyStatusRetired, "2026-09-20")), "sha256:"+testDigestHex); res.State != StateVerified || !res.KeyRetired || res.KeyRetiredAt != "2026-09-20" {
		t.Errorf("a retired key = %+v", res)
	}
	if res := VerifyEnvelope(raw, setOfKeys(s.withStatus(KeyStatusActive, "")), "sha256:"+testDigestHex); res.State != StateVerified || res.KeyRetired {
		t.Errorf("an active key = %+v", res)
	}
	// A signed statement that names no subject binds to nothing.
	none, err := json.Marshal(s.signPayload(t, []byte(subjectlessPayload)))
	if err != nil {
		t.Fatal(err)
	}
	if res := VerifyEnvelope(none, s.keySet(), "sha256:"+testDigestHex); res.State != StateMismatch {
		t.Errorf("a statement with no subject = %+v", res)
	}
	env.Payload = base64.StdEncoding.EncodeToString([]byte(`{"subject":[{"digest":{"sha256":"` + testDigestHex + `"}}]}`))
	changed, _ := json.Marshal(env)
	if res := VerifyEnvelope(changed, s.keySet(), "sha256:"+testDigestHex); res.State != StateMismatch {
		t.Errorf("a changed payload = %+v", res)
	}
	if res := VerifyEnvelope([]byte("not json"), s.keySet(), "sha256:"+testDigestHex); res.State != StateUnverifiable {
		t.Errorf("not an envelope = %+v", res)
	}
}

func TestFetchEnvelopeReadsItAsItIs(t *testing.T) {
	isolatePins(t)
	s := newSigner(t)
	env := s.envelope(t, testDigestHex)
	reg := newRegistry(t, s.keySet(), &env)
	raw, err := FetchEnvelope(context.Background(), http.DefaultClient, reg.srv.URL, "", "/att")
	if err != nil {
		t.Fatal(err)
	}
	if res := VerifyEnvelope(raw, s.keySet(), testDigestHex); res.State != StateVerified {
		t.Fatalf("fetched = %+v", res)
	}
	if raw, err := FetchEnvelope(context.Background(), http.DefaultClient, reg.srv.URL, "", ""); raw != nil || err != nil {
		t.Errorf("no attestation URL = %q, %v", raw, err)
	}

	// The token goes to the registry's own origin and nowhere else.
	if _, err := FetchEnvelope(context.Background(), http.DefaultClient, reg.srv.URL, "tok-123", "/att"); err != nil {
		t.Fatal(err)
	}
	cdn := newRegistry(t, KeySet{}, &env)
	if _, err := FetchEnvelope(context.Background(), http.DefaultClient, reg.srv.URL, "tok-123", cdn.srv.URL+"/att"); err != nil {
		t.Fatal(err)
	}
	if got := reg.auths(); len(got) != 2 || got[1] != "Bearer tok-123" {
		t.Errorf("the registry saw Authorization %q, want the bearer token on the second request", got)
	}
	if got := cdn.auths(); len(got) != 1 || got[0] != "" {
		t.Errorf("another origin saw Authorization %q, want none", got)
	}

	// None recorded is not an error; any other status is.
	reg.set(func(f *registryFixture) { f.envStatus = http.StatusNotFound })
	if raw, err := FetchEnvelope(context.Background(), http.DefaultClient, reg.srv.URL, "", "/att"); raw != nil || err != nil {
		t.Errorf("a 404 = %q, %v, want none and no error", raw, err)
	}
	reg.set(func(f *registryFixture) { f.envStatus = http.StatusInternalServerError })
	if raw, err := FetchEnvelope(context.Background(), http.DefaultClient, reg.srv.URL, "", "/att"); raw != nil || err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("a 500 = %q, %v, want an error naming the status", raw, err)
	}

	// At most 4 MiB are read: a body of exactly that is read whole, one of
	// more is cut.
	reg.set(func(f *registryFixture) { f.envStatus, f.envBody = 0, strings.Repeat("a", 4<<20) })
	if raw, err := FetchEnvelope(context.Background(), http.DefaultClient, reg.srv.URL, "", "/att"); err != nil || len(raw) != 4<<20 {
		t.Errorf("a body of exactly 4 MiB: %d bytes, %v", len(raw), err)
	}
	reg.set(func(f *registryFixture) { f.envBody = strings.Repeat("a", 4<<20+10) })
	if raw, err := FetchEnvelope(context.Background(), http.DefaultClient, reg.srv.URL, "", "/att"); err != nil || len(raw) != 4<<20 {
		t.Errorf("a body past 4 MiB: %d bytes, %v, want it cut to 4 MiB", len(raw), err)
	}
}
