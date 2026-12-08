package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// indented is a result whose own encoder answers indented, unescaped JSON.
type indented struct{}

func (indented) MarshalJSON() ([]byte, error) {
	return []byte("{\n  \"html\" : \"<b>&</b>\",\n  \"list\" : [ 1, 2 ]\n}"), nil
}

// envelopeResults are results of every shape the plugin answers with, and
// the encoder's escaping cases.
func envelopeResults() map[string]any {
	return map[string]any{
		"empty":         emptyResult,
		"nil":           nil,
		"clear bridge":  clearBridge(),
		"bridge":        RequestInterceptResponse{Headers: http.Header{HeaderSessionKey: {"0123"}}, ClearHeaders: bridgeHeaders},
		"pick":          SchedulerPickResponse{Handled: true, AuthID: "<a&b>@example.com"},
		"decline":       SchedulerPickResponse{Handled: false},
		"management":    jsonResponse(http.StatusOK, map[string]string{"html": "<script>&</script>", "separators": "\u2028\u2029", "invalid": "\xff"}),
		"register":      RegisterResult{SchemaVersion: SchemaVersion, Metadata: Metadata{Name: "n", ConfigFields: []ConfigField{{Name: "a.b", Type: "string"}}}, Capabilities: map[string]bool{"z": true, "a": false}},
		"custom":        indented{},
		"raw":           json.RawMessage(` { "a" : [ 1 , 2 ] } `),
		"floats":        map[string]float64{"tiny": 1e-21, "big": 1e21, "neg": -0.5, "max": math.MaxFloat64},
		"times":         map[string]time.Time{"at": time.Date(2026, 12, 8, 1, 2, 3, 4, time.FixedZone("x", 3600))},
		"status":        model.Status{Model: "claude-opus-5", Warnings: []string{"<b>"}},
		"string":        "plain <&> text",
		"bytes":         []byte("\x00\x01binary"),
		"nested any":    map[string]any{"list": []any{1, "two", nil, true, map[string]any{"k": "v"}}},
		"empty slice":   []string{},
		"nil slice":     []string(nil),
		"bool":          true,
		"number":        42,
		"nested escape": map[string]string{"k<": "v>"},
	}
}

// TestOKEnvelopeMatchesTheMarshalledEnvelope holds okEnvelope to the bytes
// json.Marshal gives an Envelope wrapping the encoded result.
func TestOKEnvelopeMatchesTheMarshalledEnvelope(t *testing.T) {
	for name, result := range envelopeResults() {
		encoded, err := json.Marshal(result)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want, err := json.Marshal(Envelope{OK: true, Result: encoded})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := okEnvelope(result)
		if err != nil {
			t.Fatalf("%s: okEnvelope: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s:\n got %s\nwant %s", name, got, want)
		}
		if isFailure(got) {
			t.Errorf("%s: a success envelope reads as a failure: %s", name, got)
		}
	}
	if _, err := okEnvelope(math.NaN()); err == nil {
		t.Error("okEnvelope encoded a NaN")
	}
}

// TestEveryFailureEnvelopeReadsAsOne covers the failure envelopes Call tells
// apart by their opening, the literal fallback included.
func TestEveryFailureEnvelopeReadsAsOne(t *testing.T) {
	for _, raw := range [][]byte{
		errorEnvelope(codeUnknownMethod, "unknown method: x"),
		errorEnvelope(codePluginPanic, "recovered: \xff <&>"),
		errorEnvelope("", ""),
		[]byte(failFallback),
	} {
		var env Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("%s does not decode: %v", raw, err)
		}
		if env.OK || env.Error == nil {
			t.Errorf("%s decodes as %+v, want a failure", raw, env)
		}
		if !isFailure(raw) {
			t.Errorf("%s does not read as a failure", raw)
		}
	}
}

// TestCallKeepsItsBytesAndCodes holds Call's answer to the envelope its
// handler or Degrade builds, on the paths no other test covers, with ok false
// exactly where the envelope decodes as a failure.
func TestCallKeepsItsBytesAndCodes(t *testing.T) {
	decodedOK := func(raw []byte) bool {
		var env Envelope
		return json.Unmarshal(raw, &env) != nil || env.OK
	}
	failing := func(string, []byte) ([]byte, error) { return nil, errors.New("broken") }

	emptyOK, _ := okEnvelope(emptyResult)
	pickDeclined, _ := Degrade(MethodSchedulerPick, codePluginError, "broken")
	registerFailed, _ := Degrade(MethodPluginRegister, codePluginError, "broken")

	for _, tc := range []struct {
		name   string
		handle func(string, []byte) ([]byte, error)
		method string
		want   []byte
		wantOK bool
	}{
		{name: "success", method: MethodRequestInterceptAfter, want: emptyOK, wantOK: true},
		{name: "degraded pick", handle: failing, method: MethodSchedulerPick, want: pickDeclined, wantOK: true},
		{name: "degraded register", handle: failing, method: MethodPluginRegister, want: registerFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp := newTestPlugin(t, testConfigYAML)
			if tc.handle != nil {
				tp.handle = tc.handle
			}
			raw, ok := tp.Call(tc.method, nil)
			if !bytes.Equal(raw, tc.want) {
				t.Errorf("raw = %s, want %s", raw, tc.want)
			}
			if ok != tc.wantOK || ok != decodedOK(raw) {
				t.Errorf("ok = %v, want %v, and the envelope decodes as ok = %v", ok, tc.wantOK, decodedOK(raw))
			}
		})
	}
}

// BenchmarkEnvelope measures building a success envelope and reading back
// whether it failed, as Call does, for a pick answer and for a 256 KB
// management answer.
func BenchmarkEnvelope(b *testing.B) {
	results := map[string]any{
		"pick":       SchedulerPickResponse{Handled: true, AuthID: "claude-a.json"},
		"management": jsonResponse(http.StatusOK, map[string]string{"body": string(bytes.Repeat([]byte("x"), 256<<10))}),
	}
	for name, result := range results {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				raw, _ := okEnvelope(result)
				if isFailure(raw) {
					b.Fatal("failure")
				}
			}
		})
	}
}
