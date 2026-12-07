// Package cimd resolves OAuth Client ID Metadata Documents
// (draft-ietf-oauth-client-id-metadata-document-00): a client uses an HTTPS
// URL as its client_id, and the authorization server fetches the JSON
// document at that URL to learn the client's redirect URIs.
//
// The fetch goes to a host the caller chooses, so a Resolver dials only
// public addresses, pins the validated addresses for the connection and
// bounds time, size and concurrency. A Document only narrows a host's own
// redirect policy; it authenticates no application. The decision is ADR 0006.
package cimd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxClientIDBytes = 512
	maxRedirectURIs  = 32
)

// Refusal classes. Every error Resolve and Parse return wraps one of them.
var (
	ErrInvalid     = errors.New("cimd: client metadata document not usable")
	ErrUnavailable = errors.New("cimd: client metadata document temporarily unavailable")
)

// resolveError is a refusal class with a fixed reason. It never carries a
// URL, a body or an upstream error: a url.Error renders the client ID,
// query included.
type resolveError struct {
	class  error
	reason string
}

func (e *resolveError) Error() string { return e.class.Error() + " (" + e.reason + ")" }
func (e *resolveError) Unwrap() error { return e.class }

func invalid(reason string) error     { return &resolveError{ErrInvalid, reason} }
func unavailable(reason string) error { return &resolveError{ErrUnavailable, reason} }

// IsClientID reports whether raw selects CIMD: it begins with https:// in any
// letter case, so that an upper-case scheme is refused by ValidClientID
// rather than treated as another kind of ID.
func IsClientID(raw string) bool {
	const prefix = "https://"
	return len(raw) >= len(prefix) && strings.EqualFold(raw[:len(prefix)], prefix)
}

// ValidClientID reports whether raw passes the identifier grammar. It touches
// no network.
func ValidClientID(raw string) bool {
	_, ok := parseClientID(raw)
	return ok
}

// parseClientID applies the identifier grammar: at most 512 bytes of
// printable ASCII without space, backslash or '#'; the exact prefix
// https://; no userinfo; a DNS host name with a dot and no empty label (no
// IP literal, no name under .localhost, no trailing dot); no port or exactly :443; a path other than
// "/" with no "." or ".." segment, literal or percent-encoded. The ID is
// never normalised.
func parseClientID(raw string) (*url.URL, bool) {
	if len(raw) > maxClientIDBytes || !strings.HasPrefix(raw, "https://") {
		return nil, false
	}
	for i := range len(raw) {
		if b := raw[i]; b <= ' ' || b >= 0x7f || b == '\\' || b == '#' {
			return nil, false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return nil, false
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, false
	}
	host := strings.ToLower(u.Hostname())
	if strings.ContainsAny(host, "%[]:") || !strings.Contains(host, ".") || slices.Contains(strings.Split(host, "."), "") ||
		strings.HasSuffix(host, ".localhost") {
		return nil, false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil, false
	}
	path := u.EscapedPath()
	if path == "" || path == "/" {
		return nil, false
	}
	for seg := range strings.SplitSeq(path, "/") {
		dec, err := url.PathUnescape(seg)
		if err != nil || dec == "." || dec == ".." {
			return nil, false
		}
	}
	return u, true
}

// Document is a validated metadata document. Its fields are private: a host
// can only ask whether a redirect URI is registered, and cannot alter a
// cached document.
type Document struct {
	redirectURIs []string
}

// Parse validates body as the metadata document of clientID, by the rules of
// ADR 0006 "Document", and returns it. It touches no network and does not
// check the identifier grammar; Resolve calls it on what it fetched. A host
// uses it in tests, to stand in for Resolve. An error wraps ErrInvalid.
func Parse(clientID string, body []byte) (Document, error) {
	// encoding/json replaces invalid UTF-8 instead of refusing it.
	if !utf8.Valid(body) {
		return Document{}, invalid("document_utf8")
	}
	fields, ok := jsonObject(body)
	if !ok {
		return Document{}, invalid("document_json")
	}
	// A case variant of a recognised member makes the document ambiguous.
	recognised := []string{
		"client_id", "client_name", "redirect_uris", "token_endpoint_auth_method",
		"grant_types", "response_types", "client_secret", "client_secret_expires_at",
	}
	for name := range fields {
		for _, m := range recognised {
			if name != m && strings.EqualFold(name, m) {
				return Document{}, invalid("document_member_case")
			}
		}
	}
	if id, ok := jsonString(fields["client_id"]); !ok || id != clientID {
		return Document{}, invalid("document_client_id")
	}
	if name, ok := jsonString(fields["client_name"]); !ok || strings.TrimSpace(name) == "" {
		return Document{}, invalid("document_client_name")
	}
	uris, ok := jsonStrings(fields["redirect_uris"])
	if !ok || len(uris) == 0 || len(uris) > maxRedirectURIs || slices.Contains(uris, "") {
		return Document{}, invalid("document_redirect_uris")
	}
	if method, ok := jsonString(fields["token_endpoint_auth_method"]); !ok || method != "none" {
		return Document{}, invalid("document_auth_method")
	}
	if _, ok := fields["client_secret"]; ok {
		return Document{}, invalid("document_shared_secret")
	}
	if _, ok := fields["client_secret_expires_at"]; ok {
		return Document{}, invalid("document_shared_secret")
	}
	for member, required := range map[string]string{"grant_types": "authorization_code", "response_types": "code"} {
		if raw, ok := fields[member]; ok {
			if values, ok := jsonStrings(raw); !ok || !slices.Contains(values, required) {
				return Document{}, invalid("document_" + member)
			}
		}
	}
	return Document{redirectURIs: uris}, nil
}

// jsonObject decodes raw as exactly one JSON object with no repeated member
// name and nothing after it. Member values are kept undecoded.
func jsonObject(raw []byte) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, _ := tok.(string)
		if _, dup := out[key]; dup {
			return nil, false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		out[key] = v
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, false
	}
	_, err := dec.Token()
	return out, errors.Is(err, io.EOF)
}

// jsonString reads raw as a JSON string; absent, null or another type is
// false.
func jsonString(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	return s, json.Unmarshal(raw, &s) == nil
}

// jsonStrings reads raw as a JSON array of strings; absent, null, another
// type or a non-string element is false.
func jsonStrings(raw json.RawMessage) ([]string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := jsonString(item)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// Registered reports whether requested is one of d's redirect URIs: equal to
// one exactly, or, when both are loopback redirect URIs, equal in every
// component except the port (RFC 8252 §7.3). A requested URI that does not
// parse, or has userinfo, a '#' or a backslash, is never registered, nor is a
// loopback URI on either side whose port is present but not 1 to 65535.
func (d Document) Registered(requested string) bool {
	if strings.ContainsAny(requested, "#\\") {
		return false
	}
	u, err := url.Parse(requested)
	if err != nil || u.User != nil {
		return false
	}
	loop := loopback(u)
	if loop && !validPort(u) {
		return false
	}
	for _, r := range d.redirectURIs {
		if r == requested || loop && samePortless(u, r) {
			return true
		}
	}
	return false
}

// loopback reports whether u is an RFC 8252 loopback redirect URI. The host
// spelling is compared without case folding.
func loopback(u *url.URL) bool {
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return u.Scheme == "http" && u.Opaque == ""
	}
	return false
}

// validPort reports whether u omits its port or gives one from 1 to 65535.
// An empty port (host:) is not an omitted one.
func validPort(u *url.URL) bool {
	p := u.Port()
	if p == "" {
		return !strings.HasSuffix(u.Host, ":")
	}
	n, err := strconv.ParseUint(p, 10, 16)
	return err == nil && n != 0
}

// samePortless reports whether registered is a loopback redirect URI equal
// to the loopback URI u in host, escaped path, query and the presence of a
// '?'.
func samePortless(u *url.URL, registered string) bool {
	if strings.ContainsAny(registered, "#\\") {
		return false
	}
	r, err := url.Parse(registered)
	if err != nil || r.User != nil || !loopback(r) || !validPort(r) {
		return false
	}
	return r.Hostname() == u.Hostname() && r.EscapedPath() == u.EscapedPath() &&
		r.RawQuery == u.RawQuery && r.ForceQuery == u.ForceQuery
}
