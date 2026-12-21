// The TLS router: a client names the host it wants in its handshake and the
// router passes it to that host's port 443 when the allow list has it,
// byte for byte, and to nothing else.

package netproxy

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"testing"
)

// startRoute serves p's TLS router on a loopback port of its own.
func startRoute(t *testing.T, p *Proxy) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = p.ServeTLSRoute(ctx, l) }()
	return l.Addr().String()
}

func TestTLSRouteCarriesAnAllowedHostToItsAddress(t *testing.T) {
	echo := startTLSEcho(t)
	d := &dialRecorder{to: echo.Addr().String()}
	logs := &lockedBuf{}
	addr := startRoute(t, &Proxy{Allow: []string{"chat.signal.org:443"}, PublicOnly: true, Resolver: fakeResolver{"93.184.216.34"}, Logw: logs, dial: d.dial})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := tlsThrough(c, "chat.signal.org"); err != nil {
		t.Fatal(err)
	}
	if got := d.addresses(); len(got) != 1 || got[0] != "93.184.216.34:443" {
		t.Fatalf("dialled %v, want the address the router checked, on 443", got)
	}
	if !strings.Contains(logs.String(), "allow tls-route chat.signal.org:443") {
		t.Fatalf("log: %s", logs.String())
	}
}

func TestTLSRouteRefusesBeforeAnyUpstreamByte(t *testing.T) {
	up := startRecording(t)
	cases := []struct {
		name    string
		allow   []string
		send    func(net.Conn)
		wantLog string
	}{
		{"another host", []string{"chat.signal.org"}, func(c net.Conn) {
			_ = tls.Client(c, &tls.Config{ServerName: "www.google.com", InsecureSkipVerify: true}).Handshake() //nolint:gosec // the test's own certificate
		}, "deny tls-route www.google.com:443"},
		{"a port that is not 443", []string{"chat.signal.org:8443"}, func(c net.Conn) {
			_ = tls.Client(c, &tls.Config{ServerName: "chat.signal.org", InsecureSkipVerify: true}).Handshake() //nolint:gosec // the test's own certificate
		}, "deny tls-route chat.signal.org:443"},
		{"no name", []string{"chat.signal.org"}, func(c net.Conn) { _, _ = c.Write(goHello(t, "")) }, "it names no server"},
		{"an address", []string{"127.0.0.1"}, func(c net.Conn) { _, _ = c.Write(helloRecords(buildHello("127.0.0.1"), 1<<14)) }, "an address is not a server name"},
		{"an encrypted hello", []string{"chat.signal.org"}, func(c net.Conn) {
			_, _ = c.Write(helloRecords(buildHello("chat.signal.org", extECH), 1<<14))
		}, "encrypted ClientHello"},
		{"not TLS", []string{"chat.signal.org"}, func(c net.Conn) { _, _ = c.Write([]byte("GET / HTTP/1.1\r\nHost: chat.signal.org\r\n\r\n")) }, "not a TLS ClientHello"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &lockedBuf{}
			d := &dialRecorder{to: up.Addr().String()}
			addr := startRoute(t, &Proxy{Allow: tc.allow, Resolver: fakeResolver{"93.184.216.34"}, PublicOnly: true, Logw: logs, dial: d.dial})
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			before := len(up.bytes())
			tc.send(c)
			waitClosed(t, c)
			if !strings.Contains(logs.String(), tc.wantLog) {
				t.Errorf("log = %q, want it to hold %q", logs.String(), tc.wantLog)
			}
			if got := up.bytes()[before:]; len(got) != 0 {
				t.Errorf("the upstream was sent %d bytes", len(got))
			}
			if got := d.addresses(); len(got) != 0 {
				t.Errorf("dialled %v, want nothing", got)
			}
		})
	}
}

func TestTLSRouteRefusesAHostThatResolvesToAPrivateAddress(t *testing.T) {
	logs := &lockedBuf{}
	d := &dialRecorder{to: "127.0.0.1:1"}
	addr := startRoute(t, &Proxy{Allow: []string{"chat.signal.org"}, PublicOnly: true, Resolver: fakeResolver{"10.0.0.7"}, Logw: logs, dial: d.dial})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = tls.Client(c, &tls.Config{ServerName: "chat.signal.org", InsecureSkipVerify: true}).Handshake() //nolint:gosec // the test's own certificate
	waitClosed(t, c)
	if got := d.addresses(); len(got) != 0 {
		t.Fatalf("dialled %v, want nothing", got)
	}
	if !strings.Contains(logs.String(), "deny tls-route chat.signal.org:443") {
		t.Fatalf("log: %s", logs.String())
	}
}
