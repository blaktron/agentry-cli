package netproxy

import (
	"context"
	"io"
	"net"
	"strings"
	"time"
)

// ServeTLSRoute serves a TLS router on l: a client connects as it would to
// a Signal TLS proxy, with a TLS handshake whose server name is the host it
// really wants, and the router passes the connection to that host on port
// 443, byte for byte, when the name is on Allow with port 443. It reads the
// ClientHello's server name and nothing else: no decryption, no certificate
// of its own, so the client still verifies the host's own certificate. A
// hello that names no host, names one that is not allowed or offers an
// encrypted hello is closed before any byte goes upstream. The host is
// resolved here and dialled only at an address the proxy's rule accepts
// (PublicOnly, NetworkOK), each address tried in turn.
//
// It returns when l fails, which is the end of the container's life.
func (p *Proxy) ServeTLSRoute(ctx context.Context, l net.Listener) error {
	go func() {
		<-ctx.Done()
		_ = l.Close()
	}()
	p.logf("tls-route listening on %s (allow: %s)", l.Addr(), strings.Join(p.Allow, ", "))
	for {
		c, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go p.routeTLS(ctx, c)
	}
}

// routeTLS judges one client's hello and relays the connection.
func (p *Proxy) routeTLS(ctx context.Context, client net.Conn) {
	defer func() { _ = client.Close() }()
	_ = client.SetReadDeadline(time.Now().Add(helloTimeout))
	raw, h, err := readClientHello(client)
	_ = client.SetReadDeadline(time.Time{})
	if err != nil {
		p.logf("deny tls-route (%v)", err)
		return
	}
	host := h.serverName
	switch {
	case h.encrypted:
		p.logf("deny tls-route %q (it offers an encrypted ClientHello, whose server name the proxy cannot read)", host)
		return
	case host == "":
		p.logf("deny tls-route (it names no server)")
		return
	case net.ParseIP(host) != nil:
		p.logf("deny tls-route %q (an address is not a server name)", host)
		return
	case !p.permits(host, "443"):
		p.logf("deny tls-route %s:443", host)
		return
	}
	var upstream net.Conn
	if p.PublicOnly || p.NetworkOK {
		ips, err := p.checkedAddresses(ctx, host)
		if err != nil {
			p.logf("deny tls-route %s:443 (%v)", host, err)
			return
		}
		for _, ip := range ips {
			if upstream, err = p.dialUpstream(ctx, net.JoinHostPort(ip.String(), "443")); err == nil {
				break
			}
		}
	} else {
		upstream, err = p.dialUpstream(ctx, net.JoinHostPort(host, "443"))
	}
	if upstream == nil || err != nil {
		p.logf("tls-route %s:443 could not be reached", host)
		return
	}
	p.logf("allow tls-route %s:443", host)
	defer func() { _ = upstream.Close() }()
	if _, err := upstream.Write(raw); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, client)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
