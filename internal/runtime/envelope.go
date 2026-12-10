package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// Error codes this plugin puts on the wire. A plugin.quiesce answered with
// unknown_method is read as "quiesce unsupported" and downgraded to a debug
// log (internal/pluginhost/host.go:884); every other method's error envelope
// is a failure whatever code it carries, so an unimplemented lifecycle method
// answers with exactly that code.
const (
	codeUnknownMethod = "unknown_method"
	codePluginError   = "plugin_error"
	codePluginPanic   = "plugin_panic"
)

// Envelope openings. Every success envelope begins okOpen and every failure
// envelope failOpen, which is how Call tells them apart without decoding.
const (
	okOpen   = `{"ok":true,"result":`
	failOpen = `{"ok":false`
)

// failFallback is the failure envelope errorEnvelope answers when it cannot
// encode one.
const failFallback = failOpen + `,"error":{"code":"internal","message":"failed to encode error"}}`

// okEnvelope wraps a result in a success envelope, the bytes json.Marshal
// gives an Envelope with OK set and the encoded result: json.Marshal's output
// is already compact and HTML-escaped, so the outer encode would copy it
// unchanged.
func okEnvelope(result any) ([]byte, error) {
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("encode result: %w", err)
	}
	out := make([]byte, 0, len(okOpen)+len(encoded)+1)
	out = append(out, okOpen...)
	out = append(out, encoded...)
	return append(out, '}'), nil
}

// errorEnvelope encodes a failure envelope. It cannot fail: when marshalling
// itself fails it falls back to a literal, so an error path always has bytes
// to hand the host.
func errorEnvelope(code, message string) []byte {
	raw, err := json.Marshal(Envelope{OK: false, Error: &EnvelopeError{Code: code, Message: message}})
	if err != nil {
		return []byte(failFallback)
	}
	return raw
}

// isFailure reports whether an envelope okEnvelope or errorEnvelope built is
// a failure.
func isFailure(raw []byte) bool {
	return bytes.HasPrefix(raw, []byte(failOpen))
}

// emptyResult is the `{}` every hook without a payload answers with.
var emptyResult = struct{}{}

// unwrapEnvelope decodes a host callback's {ok,result,error} envelope into
// out. A nil out discards the result.
func unwrapEnvelope(raw []byte, out any) error {
	if len(raw) == 0 {
		return errors.New("empty host response")
	}
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("decode host envelope: %w", err)
	}
	if !env.OK {
		if env.Error != nil {
			return fmt.Errorf("host error %s: %s", env.Error.Code, env.Error.Message)
		}
		return errors.New("host reported failure")
	}
	if out == nil || len(env.Result) == 0 {
		return nil
	}
	return json.Unmarshal(env.Result, out)
}
