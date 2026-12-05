package cimd

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// pipeTLSServer serves one metadata document over hostname-verified TLS on
// the server end of a net.Pipe: no listener, no network.
type pipeTLSServer struct {
	pool *x509.CertPool
	cfg  *tls.Config
	body string

	mu    sync.Mutex
	hosts []string
}

func newPipeTLSServer(t *testing.T, host, body string) *pipeTLSServer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &pipeTLSServer{
		pool: pool,
		cfg:  &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12},
		body: body,
	}
}

// conn returns the client end of a pipe whose server end answers one GET.
func (s *pipeTLSServer) conn() net.Conn {
	client, server := net.Pipe()
	go func() {
		tc := tls.Server(server, s.cfg)
		defer tc.Close()
		req, err := http.ReadRequest(bufio.NewReader(tc))
		if err != nil {
			return
		}
		s.mu.Lock()
		s.hosts = append(s.hosts, req.Host)
		s.mu.Unlock()
		_, _ = fmt.Fprintf(tc, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(s.body), s.body)
	}()
	return client
}

// pipeResolver returns a Resolver whose lookup answers ips and whose dialer
// is dial.
func pipeResolver(roots *x509.CertPool, dial func(context.Context, string, string) (net.Conn, error), ips ...string) *Resolver {
	r := New(Options{})
	r.lookup = func(context.Context, string) ([]netip.Addr, error) {
		out := make([]netip.Addr, len(ips))
		for i, ip := range ips {
			out[i] = netip.MustParseAddr(ip)
		}
		return out, nil
	}
	r.dial = dial
	r.roots = roots
	return r
}

// TestResolveFallsBackPastBlackholedAddress: through the real Resolve and
// http.Transport path, a DNS answer whose first public address never answers
// still reaches the second within the fetch budget. http.Transport dials
// without the request's deadline, so the dialer must bound and divide its
// own budget.
func TestResolveFallsBackPastBlackholedAddress(t *testing.T) {
	const blackholed, healthy = "93.184.216.34", "93.184.216.35"
	server := newPipeTLSServer(t, "example.com", fixtureClientDoc)
	var mu sync.Mutex
	var dialed []string
	firstHadDeadline := false
	r := pipeResolver(server.pool, func(ctx context.Context, _, address string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, address)
		mu.Unlock()
		if address == blackholed+":443" {
			_, firstHadDeadline = ctx.Deadline()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return server.conn(), nil
	}, blackholed, healthy)
	start := time.Now()
	doc, err := r.Resolve(context.Background(), fixtureClientID)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Resolve: %v after %v, dials %v", err, elapsed, dialed)
	}
	if !doc.Registered("http://127.0.0.1/callback") {
		t.Fatalf("document %+v", doc)
	}
	if elapsed >= fetchTimeout {
		t.Fatalf("fallback took %v, budget %v", elapsed, fetchTimeout)
	}
	if !firstHadDeadline {
		t.Error("the first dial ran without a deadline")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 2 || dialed[0] != blackholed+":443" || dialed[1] != healthy+":443" {
		t.Fatalf("dials %v, want the two validated addresses in order", dialed)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.hosts) != 1 || server.hosts[0] != "example.com" {
		t.Fatalf("server saw Host %v", server.hosts)
	}
}

// TestResolveConnectBudgetBoundsBlackholes: when every address is
// blackholed, the fetch fails as unavailable within the connect budget
// instead of waiting out the whole fetch on the first address.
func TestResolveConnectBudgetBoundsBlackholes(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	r := pipeResolver(nil, func(ctx context.Context, _, _ string) (net.Conn, error) {
		mu.Lock()
		attempts++
		mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}, "93.184.216.34", "93.184.216.35")
	start := time.Now()
	_, err := r.Resolve(context.Background(), fixtureClientID)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err %v, want unavailable", err)
	}
	if elapsed > connectTimeout+500*time.Millisecond {
		t.Fatalf("took %v, connect budget %v", elapsed, connectTimeout)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts %d, want both addresses tried", attempts)
	}
}

// closeGate holds a client connection's Close until the server has handed
// over its last bytes. It reproduces deterministically what a loaded host may
// do: http.Transport tears the connection down when the fetch deadline
// fires, tls.Conn.Close sends close_notify before it closes the descriptor,
// and a server that answers the alert by ending its chunked body still
// reaches the pending body read, which then sees a clean io.EOF instead of
// the deadline.
type closeGate struct {
	net.Conn
	open <-chan struct{}
}

func (c *closeGate) Close() error {
	select {
	case <-c.open:
	case <-time.After(5 * time.Second):
	}
	return c.Conn.Close()
}

// TestResolveNeverParsesABodyEndedAtTheDeadline: a body the server ends only
// because the fetch deadline closed the connection is a timeout, never a
// document; the truncated `{"client_id":` must not surface as document_json.
func TestResolveNeverParsesABodyEndedAtTheDeadline(t *testing.T) {
	server := newPipeTLSServer(t, "example.com", "")
	delivered := make(chan struct{})
	r := pipeResolver(server.pool, func(context.Context, string, string) (net.Conn, error) {
		client, raw := net.Pipe()
		go func() {
			defer raw.Close()
			defer close(delivered)
			tc := tls.Server(raw, server.cfg)
			br := bufio.NewReader(tc)
			if _, err := http.ReadRequest(br); err != nil {
				return
			}
			const partial = `{"client_id":`
			if _, err := fmt.Fprintf(tc, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(partial), partial); err != nil {
				return
			}
			// The client's close_notify arrives when the fetch deadline
			// fires; answer it by ending the body cleanly.
			_, _ = br.ReadByte()
			_, _ = io.WriteString(tc, "0\r\n\r\n")
		}()
		return &closeGate{Conn: client, open: delivered}, nil
	}, "93.184.216.34")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := r.Resolve(ctx, fixtureClientID)
	if !errors.Is(err, ErrUnavailable) || reason(err) != "timeout" {
		t.Fatalf("err %v, want an unavailable timeout", err)
	}
}
