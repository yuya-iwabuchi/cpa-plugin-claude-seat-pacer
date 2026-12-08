package runtime

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/httpx"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/session"
)

// Bridge headers. request.intercept_before derives the conversation identity
// from the request headers or body and writes it into these headers;
// scheduler.pick, which never sees the body, reads them back from
// SchedulerOptions.Headers.
//
// The names are already in http.Header canonical form, so the host's merge
// does not rewrite them. They do not reach Anthropic: the Claude executor
// builds its upstream request from scratch and copies caller headers only from
// an allowlist — accept, accept-encoding, user-agent, x-app, x-client-app,
// x-client-request-id, x-anthropic-additional-protection and the anthropic-,
// x-stainless-, x-claude-code- and x-claude-remote- prefixes
// (CLIProxyAPI internal/runtime/executor/claude_executor_request.go:680-701,
// :935-945). The X-Pacer- prefix matches none of those, so renaming a bridge
// header onto one of the forwarded prefixes would leak it upstream.
const (
	HeaderSessionKey    = "X-Pacer-Session-Key"
	HeaderSessionParent = "X-Pacer-Session-Parent"
	HeaderSubagent      = "X-Pacer-Subagent"
)

// bridgeHeaders is the set the plugin owns end to end. The host merges an
// interceptor's headers over the client's own inbound headers rather than
// replacing them, so a response that only sets a header leaves any
// client-supplied value of the others intact: every response clears all three
// and then re-adds only what the derived identity justifies. Without that a
// client pins its own routing, or names another conversation's key and joins
// its credential.
var bridgeHeaders = []string{HeaderSessionKey, HeaderSessionParent, HeaderSubagent}

// interceptBefore answers request.intercept_before. A request with no
// derivable identity gets the bare clear, never an error: the host discards
// the whole response of an interceptor that failed
// (internal/pluginhost/adapters_interceptors.go:29-33, :129-131), so
// ClearHeaders never applies and a client's own bridge headers reach the pick.
//
// The body is read for identity extraction only and is never logged.
func (p *Plugin) interceptBefore(payload []byte) ([]byte, error) {
	id, ok := headerIdentity(payload)
	if !ok {
		id = decodedIdentity(payload)
	}
	if id.Key == "" {
		return okEnvelope(clearBridge())
	}
	headers := http.Header{HeaderSessionKey: {id.Key}}
	if id.Subagent {
		headers.Set(HeaderSubagent, "1")
		if id.ParentKey != "" {
			headers.Set(HeaderSessionParent, id.ParentKey)
		}
	}
	resp := clearBridge()
	resp.Headers = headers
	return okEnvelope(resp)
}

// Wire names of the payload fields headerIdentity reads.
const (
	fieldHeaders = "Headers"
	fieldBody    = "Body"
)

// headerIdentity answers from the payload's headers alone, without decoding
// the body, and reports whether it could. It reads the payload's top-level
// fields in order and answers only when the Headers field comes before any
// Body field, every field up to it decodes as decodedIdentity's full decode
// would decode it, and session.FromHeaders names an identity; a field name
// matches as encoding/json matches one, ignoring case. Nothing after that
// Headers field is read, so a later field, a duplicate Headers among them,
// does not change the answer, and the payload past it need not be valid.
//
// The host encodes the payload from sdk/pluginapi.RequestInterceptRequest,
// whose Headers field precedes Body.
func headerIdentity(payload []byte) (session.Identity, bool) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return session.Identity{}, false
	}
	// prefix re-encodes the fields before Headers, so they meet the full
	// decode's type checks.
	prefix := []byte{'{'}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return session.Identity{}, false
		}
		name, _ := tok.(string)
		switch {
		case strings.EqualFold(name, fieldBody):
			return session.Identity{}, false
		case strings.EqualFold(name, fieldHeaders):
			var headers http.Header
			if dec.Decode(&headers) != nil {
				return session.Identity{}, false
			}
			if json.Unmarshal(append(prefix, '}'), &RequestInterceptRequest{}) != nil {
				return session.Identity{}, false
			}
			return session.FromHeaders(headers)
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return session.Identity{}, false
		}
		key, err := json.Marshal(name)
		if err != nil {
			return session.Identity{}, false
		}
		if len(prefix) > 1 {
			prefix = append(prefix, ',')
		}
		prefix = append(append(append(prefix, key...), ':'), value...)
	}
	return session.Identity{}, false
}

// decodedIdentity decodes the whole payload, body included, and runs every
// rule session.Extract has. A payload that does not decode names no identity.
func decodedIdentity(payload []byte) session.Identity {
	var req RequestInterceptRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return session.Identity{}
	}
	return session.Extract(req.Headers, req.Body)
}

// clearBridge is the interceptor response that carries no identity: it strips
// every bridge header the client may have sent and adds none. The host applies
// ClearHeaders before Headers, so a caller may fill Headers in on top of it.
func clearBridge() RequestInterceptResponse {
	return RequestInterceptResponse{ClearHeaders: bridgeHeaders}
}

// readBridge reads the bridge headers back at the pick, where the request body
// the interceptor derived them from is no longer in reach. Source stays empty:
// the header carries the key, not the rule that produced it.
func readBridge(headers map[string][]string) session.Identity {
	h := httpx.NewIndex(headers)
	return session.Identity{
		Key:       h.Get(HeaderSessionKey),
		ParentKey: h.Get(HeaderSessionParent),
		Subagent:  h.Get(HeaderSubagent) == "1",
	}
}
