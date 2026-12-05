package cimd

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const publicFixtureIP = "93.184.216.34"

// fixture is a TLS server presenting httptest's certificate for example.com,
// reached through the resolver's own policy: the lookup answers with a public
// address and the dialer, once that address is validated, connects to the
// local listener instead.
type fixture struct {
	srv      *httptest.Server
	requests atomic.Int32
	resolved atomic.Int32
	answers  func(n int32) []netip.Addr

	mu      sync.Mutex
	dialed  []string
	lookups []string
	headers http.Header
	host    string
}

func newFixture(t *testing.T, handler http.HandlerFunc) *fixture {
	t.Helper()
	f := &fixture{answers: func(int32) []netip.Addr { return []netip.Addr{netip.MustParseAddr(publicFixtureIP)} }}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		f.mu.Lock()
		f.headers = r.Header.Clone()
		f.host = r.Host
		f.mu.Unlock()
		handler(w, r)
	}))
	// The refused-certificate cases end in handshake errors by design.
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

// resolver returns a Resolver whose seams lead to the fixture.
func (f *fixture) resolver(opts Options, now func() time.Time) *Resolver {
	r := New(opts)
	r.lookup = func(_ context.Context, name string) ([]netip.Addr, error) {
		f.mu.Lock()
		f.lookups = append(f.lookups, name)
		f.mu.Unlock()
		return f.answers(f.resolved.Add(1)), nil
	}
	r.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		f.mu.Lock()
		f.dialed = append(f.dialed, address)
		f.mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, network, f.srv.Listener.Addr().String())
	}
	r.roots = x509.NewCertPool()
	r.roots.AddCert(f.srv.Certificate())
	if now != nil {
		r.now = now
	}
	return r
}

func serveDocument(doc, cacheControl string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if cacheControl != "" {
			w.Header().Set("Cache-Control", cacheControl)
		}
		_, _ = w.Write([]byte(doc))
	}
}

// TestResolveGuardedSuccess is the guarded transport end to end: the
// validated public address is what gets dialed on 443, TLS is verified for
// the client ID's host, and the request carries no cookie, credential,
// compression or trace header.
func TestResolveGuardedSuccess(t *testing.T) {
	f := newFixture(t, serveDocument(fixtureClientDoc, "max-age=60"))
	doc, err := f.resolver(Options{}, nil).Resolve(context.Background(), fixtureClientID)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !doc.Registered("http://127.0.0.1:4000/callback") || doc.Registered("http://127.0.0.1:4000/other") {
		t.Fatalf("document %+v", doc)
	}
	if len(f.dialed) != 1 || f.dialed[0] != publicFixtureIP+":443" {
		t.Fatalf("dialed %v, want only the validated %s:443", f.dialed, publicFixtureIP)
	}
	if f.host != "example.com" {
		t.Errorf("Host %q", f.host)
	}
	if got := f.headers.Get("Accept"); got != "application/json" {
		t.Errorf("Accept %q", got)
	}
	if got := f.headers.Get("User-Agent"); got != userAgent {
		t.Errorf("User-Agent %q", got)
	}
	for _, h := range []string{"Cookie", "Authorization", "Traceparent", "Tracestate", "Baggage", "Accept-Encoding", "Proxy-Authorization"} {
		if v := f.headers.Get(h); v != "" {
			t.Errorf("request carried %s: %q", h, v)
		}
	}
}

// TestResolveLooksUpAbsoluteName: the host name is resolved as an absolute
// name, so no search suffix applies, while TLS still verifies the name in
// the client ID (the fixture's certificate is for example.com, not
// example.com.).
func TestResolveLooksUpAbsoluteName(t *testing.T) {
	f := newFixture(t, serveDocument(fixtureClientDoc, ""))
	if _, err := f.resolver(Options{}, nil).Resolve(context.Background(), fixtureClientID); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(f.lookups) != 1 || f.lookups[0] != "example.com." {
		t.Fatalf("lookups %q, want only the absolute name example.com.", f.lookups)
	}
}

// TestResolveDenyHosts: a denied name is refused before resolution, without
// regard to letter case; any other name, a subdomain included, is not.
func TestResolveDenyHosts(t *testing.T) {
	f := newFixture(t, serveDocument(fixtureClientDoc, ""))
	r := f.resolver(Options{DenyHosts: []string{"other.example", "EXAMPLE.com"}}, nil)
	for _, id := range []string{fixtureClientID, "https://Example.COM/oauth/client.json"} {
		_, err := r.Resolve(context.Background(), id)
		if !errors.Is(err, ErrInvalid) || reason(err) != "denied_host" {
			t.Fatalf("%s: err %v, want denied_host", id, err)
		}
	}
	if f.resolved.Load() != 0 || f.requests.Load() != 0 {
		t.Fatalf("lookups %d, requests %d; a denied name must not be resolved", f.resolved.Load(), f.requests.Load())
	}
	allowed := f.resolver(Options{DenyHosts: []string{"www.example.com", "example"}}, nil)
	if _, err := allowed.Resolve(context.Background(), fixtureClientID); err != nil {
		t.Fatalf("only the listed names are denied: %v", err)
	}
}

func TestResolveRefusesGrammarWithoutLookup(t *testing.T) {
	f := newFixture(t, serveDocument(fixtureClientDoc, ""))
	_, err := f.resolver(Options{}, nil).Resolve(context.Background(), "https://example.com/")
	if !errors.Is(err, ErrInvalid) || reason(err) != "client_id_grammar" || f.resolved.Load() != 0 {
		t.Fatalf("err %v, lookups %d", err, f.resolved.Load())
	}
}

// TestResolveAddressPolicy: any answer set with a non-public address is
// refused before a single dial, in either order.
func TestResolveAddressPolicy(t *testing.T) {
	public := netip.MustParseAddr(publicFixtureIP)
	for name, answers := range map[string][]netip.Addr{
		"loopback v4":          {netip.MustParseAddr("127.0.0.1")},
		"private 10/8":         {netip.MustParseAddr("10.1.2.3")},
		"metadata server":      {netip.MustParseAddr("169.254.169.254")},
		"CGNAT":                {netip.MustParseAddr("100.64.0.1")},
		"loopback v6":          {netip.MustParseAddr("::1")},
		"ULA":                  {netip.MustParseAddr("fd00::1")},
		"link-local v6":        {netip.MustParseAddr("fe80::1")},
		"mapped private":       {netip.MustParseAddr("::ffff:10.0.0.1")},
		"mapped public":        {netip.MustParseAddr("::ffff:8.8.8.8")},
		"NAT64":                {netip.MustParseAddr("64:ff9b::a00:1")},
		"documentation v6":     {netip.MustParseAddr("2001:db8::1")},
		"unspecified":          {netip.MustParseAddr("0.0.0.0")},
		"public then private":  {public, netip.MustParseAddr("10.0.0.1")},
		"private then public":  {netip.MustParseAddr("192.168.0.1"), public},
		"public then metadata": {public, netip.MustParseAddr("169.254.169.254")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, serveDocument(fixtureClientDoc, ""))
			f.answers = func(int32) []netip.Addr { return answers }
			_, err := f.resolver(Options{}, nil).Resolve(context.Background(), fixtureClientID)
			if !errors.Is(err, ErrInvalid) || reason(err) != "address" {
				t.Fatalf("err %v, want address refusal", err)
			}
			if len(f.dialed) != 0 || f.requests.Load() != 0 {
				t.Fatalf("dialed %v, requests %d; a refused answer set must not be dialed", f.dialed, f.requests.Load())
			}
		})
	}
	t.Run("no answers", func(t *testing.T) {
		f := newFixture(t, serveDocument(fixtureClientDoc, ""))
		f.answers = func(int32) []netip.Addr { return nil }
		_, err := f.resolver(Options{}, nil).Resolve(context.Background(), fixtureClientID)
		if !errors.Is(err, ErrUnavailable) || reason(err) != "dns" || len(f.dialed) != 0 {
			t.Fatalf("err %v dialed %v", err, f.dialed)
		}
	})
	t.Run("DNS error", func(t *testing.T) {
		f := newFixture(t, serveDocument(fixtureClientDoc, ""))
		r := f.resolver(Options{}, nil)
		r.lookup = func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("no such host") }
		_, err := r.Resolve(context.Background(), fixtureClientID)
		if !errors.Is(err, ErrUnavailable) || reason(err) != "dns" || len(f.dialed) != 0 {
			t.Fatalf("err %v dialed %v", err, f.dialed)
		}
	})
	t.Run("rebinding: the next fetch resolves again and is refused", func(t *testing.T) {
		f := newFixture(t, serveDocument(fixtureClientDoc, "no-store"))
		f.answers = func(n int32) []netip.Addr {
			if n == 1 {
				return []netip.Addr{public}
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}
		}
		r := f.resolver(Options{}, nil)
		if _, err := r.Resolve(context.Background(), fixtureClientID); err != nil {
			t.Fatalf("first resolve: %v", err)
		}
		_, err := r.Resolve(context.Background(), fixtureClientID)
		if reason(err) != "address" || len(f.dialed) != 1 || f.requests.Load() != 1 {
			t.Fatalf("second resolve err %v, dialed %v, requests %d", err, f.dialed, f.requests.Load())
		}
	})
}

// TestResolveResponsePolicy covers status, redirects, media type, encoding,
// size and timing; every refusal is a fixed class whose text names no host.
func TestResolveResponsePolicy(t *testing.T) {
	padded := func(total int) string {
		head := strings.TrimSuffix(fixtureClientDoc, "}") + `,"pad":"`
		return head + strings.Repeat("a", total-len(head)-2) + `"}`
	}
	if len(padded(maxDocumentBytes)) != maxDocumentBytes {
		t.Fatal("padding helper is off")
	}
	var redirectTarget atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirectTarget.Add(1) }))
	defer target.Close()
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}

	cases := map[string]struct {
		handler http.HandlerFunc
		class   error
		reason  string
	}{
		"exactly the cap": {serveDocument(padded(maxDocumentBytes), ""), nil, ""},
		"cap plus one":    {serveDocument(padded(maxDocumentBytes+1), ""), ErrInvalid, "size"},
		"chunked oversize": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			for range 3 {
				_, _ = w.Write([]byte(strings.Repeat(" ", maxDocumentBytes)))
				w.(http.Flusher).Flush()
			}
		}, ErrInvalid, "size"},
		"302 not followed": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/doc", http.StatusFound)
		}, ErrInvalid, "status"},
		"302 with an unparseable Location": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://%zz/")
			w.WriteHeader(http.StatusFound)
		}, ErrInvalid, "status"},
		"204": {status(http.StatusNoContent), ErrInvalid, "status"},
		"206": {status(http.StatusPartialContent), ErrInvalid, "status"},
		"404": {status(http.StatusNotFound), ErrInvalid, "status"},
		"429": {status(http.StatusTooManyRequests), ErrInvalid, "status"},
		"500": {status(http.StatusInternalServerError), ErrUnavailable, "status_5xx"},
		"text/html": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(fixtureClientDoc))
		}, ErrInvalid, "content_type"},
		"vendor json": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.example+json")
			_, _ = w.Write([]byte(fixtureClientDoc))
		}, ErrInvalid, "content_type"},
		"no content type": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte(fixtureClientDoc))
		}, ErrInvalid, "content_type"},
		"gzip": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write([]byte(fixtureClientDoc))
		}, ErrInvalid, "content_encoding"},
		"identity then gzip": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header()["Content-Encoding"] = []string{"identity", "gzip"}
			_, _ = w.Write([]byte(fixtureClientDoc))
		}, ErrInvalid, "content_encoding"},
		"oversized headers": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Pad", strings.Repeat("a", maxHeaderBytes+1))
			_, _ = w.Write([]byte(fixtureClientDoc))
		}, ErrUnavailable, "transport"},
		"invalid document": {serveDocument(`{"client_id":"https://example.com/other"}`, ""), ErrInvalid, "document_client_id"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, c.handler)
			_, err := f.resolver(Options{}, nil).Resolve(context.Background(), fixtureClientID)
			if c.class == nil {
				if err != nil {
					t.Fatalf("Resolve: %v", err)
				}
				return
			}
			if !errors.Is(err, c.class) || reason(err) != c.reason {
				t.Fatalf("err %v, want %v/%s", err, c.class, c.reason)
			}
			if strings.Contains(err.Error(), "example.com") {
				t.Errorf("error text leaks the URL: %v", err)
			}
		})
	}
	if redirectTarget.Load() != 0 {
		t.Fatalf("redirect target received %d requests", redirectTarget.Load())
	}

	// The handlers below block until the subtest ends, never on the request
	// context: a handler that returns when the client tears the connection
	// down ends the body cleanly and races the deadline
	// (TestResolveNeverParsesABodyEndedAtTheDeadline covers that).
	t.Run("slow headers time out", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		f := newFixture(t, func(http.ResponseWriter, *http.Request) { <-release })
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := f.resolver(Options{}, nil).Resolve(ctx, fixtureClientID)
		if !errors.Is(err, ErrUnavailable) || reason(err) != "timeout" || time.Since(start) > 2*time.Second {
			t.Fatalf("err %v after %v", err, time.Since(start))
		}
	})
	t.Run("slow body times out", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		f := newFixture(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"client_id":`))
			w.(http.Flusher).Flush()
			<-release
		})
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, err := f.resolver(Options{}, nil).Resolve(ctx, fixtureClientID)
		if !errors.Is(err, ErrUnavailable) || reason(err) != "timeout" {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		f := newFixture(t, func(http.ResponseWriter, *http.Request) { <-release })
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)
		_, err := f.resolver(Options{}, nil).Resolve(ctx, fixtureClientID)
		if !errors.Is(err, ErrUnavailable) || reason(err) != "cancelled" {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("untrusted certificate", func(t *testing.T) {
		f := newFixture(t, serveDocument(fixtureClientDoc, ""))
		r := f.resolver(Options{}, nil)
		r.roots = x509.NewCertPool()
		_, err := r.Resolve(context.Background(), fixtureClientID)
		if !errors.Is(err, ErrInvalid) || reason(err) != "tls" {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("certificate for another host", func(t *testing.T) {
		f := newFixture(t, serveDocument(`{"client_id":"https://other.example/doc"}`, ""))
		_, err := f.resolver(Options{}, nil).Resolve(context.Background(), "https://other.example/doc")
		if !errors.Is(err, ErrInvalid) || reason(err) != "tls" {
			t.Fatalf("err %v", err)
		}
	})
}

func TestFreshness(t *testing.T) {
	cases := []struct {
		cacheControl []string
		age          []string
		want         time.Duration
	}{
		{[]string{"public, max-age=300"}, nil, 300 * time.Second},
		{[]string{"max-age=300"}, []string{"290"}, 10 * time.Second},
		{[]string{"max-age=300"}, []string{"300"}, 0},
		{[]string{"max-age=300"}, []string{"-1"}, 0},
		{[]string{"max-age=300"}, []string{"x"}, 0},
		{[]string{"max-age=300"}, []string{""}, 0},
		{[]string{"max-age=60"}, []string{"0", "60"}, 0},
		{[]string{`max-age="60`}, nil, 0},
		{[]string{`ext="a, max-age=60"`}, nil, 0},
		{[]string{`ext="a, max-age=60, b"`}, nil, 0},
		{[]string{`ext="a, b", max-age=60`}, nil, 0},
		{[]string{"max-age=999999999999"}, nil, time.Hour},
		{[]string{"max-age=3601"}, nil, time.Hour},
		{[]string{`max-age="60"`}, nil, time.Minute},
		{[]string{`ext="a", max-age=60`}, nil, time.Minute},
		{[]string{"max-age=600", "max-age=60"}, nil, time.Minute},
		{[]string{"no-store,no-cache,max-age=0"}, nil, 0},
		{[]string{"max-age=300, no-cache"}, nil, 0},
		{[]string{"max-age=300", "no-store"}, nil, 0},
		{[]string{"max-age=0"}, nil, 0},
		{[]string{"max-age=-5"}, nil, 0},
		{[]string{"max-age=abc"}, nil, 0},
		{[]string{"public"}, nil, 0},
		{nil, nil, 0},
	}
	for _, c := range cases {
		h := http.Header{}
		for _, v := range c.cacheControl {
			h.Add("Cache-Control", v)
		}
		if c.age != nil {
			h["Age"] = c.age
		}
		if got := freshness(h); got != c.want {
			t.Errorf("freshness(%q, Age %q) = %v, want %v", c.cacheControl, c.age, got, c.want)
		}
	}
}

// TestResolveCache: only validated documents are cached, for their explicit
// freshness capped at one hour; no-store, absent freshness and failures
// always refetch, and an expired entry is never served.
func TestResolveCache(t *testing.T) {
	clock := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }

	t.Run("max-age reused until expiry", func(t *testing.T) {
		f := newFixture(t, serveDocument(fixtureClientDoc, "public, max-age=300"))
		r := f.resolver(Options{}, now)
		for range 3 {
			if _, err := r.Resolve(context.Background(), fixtureClientID); err != nil {
				t.Fatal(err)
			}
		}
		if f.requests.Load() != 1 {
			t.Fatalf("requests %d, want 1 while fresh", f.requests.Load())
		}
		clock = clock.Add(301 * time.Second)
		if _, err := r.Resolve(context.Background(), fixtureClientID); err != nil {
			t.Fatal(err)
		}
		if f.requests.Load() != 2 {
			t.Fatalf("requests %d, want a refetch after expiry", f.requests.Load())
		}
	})
	t.Run("expired entry with the host down fails, no stale fallback", func(t *testing.T) {
		var down atomic.Bool
		f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if down.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			serveDocument(fixtureClientDoc, "max-age=60")(w, r)
		})
		r := f.resolver(Options{}, now)
		if _, err := r.Resolve(context.Background(), fixtureClientID); err != nil {
			t.Fatal(err)
		}
		down.Store(true)
		clock = clock.Add(61 * time.Second)
		if _, err := r.Resolve(context.Background(), fixtureClientID); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err %v, want unavailable once expired", err)
		}
	})
	for name, cc := range map[string]string{"no-store": "no-store,no-cache,max-age=0", "absent": "", "no-cache": "max-age=600, no-cache"} {
		t.Run(name+" refetches", func(t *testing.T) {
			f := newFixture(t, serveDocument(fixtureClientDoc, cc))
			r := f.resolver(Options{}, now)
			for range 2 {
				if _, err := r.Resolve(context.Background(), fixtureClientID); err != nil {
					t.Fatal(err)
				}
			}
			if f.requests.Load() != 2 {
				t.Fatalf("requests %d, want 2", f.requests.Load())
			}
		})
	}
	t.Run("invalid documents are not cached", func(t *testing.T) {
		f := newFixture(t, serveDocument(`{"client_id":"https://example.com/other"}`, "max-age=600"))
		r := f.resolver(Options{}, now)
		for range 2 {
			if _, err := r.Resolve(context.Background(), fixtureClientID); err == nil {
				t.Fatal("invalid document accepted")
			}
		}
		if f.requests.Load() != 2 {
			t.Fatalf("requests %d, want 2", f.requests.Load())
		}
	})
	t.Run("freshness capped and entries bounded", func(t *testing.T) {
		r := New(Options{})
		r.now = now
		for i := range cacheEntries + 10 {
			r.store(fmt.Sprintf("https://c%d.example/doc", i), Document{}, clock.Add(time.Hour))
		}
		if n := len(r.cache); n > cacheEntries {
			t.Fatalf("cache holds %d entries, bound %d", n, cacheEntries)
		}
		f := newFixture(t, serveDocument(fixtureClientDoc, "max-age=999999"))
		capped := f.resolver(Options{}, now)
		if _, err := capped.Resolve(context.Background(), fixtureClientID); err != nil {
			t.Fatal(err)
		}
		if got := capped.cache[fixtureClientID].expires.Sub(clock); got != maxFreshness {
			t.Fatalf("cached for %v, want %v", got, maxFreshness)
		}
	})
}

// TestResolveConcurrencyBound: at most four fetches run at once; the fifth
// fails at once instead of queueing.
func TestResolveConcurrencyBound(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	ready := make(chan struct{}, maxConcurrent)
	var held atomic.Int32
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if held.Add(1) <= maxConcurrent {
			ready <- struct{}{}
			<-release
		}
		serveDocument(fixtureClientDoc, "")(w, r)
	})
	// Registered after the fixture, so it runs before the server closes, on
	// every exit.
	t.Cleanup(unblock)
	r := f.resolver(Options{}, nil)
	var done sync.WaitGroup
	errs := make(chan error, maxConcurrent)
	for range maxConcurrent {
		done.Go(func() {
			_, err := r.Resolve(context.Background(), fixtureClientID)
			errs <- err
		})
	}
	for range maxConcurrent {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("the first four fetches did not reach the server")
		}
	}
	start := time.Now()
	_, err := r.Resolve(context.Background(), fixtureClientID)
	if !errors.Is(err, ErrUnavailable) || reason(err) != "saturated" || time.Since(start) > time.Second {
		t.Fatalf("fifth fetch: err %v after %v, want an immediate saturated refusal", err, time.Since(start))
	}
	unblock()
	done.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("in-flight fetch: %v", err)
		}
	}
	if _, err := r.Resolve(context.Background(), fixtureClientID); err != nil {
		t.Fatalf("slots not released: %v", err)
	}
}
