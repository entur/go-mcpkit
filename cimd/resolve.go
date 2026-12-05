package cimd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Local policy, narrower than the draft (ADR 0006).
const (
	maxDocumentBytes = 5 << 10
	maxHeaderBytes   = 16 << 10
	fetchTimeout     = 3 * time.Second
	connectTimeout   = 2 * time.Second
	maxConcurrent    = 4
	cacheEntries     = 64
	maxFreshness     = time.Hour
	userAgent        = "oauth-client-id-metadata-document-fetcher"
)

// Options configure a Resolver. The zero value is valid.
type Options struct {
	// DenyHosts are host names a client ID may not use, compared without
	// regard to letter case: a host lists its own public names. It refuses
	// exactly those names; another public name for the same server is not
	// covered.
	DenyHosts []string
}

// Resolver fetches and caches validated documents. It is safe for
// concurrent use.
type Resolver struct {
	deny []string

	// Seams set only by this package's tests.
	lookup func(ctx context.Context, name string) ([]netip.Addr, error)
	dial   func(ctx context.Context, network, address string) (net.Conn, error)
	roots  *x509.CertPool
	now    func() time.Time

	slots chan struct{}

	mu    sync.Mutex
	cache map[string]cacheEntry
}

type cacheEntry struct {
	doc     Document
	expires time.Time
}

// New returns a Resolver. It makes no request until the first Resolve.
func New(opts Options) *Resolver {
	deny := make([]string, len(opts.DenyHosts))
	for i, h := range opts.DenyHosts {
		deny[i] = strings.ToLower(h)
	}
	return &Resolver{
		deny: deny,
		lookup: func(ctx context.Context, name string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", name)
		},
		dial:  (&net.Dialer{}).DialContext,
		now:   time.Now,
		slots: make(chan struct{}, maxConcurrent),
		cache: map[string]cacheEntry{},
	}
}

// Resolve returns the validated document of clientID. An error wraps
// ErrInvalid or ErrUnavailable (errors.Is); its text names a fixed reason and
// never the ID, a host name, a body or an upstream error. A fresh cached
// document is returned without I/O; otherwise the fetch needs one of four
// slots and fails at once when none is free.
func (r *Resolver) Resolve(ctx context.Context, clientID string) (Document, error) {
	u, ok := parseClientID(clientID)
	if !ok {
		return Document{}, invalid("client_id_grammar")
	}
	host := strings.ToLower(u.Hostname())
	if slices.Contains(r.deny, host) {
		return Document{}, invalid("denied_host")
	}
	if doc, ok := r.cached(clientID); ok {
		return doc, nil
	}
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	default:
		return Document{}, unavailable("saturated")
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	doc, ttl, err := r.fetch(ctx, host, clientID)
	if err != nil {
		return Document{}, err
	}
	if ttl > 0 {
		r.store(clientID, doc, r.now().Add(ttl))
	}
	return doc, nil
}

func (r *Resolver) cached(clientID string) (Document, bool) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.cache[clientID]
	if !ok {
		return Document{}, false
	}
	if !now.Before(e.expires) {
		delete(r.cache, clientID)
		return Document{}, false
	}
	return e.doc, true
}

// store keeps at most cacheEntries documents: when full it drops expired
// entries, then any.
func (r *Resolver) store(clientID string, doc Document, expires time.Time) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.cache[clientID]; !ok && len(r.cache) >= cacheEntries {
		for k, e := range r.cache {
			if !now.Before(e.expires) {
				delete(r.cache, k)
			}
		}
		for k := range r.cache {
			if len(r.cache) < cacheEntries {
				break
			}
			delete(r.cache, k)
		}
	}
	r.cache[clientID] = cacheEntry{doc: doc, expires: expires}
}

// Dial refusals, told apart by classify through the url.Error chain.
var (
	errDialPolicy = errors.New("address refused")
	errDialDNS    = errors.New("lookup failed")
)

// fetch makes one GET of clientID through a transport built for it and
// closed after it: no proxy, redirect, cookie, compression, HTTP/2 or
// connection reuse, and no instrumentation, since a client span would export
// the URL with its query.
func (r *Resolver) fetch(ctx context.Context, host, clientID string) (Document, time.Duration, error) {
	transport := &http.Transport{
		DialContext:            r.dialer(host),
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: r.roots},
		TLSHandshakeTimeout:    fetchTimeout,
		MaxResponseHeaderBytes: maxHeaderBytes,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		// An empty map disables HTTP/2.
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clientID, http.NoBody)
	if err != nil {
		return Document{}, 0, invalid("client_id_grammar")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	// RoundTrip, not a Client: a Client parses Location before any redirect
	// policy runs, and nothing here follows a redirect.
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return Document{}, 0, classify(err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode >= 500 && resp.StatusCode <= 599:
		return Document{}, 0, unavailable("status_5xx")
	default:
		return Document{}, 0, invalid("status")
	}
	for _, field := range resp.Header.Values("Content-Encoding") {
		for enc := range strings.SplitSeq(field, ",") {
			if enc = strings.TrimSpace(enc); enc != "" && !strings.EqualFold(enc, "identity") {
				return Document{}, 0, invalid("content_encoding")
			}
		}
	}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return Document{}, 0, invalid("content_type")
	}
	if resp.ContentLength > maxDocumentBytes {
		return Document{}, 0, invalid("size")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes+1))
	// A body read across the deadline or a cancellation is never a document,
	// whatever the read returned: closing the connection sends close_notify,
	// and a server that answers it by ending a chunked body hands the pending
	// read a clean io.EOF on a truncated body.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Document{}, 0, classify(ctxErr)
	}
	if err != nil {
		return Document{}, 0, classify(err)
	}
	if len(body) > maxDocumentBytes {
		return Document{}, 0, invalid("size")
	}
	doc, err := Parse(clientID, body)
	if err != nil {
		return Document{}, 0, err
	}
	return doc, freshness(resp.Header), nil
}

// dialer resolves host once as an absolute name, so that no search suffix
// applies, refuses the whole answer if any address is not public, and dials
// only the validated addresses on 443, IPv4 first. TLS then verifies host,
// the name in the client ID.
//
// http.Transport dials without the request's deadline, so the dialer sets its
// own budget for DNS and connecting and divides what is left among the
// addresses left: one dead address cannot use the whole budget.
func (r *Resolver) dialer(host string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, _, address string) (net.Conn, error) {
		h, port, err := net.SplitHostPort(address)
		if err != nil || !strings.EqualFold(h, host) || port != "443" {
			return nil, errDialPolicy
		}
		ctx, cancel := context.WithTimeout(ctx, connectTimeout)
		defer cancel()
		ips, err := r.lookup(ctx, host+".")
		if err != nil || len(ips) == 0 {
			return nil, errDialDNS
		}
		if slices.ContainsFunc(ips, func(ip netip.Addr) bool { return !public(ip) }) {
			return nil, errDialPolicy
		}
		ips = slices.Clone(ips)
		slices.SortStableFunc(ips, func(a, b netip.Addr) int {
			switch {
			case a.Is4() && !b.Is4():
				return -1
			case !a.Is4() && b.Is4():
				return 1
			}
			return 0
		})
		deadline, _ := ctx.Deadline()
		var lastErr error
		for n, ip := range ips {
			attempt, stop := context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(ips)-n))
			conn, err := r.dial(attempt, "tcp", net.JoinHostPort(ip.String(), "443"))
			stop()
			if err == nil {
				return conn, nil
			}
			lastErr = err
			if ctx.Err() != nil {
				break
			}
		}
		return nil, lastErr
	}
}

// public reports whether ip may be dialed as a public destination: IPv4
// global unicast or 2000::/3, and none of unspecified, loopback, private,
// link-local, multicast, IPv4-mapped IPv6, shared, documentation, benchmark,
// reserved, transition or translation space.
func public(ip netip.Addr) bool {
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.Is4In6() {
		return false
	}
	for _, p := range [...]string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "2001::/23", "2001:db8::/32",
		"2002::/16", "3fff::/20",
	} {
		if netip.MustParsePrefix(p).Contains(ip) {
			return false
		}
	}
	return ip.Is4() || netip.MustParsePrefix("2000::/3").Contains(ip)
}

// classify maps a transport or read error to a fixed class and reason.
func classify(err error) error {
	var certErr *tls.CertificateVerificationError
	var netErr net.Error
	switch {
	case errors.Is(err, errDialPolicy):
		return invalid("address")
	case errors.Is(err, errDialDNS):
		return unavailable("dns")
	case errors.As(err, &certErr):
		return invalid("tls")
	case errors.Is(err, context.Canceled):
		return unavailable("cancelled")
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return unavailable("timeout")
	}
	return unavailable("transport")
}

// freshness is how long a validated document may be reused: the shortest
// max-age over all Cache-Control lines (a number in one pair of quotes is
// accepted), less Age, capped at one hour. It is zero with no-store or
// no-cache, without a max-age, with a max-age or Age that is not a
// non-negative number (an empty Age is not an absent one), with more than one
// Age, with a Cache-Control whose quoting is ambiguous, or when no lifetime
// remains.
func freshness(h http.Header) time.Duration {
	maxAge := int64(-1)
	for _, line := range h.Values("Cache-Control") {
		for directive := range strings.SplitSeq(line, ",") {
			// An odd number of quotes means a comma fell inside a quoted
			// value; the directives cannot be told apart.
			if strings.Count(directive, `"`)%2 != 0 {
				return 0
			}
			name, value, _ := strings.Cut(strings.TrimSpace(directive), "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "no-store", "no-cache":
				return 0
			case "max-age":
				value = strings.TrimSpace(value)
				if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
					value = value[1 : len(value)-1]
				}
				n, err := strconv.ParseInt(value, 10, 64)
				if err != nil || n < 0 {
					return 0
				}
				if maxAge < 0 || n < maxAge {
					maxAge = n
				}
			}
		}
	}
	if ages := h.Values("Age"); len(ages) > 0 && maxAge > 0 {
		age, err := strconv.ParseInt(strings.TrimSpace(ages[0]), 10, 64)
		if err != nil || age < 0 || len(ages) > 1 {
			return 0
		}
		maxAge -= age
	}
	if maxAge <= 0 {
		return 0
	}
	return time.Duration(min(maxAge, int64(maxFreshness/time.Second))) * time.Second
}
