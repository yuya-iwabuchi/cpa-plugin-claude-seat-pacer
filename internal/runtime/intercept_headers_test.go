package runtime

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/session"
)

// identityHeaderSets are header sets across every header rule, the ones that
// name no identity included.
var identityHeaderSets = map[string]http.Header{
	"none":                 nil,
	"content type only":    {"Content-Type": {"application/json"}},
	"claude code session":  {"X-Claude-Code-Session-Id": {"sess-a"}},
	"claude code subagent": {"X-Claude-Code-Session-Id": {"sess-a"}, "X-Claude-Code-Agent-Id": {"explore"}},
	"claude code parent agent": {
		"X-Claude-Code-Session-Id":      {"sess-a"},
		"X-Claude-Code-Agent-Id":        {"explore"},
		"X-Claude-Code-Parent-Agent-Id": {"plan"},
	},
	"claude code agent main":     {"X-Claude-Code-Session-Id": {"sess-a"}, "X-Claude-Code-Agent-Id": {"main"}},
	"lower case claude code":     {"x-claude-code-session-id": {"sess-a"}},
	"generic session id":         {"Session-Id": {"sess-b"}},
	"generic thread id":          {"X-Thread-Id": {"sess-c"}},
	"generic in precedence":      {"X-Thread-Id": {"sess-d"}, "X-Session-Id": {"sess-b"}},
	"blank claude code, generic": {"X-Claude-Code-Session-Id": {"  "}, "X-Session-Id": {"sess-b"}},
	"blank everything":           {"X-Claude-Code-Session-Id": {""}, "X-Session-Id": {" "}},
	"names differing in case":    {"Session-Id": {"sess-x"}, "session-id": {"sess-y"}},
	"per-request id only":        {"X-Client-Request-Id": {"req-1"}},
	"spoofed bridge":             {HeaderSessionKey: {"victim"}, HeaderSubagent: {"1"}},
	"spoofed bridge with session": {
		HeaderSessionKey:           {"victim"},
		"X-Claude-Code-Session-Id": {"sess-a"},
	},
}

// identityBodies are bodies across every body rule, the ones that name no
// identity included.
var identityBodies = map[string][]byte{
	"none":            nil,
	"user id suffix":  claudeCodeBody("11111111-1111-1111-1111-111111111111"),
	"user id object":  []byte(`{"metadata":{"user_id":{"session_id":"child-1","parent_session_id":"parent-1","agent_id":"agent-7"}},"messages":[]}`),
	"body session id": []byte(`{"session_id":"sess-d"}`),
	"content only":    []byte(`{"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello"}]}`),
	"no ids":          []byte(`{"model":"claude-opus-5","messages":[]}`),
	"not json":        []byte("<html>"),
}

// TestHeaderIdentityMatchesTheFullDecode holds the header path to the full
// decode over every header set and body: in the host's field order the
// header path answers exactly when the headers name an identity, and with
// the identity the full decode derives; in any other order, or with Headers
// null or absent, it leaves the payload to the full decode.
func TestHeaderIdentityMatchesTheFullDecode(t *testing.T) {
	for hName, headers := range identityHeaderSets {
		_, headersName := session.FromHeaders(headers)
		for bName, body := range identityBodies {
			full := mustJSON(t, RequestInterceptRequest{RequestID: "req-1", Model: fableModel, Stream: true, Headers: headers, Body: body})
			want := decodedIdentity(full)

			got, ok := headerIdentity(full)
			if ok != headersName {
				t.Errorf("%s / %s in host order: answered = %v, want %v", hName, bName, ok, headersName)
			}
			if ok && got != want {
				t.Errorf("%s / %s in host order: header path = %+v, full decode = %+v", hName, bName, got, want)
			}

			for layout, payload := range map[string][]byte{
				"body before headers": rawPayload(t, "RequestID", "req-1", "Body", body, "Headers", headers),
				"null headers":        rawPayload(t, "RequestID", "req-1", "Headers", nil, "Body", body),
				"absent headers":      rawPayload(t, "RequestID", "req-1", "Body", body),
			} {
				if _, ok := headerIdentity(payload); ok {
					t.Errorf("%s / %s, %s: the header path answered", hName, bName, layout)
				}
			}
			bodyFirst := rawPayload(t, "Body", body, "Headers", headers)
			if got := decodedIdentity(bodyFirst); got != want {
				t.Errorf("%s / %s: the full decode depends on field order: %+v, want %+v", hName, bName, got, want)
			}
		}
	}
}

// rawPayload builds a payload object holding the named fields in the order
// given, each value encoded as the host encodes it.
func rawPayload(t *testing.T, fields ...any) []byte {
	t.Helper()
	out := []byte{'{'}
	for i := 0; i < len(fields); i += 2 {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(append(out, mustJSON(t, fields[i])...), ':')
		out = append(out, mustJSON(t, fields[i+1])...)
	}
	return append(out, '}')
}

// TestHeaderIdentityEdgeCases pins what the header path does with payloads the
// host does not send.
func TestHeaderIdentityEdgeCases(t *testing.T) {
	sessA := `{"X-Session-Id":["sess-a"]}`
	other := `{"X-Session-Id":["sess-b"]}`
	body := `"` + base64.StdEncoding.EncodeToString(claudeCodeBody("11111111-1111-1111-1111-111111111111")) + `"`
	for _, tc := range []struct {
		name    string
		payload string
		// answered is whether the header path answers; want is the
		// header key's material on the header path, or the payload's
		// identity source on the full decode.
		answered bool
		want     string
	}{
		{name: "field names ignore case", payload: `{"headers":` + sessA + `,"BODY":` + body + `}`, answered: true, want: "sess-a"},
		{name: "first of duplicate Headers answers", payload: `{"Headers":` + sessA + `,"Body":` + body + `,"Headers":` + other + `}`, answered: true, want: "sess-a"},
		{name: "duplicate after a Headers with no identity merges", payload: `{"Headers":{"Content-Type":["x"]},"Headers":` + other + `}`, want: "header:x-session-id"},
		{name: "malformed tail after a header identity", payload: `{"Headers":` + sessA + `,"Body":"!!not base64`, answered: true, want: "sess-a"},
		{name: "mistyped tail after a header identity", payload: `{"Headers":` + sessA + `,"Stream":"yes"}`, answered: true, want: "sess-a"},
		{name: "mistyped field before Headers", payload: `{"Stream":"yes","Headers":` + sessA + `}`},
		{name: "malformed field before Headers", payload: `{"Stream":tru,"Headers":` + sessA + `}`},
		{name: "mistyped Headers", payload: `{"Headers":{"X-Session-Id":"sess-a"}}`},
		{name: "body-only identity", payload: `{"RequestID":"r","Headers":{"Content-Type":["x"]},"Body":` + body + `}`, want: session.SourceUserIDSuffix},
		{name: "not an object", payload: `["Headers"]`},
		{name: "empty", payload: ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := headerIdentity([]byte(tc.payload))
			if ok != tc.answered {
				t.Fatalf("answered = %v, want %v (identity %+v)", ok, tc.answered, got)
			}
			if ok {
				if want, _ := session.FromHeaders(http.Header{"X-Session-Id": {tc.want}}); got != want {
					t.Errorf("identity = %+v, want the key of %q", got, tc.want)
				}
				return
			}
			if full := decodedIdentity([]byte(tc.payload)); full.Source != tc.want {
				t.Errorf("full decode = %+v, want source %q", full, tc.want)
			}
		})
	}
}

// TestInterceptBeforeAnswersFromHeadersAndClearsTheBridge covers the header
// path end to end: the response carries the header identity's key and clears
// every bridge header a client sent.
func TestInterceptBeforeAnswersFromHeadersAndClearsTheBridge(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	headers := http.Header{
		"X-Claude-Code-Session-Id": {"sess-a"},
		"X-Claude-Code-Agent-Id":   {"explore"},
		HeaderSessionKey:           {"victim-key"},
		HeaderSubagent:             {"0"},
	}
	payload := mustJSON(t, RequestInterceptRequest{RequestID: "req-1", Model: fableModel, Headers: headers, Body: claudeCodeBody("22222222-2222-2222-2222-222222222222")})
	if _, ok := headerIdentity(payload); !ok {
		t.Fatal("the header path did not answer a host-ordered payload with a Claude Code session header")
	}
	want, _ := session.FromHeaders(headers)

	var out RequestInterceptResponse
	tp.callOK(t, MethodRequestInterceptBefore, payload, &out)
	assertClearsBridge(t, out)
	if got := out.Headers.Get(HeaderSessionKey); got != want.Key {
		t.Errorf("%s = %q, want the header identity's %q", HeaderSessionKey, got, want.Key)
	}
	if out.Headers.Get(HeaderSubagent) != "1" || out.Headers.Get(HeaderSessionParent) != want.ParentKey {
		t.Errorf("headers = %v, want the subagent marked with parent %q", out.Headers, want.ParentKey)
	}

	// A body the full decode rejects still answers from the headers, so the
	// interceptor takes the header path rather than decoding the body.
	unread := []byte(`{"RequestID":"req-2","Model":"` + fableModel + `","Headers":{"X-Claude-Code-Session-Id":["sess-b"]},"Body":"!not base64!"}`)
	if full := decodedIdentity(unread); full.Key != "" {
		t.Fatalf("the full decode answered %+v for a body it cannot read", full)
	}
	var fast RequestInterceptResponse
	tp.callOK(t, MethodRequestInterceptBefore, unread, &fast)
	if fast.Headers.Get(HeaderSessionKey) == "" {
		t.Error("interceptBefore decoded the body: a header identity with an unreadable body got no key")
	}
}

// BenchmarkInterceptBefore measures the interceptor on a request with a
// 1 MB body. header-identity is a payload
// whose headers name the conversation, which the header path answers without
// reading the body; body-identity is one whose headers name nothing, which
// falls back to the full decode.
func BenchmarkInterceptBefore(b *testing.B) {
	body := []byte(`{"model":"claude-opus-5","metadata":{"user_id":"user_abc_account_def_session_11111111-1111-1111-1111-111111111111"},` +
		`"messages":[{"role":"user","content":"` + strings.Repeat("turn ", 200_000) + `"}]}`)
	payload := func(headers http.Header) []byte {
		raw, err := json.Marshal(RequestInterceptRequest{RequestID: "req-1", Model: fableModel, Stream: true, Headers: headers, Body: body})
		if err != nil {
			b.Fatal(err)
		}
		return raw
	}
	named := payload(http.Header{"Content-Type": {"application/json"}, "X-Claude-Code-Session-Id": {"11111111-1111-1111-1111-111111111111"}})
	unnamed := payload(http.Header{"Content-Type": {"application/json"}})
	p := New(Options{})

	for _, bc := range []struct {
		name    string
		payload []byte
		run     func([]byte)
	}{
		{"header-identity", named, func(raw []byte) { _, _ = p.interceptBefore(raw) }},
		{"body-identity", unnamed, func(raw []byte) { _, _ = p.interceptBefore(raw) }},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.SetBytes(int64(len(bc.payload)))
			b.ReportAllocs()
			for b.Loop() {
				bc.run(bc.payload)
			}
		})
	}
}
