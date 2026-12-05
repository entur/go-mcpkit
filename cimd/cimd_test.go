package cimd

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

// Public client metadata documents, verbatim as fetched 2026-10-18.
const (
	claudeCodeClientID = "https://claude.ai/oauth/claude-code-client-metadata"
	claudeCodeDocument = `{"client_id":"https://claude.ai/oauth/claude-code-client-metadata","client_name":"Claude Code","client_uri":"https://claude.ai","redirect_uris":["http://localhost/callback","http://127.0.0.1/callback"],"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"none"}`
	hostedClaudeID     = "https://claude.ai/oauth/mcp-oauth-client-metadata"
	hostedClaudeDoc    = `{"client_id":"https://claude.ai/oauth/mcp-oauth-client-metadata","client_name":"Claude","client_uri":"https://claude.ai","redirect_uris":["https://claude.ai/api/mcp/auth_callback"],"grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:jwt-bearer"],"response_types":["code"],"token_endpoint_auth_method":"none"}`
	vscodeClientID     = "https://vscode.dev/oauth/client-metadata.json"
	vscodeDocument     = `{"client_name":"Visual Studio Code","logo_uri":"https://code.visualstudio.com/assets/branding/code-stable.png","grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:device_code"],"response_types":["code"],"token_endpoint_auth_method":"none","application_type":"native","client_id":"https://vscode.dev/oauth/client-metadata.json","client_uri":"https://vscode.dev/product","redirect_uris":["http://127.0.0.1:33418/","https://vscode.dev/redirect"]}`
	fixtureClientID    = "https://example.com/oauth/client.json"
	fixtureClientDoc   = `{"client_id":"https://example.com/oauth/client.json","client_name":"Fixture","redirect_uris":["http://127.0.0.1/callback"],"token_endpoint_auth_method":"none"}`
)

// reason returns the fixed reason of an error from this package.
func reason(err error) string {
	var e *resolveError
	if errors.As(err, &e) {
		return e.reason
	}
	return ""
}

func TestIsClientID(t *testing.T) {
	for raw, want := range map[string]bool{
		claudeCodeClientID:    true,
		"HTTPS://claude.ai/x": true,
		"Https://x":           true,
		"https://":            true,
		"opaque-client":       false,
		"":                    false,
		"http://claude.ai/x":  false,
		"urn:example:client":  false,
		"https:/claude.ai/x":  false,
	} {
		if got := IsClientID(raw); got != want {
			t.Errorf("IsClientID(%q) = %v, want %v", raw, got, want)
		}
	}
}

// TestValidClientID pins the identifier grammar: lower-case https://, a DNS
// host with a dot, port 443 only, a path other than "/", no userinfo,
// fragment, dot segment, space, control or backslash. Queries are allowed.
func TestValidClientID(t *testing.T) {
	valid := []string{
		claudeCodeClientID, hostedClaudeID, vscodeClientID,
		"https://client.example:443/doc",
		"https://client.example/doc?v=2",
		"https://client.example/doc?",
		"https://client.example/a/b.json",
		"https://Client.Example/doc",
		"https://client.example/" + strings.Repeat("a", maxClientIDBytes-len("https://client.example/")),
	}
	for _, raw := range valid {
		if !ValidClientID(raw) {
			t.Errorf("ValidClientID(%q) = false, want true", raw)
		}
	}
	invalid := []string{
		"",
		"http://client.example/doc",
		"HTTPS://client.example/doc",
		"Https://client.example/doc",
		"https://client.example",
		"https://client.example/",
		"https://client.example/./doc",
		"https://client.example/a/../doc",
		"https://client.example/a/%2e%2e/doc",
		"https://client.example/a/%2E/doc",
		"https://client.example/doc#",
		"https://client.example/doc#frag",
		"https://user@client.example/doc",
		"https://claude.ai@evil.example/doc",
		"https://user:pass@client.example/doc",
		"https://client.example:8443/doc",
		"https://client.example:0443/doc",
		"https://client.example:/doc",
		"https://127.0.0.1/doc",
		"https://[::1]/doc",
		"https://[2607:6bc0::10]/doc",
		"https://localhost/doc",
		"https://app.localhost/doc",
		"https://intranet/doc",
		"https://client.example./doc",
		"https://.client.example/doc",
		"https://client..example/doc",
		"https://client.example/do c",
		"https://client.example/doc\\x",
		"https://client.example/doc\x00",
		"https://client.example/doc\x7f",
		"https://client.example/dóc",
		"https://client.example/%zz",
		"https://client.example/" + strings.Repeat("a", maxClientIDBytes),
	}
	for _, raw := range invalid {
		if ValidClientID(raw) {
			t.Errorf("ValidClientID(%q) = true, want false", raw)
		}
	}
}

func TestParseLiveDocuments(t *testing.T) {
	for _, c := range []struct {
		id, doc string
		want    []string
	}{
		{claudeCodeClientID, claudeCodeDocument, []string{"http://localhost/callback", "http://127.0.0.1/callback"}},
		{hostedClaudeID, hostedClaudeDoc, []string{"https://claude.ai/api/mcp/auth_callback"}},
		{vscodeClientID, vscodeDocument, []string{"http://127.0.0.1:33418/", "https://vscode.dev/redirect"}},
	} {
		doc, err := Parse(c.id, []byte(c.doc))
		if err != nil {
			t.Fatalf("%s: %v", c.id, err)
		}
		if strings.Join(doc.redirectURIs, " ") != strings.Join(c.want, " ") {
			t.Errorf("%s: redirect_uris %v, want %v", c.id, doc.redirectURIs, c.want)
		}
	}
}

// TestParseRefusals covers the strict member policy: invalid UTF-8,
// duplicates and case variants of recognised members in either order,
// required members missing, null or mistyped, shared secrets, non-objects and
// trailing data.
func TestParseRefusals(t *testing.T) {
	const id = fixtureClientID
	base := map[string]string{
		"client_id":                  `"` + id + `"`,
		"client_name":                `"Fixture"`,
		"redirect_uris":              `["http://127.0.0.1/callback"]`,
		"token_endpoint_auth_method": `"none"`,
	}
	doc := func(mutate func(m map[string]string), extra ...string) string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		if mutate != nil {
			mutate(m)
		}
		var parts []string
		for _, k := range []string{"client_id", "client_name", "redirect_uris", "token_endpoint_auth_method", "grant_types", "response_types", "client_secret", "client_secret_expires_at", "logo_uri"} {
			if v, ok := m[k]; ok {
				parts = append(parts, fmt.Sprintf("%q:%s", k, v))
			}
		}
		parts = append(parts, extra...)
		return "{" + strings.Join(parts, ",") + "}"
	}
	if _, err := Parse(id, []byte(doc(nil))); err != nil {
		t.Fatalf("base document refused: %v", err)
	}
	if _, err := Parse(id, []byte(doc(func(m map[string]string) {
		m["grant_types"] = `["authorization_code","urn:ietf:params:oauth:grant-type:jwt-bearer"]`
		m["response_types"] = `["code","token"]`
		m["logo_uri"] = `"https://client.example/logo.png"`
	}, `"application_type":"native"`, `"jwks_uri":"https://10.0.0.1/jwks"`))); err != nil {
		t.Fatalf("extensions must be ignored: %v", err)
	}
	cases := map[string]struct {
		body   string
		reason string
	}{
		"invalid UTF-8 in client_name":     {doc(func(m map[string]string) { m["client_name"] = "\"Fixture\xff\"" }), "document_utf8"},
		"invalid UTF-8 in ignored member":  {doc(nil, "\"logo\":\"\xc3\x28\""), "document_utf8"},
		"duplicate client_id, wrong first": {`{"client_id":"https://wrong.example/x","client_id":"` + id + `","client_name":"F","redirect_uris":["http://127.0.0.1/callback"],"token_endpoint_auth_method":"none"}`, "document_json"},
		"duplicate client_id, wrong last":  {`{"client_id":"` + id + `","client_id":"https://wrong.example/x","client_name":"F","redirect_uris":["http://127.0.0.1/callback"],"token_endpoint_auth_method":"none"}`, "document_json"},
		"duplicate redirect_uris":          {doc(nil, `"redirect_uris":["https://evil.example/cb"]`), "document_json"},
		"case variant after canonical":     {doc(nil, `"Client_ID":"https://wrong.example/x"`), "document_member_case"},
		"case variant before canonical":    {`{"CLIENT_ID":"https://wrong.example/x",` + strings.TrimPrefix(doc(nil), "{"), "document_member_case"},
		"case variant alone":               {doc(func(m map[string]string) { delete(m, "client_id") }, `"Client_Id":"`+id+`"`), "document_member_case"},
		"case variant of auth method":      {doc(nil, `"Token_Endpoint_Auth_Method":"client_secret_basic"`), "document_member_case"},
		"case variant of client_secret":    {doc(nil, `"Client_Secret":"s"`), "document_member_case"},
		"trailing value":                   {doc(nil) + `{}`, "document_json"},
		"trailing garbage":                 {doc(nil) + `x`, "document_json"},
		"array":                            {`[` + doc(nil) + `]`, "document_json"},
		"null":                             {`null`, "document_json"},
		"string":                           {`"` + id + `"`, "document_json"},
		"invalid JSON":                     {`{"client_id":`, "document_json"},
		"empty":                            {``, "document_json"},
		"client_id missing":                {doc(func(m map[string]string) { delete(m, "client_id") }), "document_client_id"},
		"client_id null":                   {doc(func(m map[string]string) { m["client_id"] = `null` }), "document_client_id"},
		"client_id number":                 {doc(func(m map[string]string) { m["client_id"] = `1` }), "document_client_id"},
		"client_id trailing slash":         {doc(func(m map[string]string) { m["client_id"] = `"` + id + `/"` }), "document_client_id"},
		"client_id other case":             {doc(func(m map[string]string) { m["client_id"] = `"https://EXAMPLE.com/oauth/client.json"` }), "document_client_id"},
		"client_name missing":              {doc(func(m map[string]string) { delete(m, "client_name") }), "document_client_name"},
		"client_name null":                 {doc(func(m map[string]string) { m["client_name"] = `null` }), "document_client_name"},
		"client_name blank":                {doc(func(m map[string]string) { m["client_name"] = `"  "` }), "document_client_name"},
		"client_name number":               {doc(func(m map[string]string) { m["client_name"] = `7` }), "document_client_name"},
		"redirect_uris missing":            {doc(func(m map[string]string) { delete(m, "redirect_uris") }), "document_redirect_uris"},
		"redirect_uris null":               {doc(func(m map[string]string) { m["redirect_uris"] = `null` }), "document_redirect_uris"},
		"redirect_uris empty":              {doc(func(m map[string]string) { m["redirect_uris"] = `[]` }), "document_redirect_uris"},
		"redirect_uris string":             {doc(func(m map[string]string) { m["redirect_uris"] = `"http://127.0.0.1/callback"` }), "document_redirect_uris"},
		"redirect_uris non-string item":    {doc(func(m map[string]string) { m["redirect_uris"] = `["http://127.0.0.1/callback",1]` }), "document_redirect_uris"},
		"redirect_uris empty item":         {doc(func(m map[string]string) { m["redirect_uris"] = `[""]` }), "document_redirect_uris"},
		"redirect_uris too many": {doc(func(m map[string]string) {
			m["redirect_uris"] = `[` + strings.Repeat(`"http://127.0.0.1/cb",`, maxRedirectURIs) + `"http://127.0.0.1/cb"]`
		}), "document_redirect_uris"},
		"auth method missing":             {doc(func(m map[string]string) { delete(m, "token_endpoint_auth_method") }), "document_auth_method"},
		"auth method client_secret_basic": {doc(func(m map[string]string) { m["token_endpoint_auth_method"] = `"client_secret_basic"` }), "document_auth_method"},
		"auth method client_secret_post":  {doc(func(m map[string]string) { m["token_endpoint_auth_method"] = `"client_secret_post"` }), "document_auth_method"},
		"auth method client_secret_jwt":   {doc(func(m map[string]string) { m["token_endpoint_auth_method"] = `"client_secret_jwt"` }), "document_auth_method"},
		"auth method private_key_jwt":     {doc(func(m map[string]string) { m["token_endpoint_auth_method"] = `"private_key_jwt"` }), "document_auth_method"},
		"auth method null":                {doc(func(m map[string]string) { m["token_endpoint_auth_method"] = `null` }), "document_auth_method"},
		"client_secret present":           {doc(func(m map[string]string) { m["client_secret"] = `"s3cret"` }), "document_shared_secret"},
		"client_secret null":              {doc(func(m map[string]string) { m["client_secret"] = `null` }), "document_shared_secret"},
		"client_secret_expires_at":        {doc(func(m map[string]string) { m["client_secret_expires_at"] = `0` }), "document_shared_secret"},
		"grant_types without code":        {doc(func(m map[string]string) { m["grant_types"] = `["refresh_token"]` }), "document_grant_types"},
		"grant_types null":                {doc(func(m map[string]string) { m["grant_types"] = `null` }), "document_grant_types"},
		"grant_types string":              {doc(func(m map[string]string) { m["grant_types"] = `"authorization_code"` }), "document_grant_types"},
		"response_types without code":     {doc(func(m map[string]string) { m["response_types"] = `["token"]` }), "document_response_types"},
	}
	for name, c := range cases {
		_, err := Parse(id, []byte(c.body))
		if !errors.Is(err, ErrInvalid) || reason(err) != c.reason {
			t.Errorf("%s: err %v, want reason %q", name, err, c.reason)
		}
	}
}

// TestRegistered pins the redirect comparison: exact match, or a loopback
// match where only the port differs, and a loopback port that is present
// must be 1 to 65535 on either side.
func TestRegistered(t *testing.T) {
	claudeCode := []string{"http://localhost/callback", "http://127.0.0.1/callback"}
	vscode := []string{"http://127.0.0.1:33418/", "https://vscode.dev/redirect"}
	cases := []struct {
		registered []string
		requested  string
		want       bool
	}{
		{claudeCode, "http://localhost:3118/callback", true},
		{claudeCode, "http://127.0.0.1:51234/callback", true},
		{claudeCode, "http://localhost/callback", true},
		{claudeCode, "http://localhost:1/callback", true},
		{claudeCode, "http://localhost:65535/callback", true},
		{[]string{"http://[::1]/callback"}, "http://[::1]:4000/callback", true},
		{vscode, "http://127.0.0.1:51234/", true},
		{vscode, "http://127.0.0.1:33418/", true},
		{vscode, "https://vscode.dev/redirect", true},
		{[]string{"https://claude.ai/api/mcp/auth_callback"}, "https://claude.ai/api/mcp/auth_callback", true},
		{[]string{"http://127.0.0.1/cb?x=1"}, "http://127.0.0.1:9/cb?x=1", true},

		{[]string{"http://localhost/callback"}, "http://127.0.0.1:3118/callback", false},
		{[]string{"http://127.0.0.1/callback"}, "http://localhost:3118/callback", false},
		{[]string{"http://127.0.0.1/callback"}, "http://[::1]:3118/callback", false},
		{claudeCode, "http://localhost:3118/callback/", false},
		{claudeCode, "http://localhost:3118/other", false},
		{vscode, "http://127.0.0.1:51234", false},
		{claudeCode, "http://localhost:3118/callback?x=1", false},
		{claudeCode, "http://localhost:3118/callback?", false},
		{[]string{"http://127.0.0.1/cb?"}, "http://127.0.0.1:9/cb", false},
		{claudeCode, "http://user:pass@localhost:3118/callback", false},
		{claudeCode, "http://user@localhost:3118/callback", false},
		{[]string{"http://user@localhost/callback"}, "http://user@localhost:3118/callback", false},
		{claudeCode, "http://localhost:3118/callback#", false},
		{claudeCode, "http://localhost:3118/callback#x", false},
		{[]string{"http://localhost/callback#"}, "http://localhost:3118/callback#", false},
		{[]string{"http://localhost/callback#"}, "http://localhost/callback#", false},
		{[]string{"http://u@localhost/callback"}, "http://u@localhost/callback", false},
		{[]string{`http://localhost/a\b`}, `http://localhost/a\b`, false},
		{[]string{"http://localhost/%zz"}, "http://localhost/%zz", false},
		{claudeCode, "http://localhost:3118/call%62ack", false},
		{[]string{"https://claude.ai/api/mcp/auth_callback"}, "https://claude.ai:443/api/mcp/auth_callback", false},
		{[]string{"https://claude.ai/api/mcp/auth_callback"}, "https://claude.com/api/mcp/auth_callback", false},
		{[]string{"https://chatgpt.com/connector/oauth/"}, "https://chatgpt.com/connector/oauth/abc", false},
		{[]string{"https://vscode.dev/redirect"}, "http://127.0.0.1:3/redirect", false},
		{[]string{"http://127.0.0.1/callback"}, "https://127.0.0.1/callback", false},
		{nil, "http://localhost:3118/callback", false},

		// A loopback port outside 1-65535, or empty, never matches.
		{claudeCode, "http://localhost:0/callback", false},
		{claudeCode, "http://localhost:65536/callback", false},
		{claudeCode, "http://localhost:99999999999999999999/callback", false},
		{claudeCode, "http://localhost:/callback", false},
		{[]string{"http://[::1]/callback"}, "http://[::1]:/callback", false},
		{[]string{"http://127.0.0.1:0/cb"}, "http://127.0.0.1:0/cb", false},
		{[]string{"http://127.0.0.1:65536/cb"}, "http://127.0.0.1:65536/cb", false},
		{[]string{"http://127.0.0.1:/cb"}, "http://127.0.0.1:/cb", false},
		{[]string{"http://127.0.0.1:0/cb"}, "http://127.0.0.1:5000/cb", false},
		{[]string{"http://127.0.0.1:/cb"}, "http://127.0.0.1/cb", false},
		{[]string{"http://127.0.0.1:65536/cb"}, "http://127.0.0.1/cb", false},
	}
	for _, c := range cases {
		if got := (Document{redirectURIs: c.registered}).Registered(c.requested); got != c.want {
			t.Errorf("%v.Registered(%q) = %v, want %v", c.registered, c.requested, got, c.want)
		}
	}
}

// TestPublic pins the destination address policy.
func TestPublic(t *testing.T) {
	for _, c := range []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"160.79.104.10", true},
		{"2607:6bc0::10", true},
		{"2001:db9::1", true},
		{"3fff:1000::1", true},
		{"0.0.0.0", false},
		{"0.1.2.3", false},
		{"127.0.0.1", false},
		{"10.1.2.3", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"169.254.169.254", false},
		{"100.64.0.1", false},
		{"192.0.0.8", false},
		{"192.0.2.1", false},
		{"198.18.0.1", false},
		{"198.51.100.1", false},
		{"203.0.113.1", false},
		{"224.0.0.1", false},
		{"240.0.0.1", false},
		{"255.255.255.255", false},
		{"::", false},
		{"::1", false},
		{"fc00::1", false},
		{"fd12:3456::1", false},
		{"fe80::1", false},
		{"ff02::1", false},
		{"::ffff:8.8.8.8", false},
		{"::ffff:10.0.0.1", false},
		{"64:ff9b::a00:1", false},
		{"64:ff9b:1::1", false},
		{"2001::1", false},
		{"2001:db8::1", false},
		{"2001:db8:ffff::1", false},
		{"2002::1", false},
		{"3fff::1", false},
		{"3fff:fff:ffff::1", false},
		{"4000::1", false},
	} {
		if got := public(netip.MustParseAddr(c.ip)); got != c.want {
			t.Errorf("public(%s) = %v, want %v", c.ip, got, c.want)
		}
	}
	if public(netip.Addr{}) {
		t.Error("the zero Addr must be refused")
	}
}
