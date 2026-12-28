// Package web serves the plugin's embedded status app.
//
// The page itself is a resource route, which the host serves to anyone who can
// reach its port; it is static and carries no data. The status it renders comes
// from the plugin's page-status management route, which the host answers only
// with the management key and, by default, only for loopback clients. Every
// request the app makes that changes anything, a boost, a pause, a ceiling, a
// limit reset used, a pace setting saved through the host's plugin-config route
// or a sign-in, goes to a management route behind that key. model.Status
// carries ids and labels but no credential material, and serveStatus still
// names each seat without its account address, withholds the credential file
// name, keeps only the config block the page reads, strips URLs, filesystem
// paths and network addresses out of the operator warnings and bounds the
// binding list, so the page is safe to show on a screen or in a screenshot. The
// management status route serves the same status unreduced.
//
// A credential's id is published as a truncated HMAC of the real one rather
// than masked: every table on the page correlates on the id, and masking is
// not injective, so two seats sharing a domain would merge into one row. The
// HMAC is keyed with a secret of the install's own, because the real id is
// routinely derived from an account address, and an unkeyed digest of it lets
// anyone holding a screenshot confirm a guessed address. Seat names are made
// unique the same way, with a tag of that HMAC, because two organizations
// registered under one address share every other name.
//
// The whole app — markup, styles and script — is one embedded document with no
// external reference, so it renders on a host with no outbound network.
package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

//go:embed index.html
var indexHTML []byte

// maxStatusBindings caps the binding rows one status response carries. The
// store holds up to affinity.max-sessions entries, far more than a page reads,
// and this route re-encodes the list on every poll.
const maxStatusBindings = 500

// contentSecurityPolicy confines script execution to the one inline block of
// this document, named by hash. No directive names a remote origin, and
// connect-src 'self' is what lets the page reach its own api/status, and
// img-src data: admits the favicon the document carries inline. Inline
// style attributes in the markup keep style-src on 'unsafe-inline', which a
// hash cannot cover. The Management Center reaches this page by embedding it
// in an iframe of the same origin, so frame-ancestors admits 'self' and no
// one else.
var contentSecurityPolicy = "default-src 'none'; " +
	"script-src " + inlineScriptSource(indexHTML) + "; " +
	"style-src 'unsafe-inline'; " +
	"connect-src 'self'; " +
	"img-src data:; " +
	"base-uri 'none'; " +
	"form-action 'none'; " +
	"frame-ancestors 'self'"

// inlineScriptSource is the script-src expression covering the document's
// inline block: its SHA-256 hash, or 'unsafe-inline' for a document whose
// script block cannot be located, so the page still runs. TestHeaders holds
// the shipped policy to the hash.
//
// The hash covers the file's bytes, which is the script a browser hashes only
// while the document carries neither NUL nor CR: the HTML tokenizer rewrites
// those inside script data to U+FFFD and LF, and a policy naming any other
// text blocks the document whole. TestPageHoldsNoRewrittenByte keeps them out.
func inlineScriptSource(page []byte) string {
	const openTag, closeTag = "<script>", "</script>"
	i := bytes.Index(page, []byte(openTag))
	j := bytes.Index(page, []byte(closeTag))
	if i < 0 || j < i+len(openTag) {
		return "'unsafe-inline'"
	}
	sum := sha256.Sum256(page[i+len(openTag) : j])
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// Syncer is a Source that can re-read upstream usage on demand, throttled by
// the source itself. A Source that does not implement it serves whatever its
// own polling has most recently established.
type Syncer interface {
	// SyncNow re-reads usage unless it was read too recently, and reports
	// whether it read.
	SyncNow(ctx context.Context) bool
}

// Booster is what a Source implements to take the page's boosts. A Source
// that does not implement it answers every boost request 501.
type Booster interface {
	// Boost boosts the credential for span from now, for the requests of
	// family, a member of model.Families matched ignoring case, or for every
	// request when family is empty; any other family is an error.
	Boost(authID, span, family string, now time.Time) (model.Boost, error)
	// Unboost clears the credential's boost and reports whether it had one.
	// A non-nil want is the end the caller expects the boost to have, zero
	// for none; a boost that ends elsewhere is an error and stays.
	Unboost(authID string, want *time.Time, now time.Time) (bool, error)
}

// Pauser is what a Source implements to take the page's pauses. A Source
// that does not implement it answers every pause request 501.
type Pauser interface {
	// Pause pauses the credential for span, a model.Boost span, from now,
	// replacing any pause on it. A non-nil want is the end the caller
	// expects, zero for none; a pause that would end elsewhere is an error
	// and changes nothing.
	Pause(authID, span string, want *time.Time, now time.Time) (model.Pause, error)
	// Unpause clears the credential's pause and reports whether one held.
	// A non-nil want is the end the caller expects the pause to have, zero
	// for none; a pause that ends elsewhere is an error and stays.
	Unpause(authID string, want *time.Time, now time.Time) (bool, error)
}

// Ceiler is what a Source implements to take the page's ceilings. A Source
// that does not implement it answers every ceiling request 501.
type Ceiler interface {
	// SetCeiling sets the level on window, a model.CeilingKey, of the
	// credential's ceiling to level, a fraction, lasting for span, a
	// model.Boost span counted from now; an empty span keeps the window's
	// span and end. It keeps the levels on the other windows and returns
	// the ceiling. A non-nil want is the end the caller expects the level to
	// have, zero for none; a level that would end elsewhere is an error and
	// changes nothing.
	SetCeiling(authID, window string, level float64, span string, want *time.Time, now time.Time) (model.Ceiling, error)
	// ClearCeiling clears the level on window of the credential's ceiling,
	// keeps the levels on its other windows, drops the ceiling once none is
	// left, and reports whether that window had a level. A non-nil want is
	// the end the caller expects that level to have, zero for none; a level
	// that ends elsewhere is an error and stays.
	ClearCeiling(authID, window string, want *time.Time, now time.Time) (bool, error)
}

// Claimer is what a Source implements to use a seat's limit resets from the
// page. A Source that does not implement it answers every reset request 501.
type Claimer interface {
	// ClaimReset uses one of the grant's resets on the credential, under
	// the page's request id.
	ClaimReset(ctx context.Context, authID, grantID, requestID string) (model.ResetClaim, error)
	// RecheckSeat reads the credential's usage again, unless it was
	// rechecked too recently or a read is already running, and reports
	// whether it read.
	RecheckSeat(ctx context.Context, authID string) (bool, error)
}

// Previewer is what a Source implements to score the page's draft pace
// settings. A Source that does not implement it answers a preview with the
// running scores and no preview flag.
type Previewer interface {
	// Preview is the status with every credential scored against pace.
	Preview(now time.Time, modelID string, pace model.PaceConfig) model.Status
}

// Scorer is what a Source implements to score a request family without
// building a whole status. A Source that does not implement it has each
// family the page asks for build one.
type Scorer interface {
	// Scores is Status for modelID at now as far as a caller may read it:
	// Config.Pace, and each row's AuthID and Score, which equal Status's.
	// Every other field may be left out.
	Scores(now time.Time, modelID string) model.Status
}

// SeatLister is what a Source implements to name the credentials its status
// has a row for without building the status. A Source that does not
// implement it has each write build one to find its seat.
type SeatLister interface {
	// SeatIDs is the credential id of every row Status would return.
	SeatIDs() []string
}

// Source supplies the state the app renders.
type Source interface {
	// Status evaluates every credential for modelID at now. modelID "" lets
	// the source choose a default.
	Status(now time.Time, modelID string) model.Status
}

// NewHandler serves the app at app-relative paths: "/index.html" for the page,
// "/api/status" for its data, which the plugin reaches from the page-status
// management route, "/api/boost" for its boosts, which it reaches from the
// page-boost management route, "/api/pause" for its pauses, which it reaches
// from the page-pause management route, "/api/ceiling" for its ceilings, which
// it reaches from the page-ceiling management route, "/api/reset" for its
// limit resets, which it reaches from the page-reset management route, and "/api/seats" for one
// conversation's seat, which the plugin serves only on its Unix socket and
// cmd/webdev serves for its own fixtures. A bare "/" reaches it only from cmd/webdev:
// the host matches a resource route by exact path and refuses an empty one
// (internal/runtime/management.go).
func NewHandler(src Source) http.Handler {
	return newHandler(src, newIDKey(src).get)
}

// newHandler is NewHandler with the key published ids are derived with
// supplied by the caller.
func newHandler(src Source, key func() []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/index.html":
			if !allowRead(w, r) {
				return
			}
			servePage(w)
		case "/api/status":
			if !allowRead(w, r) {
				return
			}
			serveStatus(w, r, src, key())
		case "/api/boost":
			serveBoost(w, r, src, key())
		case "/api/ceiling":
			serveCeiling(w, r, src, key())
		case "/api/pause":
			servePause(w, r, src, key())
		case "/api/reset":
			serveReset(w, r, src, key())
		case "/api/seats":
			if !allowRead(w, r) {
				return
			}
			serveSeats(w, r, src, key())
		default:
			setCommonHeaders(w)
			http.Error(w, "not found", http.StatusNotFound)
		}
	})
}

// allowRead rejects any method that could imply a write. The page is served
// with no key, so nothing here accepts a request body.
func allowRead(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	setCommonHeaders(w)
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

// setCommonHeaders applies the policy every response carries. Status is live
// operational state, so no response is cacheable.
func setCommonHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", contentSecurityPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func servePage(w http.ResponseWriter) {
	setCommonHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(indexHTML)
}

func serveStatus(w http.ResponseWriter, r *http.Request, src Source, key []byte) {
	q := r.URL.Query()
	// A sync is a read of the provider rather than a write of any local state,
	// which is why a read-only route may serve it at all. The source throttles
	// it; this route only asks.
	if q.Get("sync") == "1" {
		if s, ok := src.(Syncer); ok {
			s.SyncNow(r.Context())
		}
	}
	draft, previewing, err := previewPace(q.Get("preview"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	pv, canPreview := src.(Previewer)
	previewing = previewing && canPreview
	now := time.Now()
	statusFor := func(modelID string) model.Status {
		if previewing {
			st := pv.Preview(now, modelID, draft)
			st.Preview = true
			return st
		}
		return src.Status(now, modelID)
	}

	scoresFor := statusFor
	if sc, ok := src.(Scorer); ok && !previewing {
		scoresFor = func(modelID string) model.Status { return sc.Scores(now, modelID) }
	}

	full := statusFor(q.Get("model"))
	families := make([]pageFamily, 0, len(q["family"]))
	for _, m := range familyModels(q["family"], full.Model) {
		families = append(families, familyScores(m, scoresFor(m), key))
	}
	status := reducePageStatus(full, key, q.Get("have_history"), q.Get("decisions_after"), q.Get("decisions_held"))
	status.Families = families

	// The body is built before any header is written so an encoding failure
	// can still produce a 500 rather than a truncated 200.
	body, err := encodeData(status)
	if err != nil {
		setCommonHeaders(w)
		http.Error(w, "status encode failed", http.StatusInternalServerError)
		return
	}

	writeRawJSON(w, http.StatusOK, body)
}

// pageStatus is the status as the page's data route answers it: the reduced
// status, each seat's history carried only when it differs from the copy the
// page holds, the decision log from the page's newest entry on when the page
// holds the rest, and the scores of every other request family the page asks
// for.
type pageStatus struct {
	model.Status
	Auths []pageAuth `json:"auths"`
	// DecisionsAfter is the instant the request named whose entries the log
	// still holds: Decisions then lists only the entries recorded after them,
	// and the page keeps the rest of its copy. Empty when Decisions is the
	// whole log.
	DecisionsAfter string `json:"decisions_after,omitempty"`
	// DecisionsTotal is how many entries the whole log holds, so a page that
	// adds the new ones to its copy drops the ones the log has let go.
	DecisionsTotal int          `json:"decisions_total"`
	Families       []pageFamily `json:"families"`
}

// pageAuth is a seat's status row with a tag of its history. HistorySame
// marks a row whose history matches the tag the page sent for the seat; the
// row then carries none, and the page keeps its own copy.
type pageAuth struct {
	model.AuthStatus
	HistoryTag  string `json:"history_tag"`
	HistorySame bool   `json:"history_same,omitempty"`
}

// pageFamily is one request family's scores, by published seat id, and the
// pace settings they were scored with.
type pageFamily struct {
	Model  string           `json:"model"`
	Pace   model.PaceConfig `json:"pace"`
	Scores []model.Score    `json:"scores"`
}

// maxPageFamilies bounds the families one status request scores; a family
// is a cap the seats report, a handful at most.
const maxPageFamilies = 8

// maxModelIDLength bounds a model id the status route scores a family for.
const maxModelIDLength = 128

// familyModels is the distinct, non-empty model ids among asked, other than
// primary, in the order asked, at most maxPageFamilies of them.
func familyModels(asked []string, primary string) []string {
	out := make([]string, 0, len(asked))
	for _, m := range asked {
		m = strings.TrimSpace(m)
		if m == "" || m == primary || len(m) > maxModelIDLength || slices.Contains(out, m) {
			continue
		}
		out = append(out, m)
		if len(out) == maxPageFamilies {
			break
		}
	}
	return out
}

// familyScores is st's scores as the page reads them for the family the page
// asked for by modelID, other than the page's own.
func familyScores(modelID string, st model.Status, key []byte) pageFamily {
	f := pageFamily{Model: modelID, Pace: finitePace(st.Config.Pace), Scores: make([]model.Score, 0, len(st.Auths))}
	for _, a := range st.Auths {
		s := finiteScore(a.Score)
		s.AuthID = publicID(key, a.AuthID)
		f.Scores = append(f.Scores, s)
	}
	return f
}

// reducePageStatus is reduceForPage, then each seat's history left out where
// have, a comma-separated list of "<published id>.<tag>", names its tag, and
// the decision log cut to the entries recorded after the page's newest ones.
// The page names those by their instant, decisionsAfter, and by how many of
// its entries carry it, held (one when empty): decisions recorded later at
// the same instant sit above them in the log. The log is cut only when it
// still holds that many entries at the instant, and the entries left out are
// never published.
func reducePageStatus(full model.Status, key []byte, have, decisionsAfter, held string) pageStatus {
	heldTags := make(map[string]string)
	for _, pair := range strings.Split(have, ",") {
		if id, tag, ok := strings.Cut(pair, "."); ok && id != "" && tag != "" {
			heldTags[id] = tag
		}
	}
	total, kept, after := len(full.Decisions), len(full.Decisions), ""
	if cut, ok := decisionsCut(full.Decisions, decisionsAfter, held); ok {
		kept, after = cut, decisionsAfter
	}
	st := reduceKeeping(full, key, kept)
	out := pageStatus{Status: st, Auths: make([]pageAuth, len(st.Auths)), DecisionsAfter: after, DecisionsTotal: total}
	for i, a := range st.Auths {
		row := pageAuth{AuthStatus: a, HistoryTag: historyTag(a.History)}
		if row.HistoryTag != "" && heldTags[a.AuthID] == row.HistoryTag {
			row.History, row.HistorySame = nil, true
		}
		out.Auths[i] = row
	}
	return out
}

// decisionsCut is the index in log, newest first, of the newest of the held
// entries the page holds at the instant after, and whether log holds that
// many there.
func decisionsCut(log []model.Decision, after, held string) (int, bool) {
	at, err := time.Parse(time.RFC3339Nano, after)
	if err != nil {
		return 0, false
	}
	n := 1
	if held != "" {
		if n, err = strconv.Atoi(held); err != nil || n < 1 {
			return 0, false
		}
	}
	var same []int
	for i, d := range log {
		if d.At.Equal(at) {
			same = append(same, i)
		}
	}
	if len(same) < n {
		return 0, false
	}
	return same[len(same)-n], true
}

// historyTag names a seat's history by its content: a digest of its JSON
// encoding, so two equal histories share a tag.
func historyTag(h []model.WindowHistory) string {
	encoded, err := json.Marshal(h)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:8])
}

// writeRawJSON sends body as a JSON response with status.
func writeRawJSON(w http.ResponseWriter, status int, body []byte) {
	setCommonHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// previewPace decodes a preview query value, the page's draft pace block as
// JSON, over the default pace config and holds it to the bounds the config
// holds every pace setting to. An empty value is no preview.
func previewPace(raw string) (model.PaceConfig, bool, error) {
	if raw == "" {
		return model.PaceConfig{}, false, nil
	}
	cfg := model.Defaults()
	if err := json.Unmarshal([]byte(raw), &cfg.Pace); err != nil {
		return model.PaceConfig{}, false, fmt.Errorf("preview is not a pace block: %w", err)
	}
	cfg.Normalize()
	return cfg.Pace, true, nil
}

// ceilingWindowError is the answer to a ceiling request whose window
// model.ValidCeilingKey refuses.
var ceilingWindowError = "window must be five_hour, seven_day or weekly_scoped:<family>, with a family of " + strings.Join(model.Families, ", ")

// serveCeiling sets or clears one window's level on the ceiling of the seat
// the request names by its published id:
// ?seat=<id>&window=<model.CeilingKey>&level=<whole percent>, where level off
// clears that window's level, and a level may add &span=<boost span> for how
// long it lasts. Either may add &until=<RFC 3339 instant>|none for the end
// the caller expects the level to have, or, with level off, the level in
// force: a level that ends elsewhere is refused with 409.
// It answers the seat's ceiling with the seat named the same way, and null
// once the seat has no level left.
func serveCeiling(w http.ResponseWriter, r *http.Request, src Source, key []byte) {
	if r.Method != http.MethodPost {
		setCommonHeaders(w)
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	c, ok := src.(Ceiler)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "this build takes no ceilings"})
		return
	}
	now := time.Now()
	q := r.URL.Query()
	seat := q.Get("seat")
	authID := seatOf(src, key, seat, now)
	if authID == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such seat"})
		return
	}
	window := q.Get("window")
	if !model.ValidCeilingKey(window) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": ceilingWindowError})
		return
	}
	raw := q.Get("level")
	if raw == "off" {
		if q.Has("span") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "level off takes no span"})
			return
		}
		want, ok := parseUntil(w, q)
		if !ok {
			return
		}
		if _, err := c.ClearCeiling(authID, window, want, now); err != nil {
			writeSettingError(w, err)
			return
		}
		var ceiling *model.Ceiling
		if current, ok := ceilingOf(src, authID, now); ok {
			current.AuthID = seat
			ceiling = &current
		}
		writeJSON(w, http.StatusOK, map[string]any{"seat": seat, "ceiling": ceiling})
		return
	}
	pct, err := strconv.Atoi(raw)
	level := float64(pct) / 100
	if err != nil || !model.ValidCeilingLevel(level) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("level must be a whole percent from %.0f to %.0f, or off", model.CeilingMin*100, model.CeilingMax*100)})
		return
	}
	want, ok := parseUntil(w, q)
	if !ok {
		return
	}
	ceiling, err := c.SetCeiling(authID, window, level, q.Get("span"), want, now)
	if err != nil {
		writeSettingError(w, err)
		return
	}
	ceiling.AuthID = seat
	writeJSON(w, http.StatusOK, map[string]any{"seat": seat, "ceiling": ceiling})
}

// ceilingOf returns the ceiling src's status shows on authID.
func ceilingOf(src Source, authID string, now time.Time) (model.Ceiling, bool) {
	for _, a := range src.Status(now, "").Auths {
		if a.AuthID == authID && a.Ceiling != nil {
			return *a.Ceiling, true
		}
	}
	return model.Ceiling{}, false
}

// errOffTakesNoFamily refuses a boost cleared with a family named.
var errOffTakesNoFamily = errors.New("span off takes no family")

// serveBoost sets or clears a boost on the seat the request names by its
// published id: ?seat=<id>&span=<span>, where span off clears it, with a span
// &family=<family> for a boost on that model family's requests alone, absent
// or empty for every request, and with span off &until=<RFC 3339>|none for
// the end the caller expects the boost in force to have, refused with 409
// when it ends elsewhere; span off with a family is refused with 400. It
// answers the seat's boost with the seat named the same way, and null once
// cleared.
func serveBoost(w http.ResponseWriter, r *http.Request, src Source, key []byte) {
	b, ok := src.(Booster)
	serveSpan(w, r, src, key, "boost", ok, false, func(authID, span string, _ *time.Time, now time.Time) (any, error) {
		boost, err := b.Boost(authID, span, r.URL.Query().Get("family"), now)
		boost.AuthID = r.URL.Query().Get("seat")
		return boost, err
	}, func(authID string, want *time.Time, now time.Time) error {
		if r.URL.Query().Get("family") != "" {
			return errOffTakesNoFamily
		}
		_, err := b.Unboost(authID, want, now)
		return err
	})
}

// servePause sets or clears a pause on the seat the request names by its
// published id: ?seat=<id>&span=<span>, where span off clears it, and
// &until=<RFC 3339>|none for the end the caller expects the pause to have,
// or with span off the pause in force, refused with 409 when it ends
// elsewhere. It answers the seat's pause with the seat named the same way,
// and null once cleared.
func servePause(w http.ResponseWriter, r *http.Request, src Source, key []byte) {
	p, ok := src.(Pauser)
	serveSpan(w, r, src, key, "pause", ok, true, func(authID, span string, want *time.Time, now time.Time) (any, error) {
		pause, err := p.Pause(authID, span, want, now)
		pause.AuthID = r.URL.Query().Get("seat")
		return pause, err
	}, func(authID string, want *time.Time, now time.Time) error {
		_, err := p.Unpause(authID, want, now)
		return err
	})
}

// serveSpan is the route a span setting shares, named name in its answer:
// a POST of ?seat=<published id>&span=<span>, span off clearing it, answered
// 501 when the Source takes none (ok false). An until beside span off is
// passed to clear as the end the caller expects the setting in force to
// have; beside a span it is passed to set as the end the caller expects the
// setting to take where ends is set, and refused elsewhere.
func serveSpan(w http.ResponseWriter, r *http.Request, src Source, key []byte, name string, ok, ends bool,
	set func(authID, span string, want *time.Time, now time.Time) (any, error), clear func(authID string, want *time.Time, now time.Time) error) {
	if r.Method != http.MethodPost {
		setCommonHeaders(w)
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "this build takes no " + name + "s"})
		return
	}
	now := time.Now()
	q := r.URL.Query()
	seat := q.Get("seat")
	authID := seatOf(src, key, seat, now)
	if authID == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such seat"})
		return
	}
	off := q.Get("span") == "off"
	if q.Has("until") && !ends && !off {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a " + name + " span takes no until"})
		return
	}
	want, ok := parseUntil(w, q)
	if !ok {
		return
	}
	if off {
		if err := clear(authID, want, now); err != nil {
			writeSettingError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"seat": seat, name: nil})
		return
	}
	v, err := set(authID, q.Get("span"), want, now)
	if err != nil {
		writeSettingError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seat": seat, name: v})
}

// writeSettingError answers a refused setting write: 409 for one whose
// expected end no longer holds, 400 for any other.
func writeSettingError(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, model.ErrCeilingEndChanged) || errors.Is(err, model.ErrPauseEndChanged) || errors.Is(err, model.ErrBoostEndChanged) {
		code = http.StatusConflict
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// parseUntil reads q's until, the end a write expects: nil when q has none,
// zero for none, else the RFC 3339 instant. It answers 400 itself, and
// reports false, for any other value.
func parseUntil(w http.ResponseWriter, q url.Values) (*time.Time, bool) {
	switch u := q.Get("until"); {
	case !q.Has("until"):
		return nil, true
	case u == "none":
		return &time.Time{}, true
	default:
		t, err := time.Parse(time.RFC3339, u)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "until must be an RFC 3339 instant or none"})
			return nil, false
		}
		return &t, true
	}
}

// seatOf is the credential id of the seat the page names by its published id,
// or empty for none.
func seatOf(src Source, key []byte, seat string, now time.Time) string {
	if seat == "" {
		return ""
	}
	var ids []string
	if l, ok := src.(SeatLister); ok {
		ids = l.SeatIDs()
	} else {
		for _, a := range src.Status(now, "").Auths {
			ids = append(ids, a.AuthID)
		}
	}
	for _, id := range ids {
		if hmac.Equal([]byte(publicID(key, id)), []byte(seat)) {
			return id
		}
	}
	return ""
}

// serveReset uses one of a grant's limit resets on the seat the request names
// by its published id: ?seat=<id>&grant=<grant id>&request=<request id>. It
// answers the endpoint's answer, or the reason no claim was answered: 409 for
// one never sent, 502 for one that may have reached the endpoint.
// ?seat=<id>&check=1 reads the seat again instead, and answers {"read": bool}.
// A reason reaches the page as the status view's errors do, without
// addresses, paths or the credential id.
func serveReset(w http.ResponseWriter, r *http.Request, src Source, key []byte) {
	if r.Method != http.MethodPost {
		setCommonHeaders(w)
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	c, ok := src.(Claimer)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "this build uses no resets"})
		return
	}
	q := r.URL.Query()
	authID := seatOf(src, key, q.Get("seat"), time.Now())
	if authID == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such seat"})
		return
	}
	if q.Get("check") == "1" {
		read, err := c.RecheckSeat(r.Context(), authID)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": resetError(err, key, authID)})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"read": read})
		return
	}
	if q.Get("grant") == "" || q.Get("request") == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "grant and request are required"})
		return
	}
	res, err := c.ClaimReset(r.Context(), authID, q.Get("grant"), q.Get("request"))
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, model.ErrClaimNotSent) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]string{"error": resetError(err, key, authID)})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// resetError is err's text for the page, through publicText, with the seat's
// credential id published.
func resetError(err error, key []byte, authID string) string {
	return publicText(err.Error(), strings.NewReplacer(authID, publicID(key, authID)))
}

// writeJSON answers status with body encoded as JSON under the common headers.
func writeJSON(w http.ResponseWriter, status int, body any) {
	encoded, err := json.Marshal(body)
	if err != nil {
		setCommonHeaders(w)
		http.Error(w, "encode failed", http.StatusInternalServerError)
		return
	}
	writeRawJSON(w, status, encoded)
}

// nonFiniteSentinel stands in for a float64 that JSON has no literal for. A
// utilization reading never reaches it, and the encoder renders it as one
// exact literal, which encodeData rewrites to null so the page reads the
// value as absent rather than as zero.
const nonFiniteSentinel = -math.MaxFloat64

// nonFiniteLiteral is how encoding/json renders nonFiniteSentinel.
// TestNonFiniteSurvivesEncoding holds the two together.
var nonFiniteLiteral = []byte("-1.7976931348623157e+308")

var jsonNull = []byte("null")

func encodeData(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.ReplaceAll(buf.Bytes(), nonFiniteLiteral, jsonNull), nil
}

// reduceForPage is the status as the page's route serves it, with every
// credential id and conversation key published under key. It copies every slice it rewrites, so the
// source's own state is untouched.
func reduceForPage(st model.Status, key []byte) model.Status {
	return reduceKeeping(st, key, len(st.Decisions))
}

// reduceKeeping is reduceForPage with the decision log cut to its newest
// kept entries. Ids are learned from the whole log first, so a note in a
// kept entry naming a seat only older entries name is still published.
func reduceKeeping(st model.Status, key []byte, kept int) model.Status {
	// The page reads the pace curve and the poll cadence out of the config and
	// nothing else. The rest is operator configuration, the usage endpoint
	// above all: it is operator-set and may name internal infrastructure. A
	// cadence names nothing, and the page states it beside the countdown.
	st.Config = model.Config{
		Enabled: st.Config.Enabled,
		Pace:    finitePace(st.Config.Pace),
		Quota:   model.QuotaConfig{PollInterval: st.Config.Quota.PollInterval},
	}

	publish := func(id string) string { return publicID(key, id) }
	ids := authIDReplacer(st, publish)

	// The cap applies before the rewrite, so a store running to
	// affinity.max-sessions costs only the rows the response carries.
	bindingModels := countBindingModels(st.Bindings)
	if total := len(st.Bindings); total > maxStatusBindings {
		st.BindingsTotal = total
		st.Bindings = st.Bindings[:maxStatusBindings]
	}

	warnings := make([]string, 0, len(st.Warnings))
	for _, w := range st.Warnings {
		warnings = append(warnings, publicText(w, ids))
	}
	st.Warnings = warnings

	names := publicSeatLabels(st.Auths, publish)
	auths := make([]model.AuthStatus, len(st.Auths))
	for i, a := range st.Auths {
		a.Label = names[i]
		a.Email = maskEmail(seatEmail(a))
		// The file name carries the account's local part more often than not,
		// and everything it distinguishes is already in Label.
		a.Name = ""
		a.BindingModels = bindingModels[a.AuthID]
		a.AuthID = publish(a.AuthID)
		a.Snapshot.AuthID = publish(a.Snapshot.AuthID)
		// The host's runtime credential index is a digest of the credential's
		// file path, and no view on the page reads it.
		a.Snapshot.AuthIndex = ""
		a.Snapshot.Label = names[i]
		a.Snapshot.Err = publicText(a.Snapshot.Err, ids)
		a.Snapshot.Windows = finiteWindows(a.Snapshot.Windows)
		a.History = finiteHistory(a.History)
		a.Score = finiteScore(a.Score)
		a.Score.AuthID = publish(a.Score.AuthID)
		if a.Login != nil {
			// A personal account's organization is named after its email.
			login := *a.Login
			if login.Team != "" {
				login.TeamID = publish("team:" + login.Team)
			}
			login.Team = bareEmail.ReplaceAllStringFunc(login.Team, maskEmail)
			a.Login = &login
		}
		if a.Boost != nil {
			boost := *a.Boost
			boost.AuthID = a.AuthID
			a.Boost = &boost
		}
		if a.Ceiling != nil {
			ceiling := *a.Ceiling
			ceiling.AuthID = a.AuthID
			a.Ceiling = &ceiling
		}
		if a.Pause != nil {
			pause := *a.Pause
			pause.AuthID = a.AuthID
			a.Pause = &pause
		}
		auths[i] = a
	}
	st.Auths = auths

	st.Decisions = st.Decisions[:kept]
	decisions := make([]model.Decision, len(st.Decisions))
	for i, d := range st.Decisions {
		d.SessionKey = publish(d.SessionKey)
		d.ChosenAuthID = publish(d.ChosenAuthID)
		d.PreviousAuthID = publish(d.PreviousAuthID)
		d.Note = publicText(d.Note, ids)
		if len(d.Scores) > 0 {
			scores := make([]model.Score, len(d.Scores))
			for j, s := range d.Scores {
				s = finiteScore(s)
				s.AuthID = publish(s.AuthID)
				scores[j] = s
			}
			d.Scores = scores
		}
		decisions[i] = d
	}
	st.Decisions = decisions

	bindings := make([]model.Binding, len(st.Bindings))
	for i, b := range st.Bindings {
		// A conversation key digests the conversation's opening when the
		// request names no session, so the bare key would confirm a guessed
		// prompt. Keyed like an id, it still joins a binding to its decisions.
		b.SessionKey = publish(b.SessionKey)
		b.AuthID = publish(b.AuthID)
		bindings[i] = b
	}
	st.Bindings = bindings
	return st
}

// countBindingModels counts bindings by credential id, then model id.
func countBindingModels(bindings []model.Binding) map[string]map[string]int {
	counts := make(map[string]map[string]int)
	for _, b := range bindings {
		if counts[b.AuthID] == nil {
			counts[b.AuthID] = make(map[string]int)
		}
		counts[b.AuthID][b.Model]++
	}
	return counts
}

// publicIDBytes is how much of an HMAC-SHA256 a published credential id,
// conversation key or login team carries: 8 bytes, so 16 hex characters. Across the 65536
// bindings affinity.max-sessions allows by default, the birthday bound on 64
// bits stays near 1e-10, so the published form is injective in practice and the
// joins between the page's tables hold.
const publicIDBytes = 8

// publicID is the form this route publishes a credential id, conversation key
// or login team in, keyed with key. CLIProxyAPI names a Claude OAuth credential file
// after the account and falls back to that name for the id, so the real id is
// routinely an email address. An empty id stays empty, which is how a decision
// records having no previous credential or no session.
func publicID(key []byte, id string) string {
	if id == "" {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id))
	return hex.EncodeToString(mac.Sum(nil)[:publicIDBytes])
}

// authIDReplacer substitutes the published id for every credential id the
// status carries, for the free text that names a credential rather than
// carrying it in a field: an operator warning and a decision note both quote
// the id whole. publish is the published form of an id.
//
// Longest first, so an id that is a suffix of another does not consume it, and
// a Replacer never rescans what it has written.
func authIDReplacer(st model.Status, publish func(string) string) *strings.Replacer {
	seen := make(map[string]struct{})
	ids := make([]string, 0, len(st.Auths))
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, a := range st.Auths {
		add(a.AuthID)
		add(a.Snapshot.AuthID)
		add(a.Score.AuthID)
	}
	for _, b := range st.Bindings {
		add(b.AuthID)
	}
	for _, d := range st.Decisions {
		add(d.ChosenAuthID)
		add(d.PreviousAuthID)
		for _, s := range d.Scores {
			add(s.AuthID)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		if n := len(b) - len(a); n != 0 {
			return n
		}
		return strings.Compare(a, b)
	})
	pairs := make([]string, 0, 2*len(ids))
	for _, id := range ids {
		pairs = append(pairs, id, publish(id))
	}
	return strings.NewReplacer(pairs...)
}

// absoluteURL matches a scheme-qualified URL, which ends at the first space or
// quote: a transport error quotes one inside its message.
var absoluteURL = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"']*`)

// absolutePath is a filesystem path an os error names, which would tell anyone
// looking at the page where the host keeps its credentials.
var absolutePath = regexp.MustCompile(`(?:^|[\s"'(:])(?:/[^\s"'():]+){2,}`)

// windowsPath is a Windows filesystem path, drive-qualified or UNC (the \\?\
// long-path form among them), which an os error on that platform names. A
// segment may hold a space, as a user profile directory often does, so the
// path runs to the delimiter an os error closes it with rather than to the
// first space.
var windowsPath = regexp.MustCompile(`(?:\b[A-Za-z]:[\\/]|\\\\[^\s"'\\]+\\(?:[A-Za-z]:\\)?)(?:[^"'():;,\n]*[^\s"'():;,])?`)

// homePath is a path relative to a home directory, ~/ or ~user/.
var homePath = regexp.MustCompile(`(?:^|[\s"'(:=])~[A-Za-z0-9._-]*/[^\s"'():]*`)

// networkAddress is a host a Go transport error names without a scheme: an
// IPv4 or bracketed IPv6 address with or without its port, and a host name
// carrying a port, as a dial error quotes them.
var networkAddress = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b` +
	`|\[[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[0-9A-Za-z._-]+)?\](?::\d{1,5})?` +
	`|\b(?:localhost|[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+):\d{1,5}\b`)

// authIndexValue is the credential index a host error quotes, such as "auth
// not found for auth_index 3f9a…". The index is a digest of the credential
// file's path that the page withholds everywhere else.
var authIndexValue = regexp.MustCompile(`(?i)(auth_?index"?[\s:=]+"?)[0-9a-f][^\s",;:().}\]/&]*`)

// lookupHost is the host a failed name resolution names, which carries no
// port: "lookup usage.corp.internal on 192.168.1.1:53" or "lookup
// usage.corp.internal: no such host".
var lookupHost = regexp.MustCompile(`\blookup [^\s:]+`)

// certificateNames is the name list a certificate mismatch quotes, which runs
// to the end of the error.
var certificateNames = regexp.MustCompile(`\b(certificate is (?:valid for|not valid for any names, but wanted to match)) [^:;"]+`)

// bareEmail matches an account address inside free text. A credential this
// status no longer holds a row for is still named by a decision note that
// outlives it, and that name is an email address.
var bareEmail = regexp.MustCompile(`[^\s"'<>@]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`)

// publicText is operator-facing free text with everything it quotes that this
// route otherwise withholds taken out: URLs and network addresses, because a
// failing poll quotes the transport error and that error names the usage
// endpoint or the resolver, filesystem paths, and credential identity, because
// a warning and a decision note both name the credential they concern, and a
// credential's auth index, which a host error quotes.
func publicText(s string, ids *strings.Replacer) string {
	if s == "" {
		return ""
	}
	s = absoluteURL.ReplaceAllString(s, "…")
	s = windowsPath.ReplaceAllString(s, "…")
	for _, re := range []*regexp.Regexp{absolutePath, homePath} {
		s = re.ReplaceAllStringFunc(s, keepDelimiter)
	}
	s = certificateNames.ReplaceAllString(s, "$1 …")
	s = lookupHost.ReplaceAllString(s, "lookup …")
	s = networkAddress.ReplaceAllString(s, "…")
	s = authIndexValue.ReplaceAllString(s, "${1}…")
	s = ids.Replace(s)
	return bareEmail.ReplaceAllStringFunc(s, maskEmail)
}

// keepDelimiter is the placeholder for a path match that may have opened on
// the delimiter before the path: the delimiter stays and the path goes.
func keepDelimiter(m string) string {
	if m[0] == '/' || m[0] == '~' {
		return "…"
	}
	return m[:1] + "…"
}

// seatEmail is the account address a credential row carries: the host's email
// field, else a label the host filled in from that same address.
func seatEmail(a model.AuthStatus) string {
	if a.Email != "" {
		return a.Email
	}
	if bareEmail.MatchString(a.Label) && maskEmail(a.Label) != a.Label {
		return a.Label
	}
	return ""
}

// publicSeatLabels is the Label of every seat, in row order, as the page's
// route serves it. Every name is unique across the
// rows, so the two credentials one account holds in two organizations stay
// apart on the page.
//
// A name comes from the first of these that yields one: a label the operator
// set on the host, the credential's file name with the account address taken
// out of it, and the masked address. Two rows that still share a name each
// carry a tag of their published id, publish(AuthID), which is stable across
// restarts while the key it is derived with persists.
func publicSeatLabels(auths []model.AuthStatus, publish func(string) string) []string {
	names := make([]string, len(auths))
	count := make(map[string]int, len(auths))
	for i, a := range auths {
		email := seatEmail(a)
		residue := fileNameResidue(a.Name, email, a.Provider)
		switch {
		case a.Label != "" && a.Label != email:
			names[i] = maskEmail(a.Label)
		case residue != "":
			names[i] = residue
		default:
			names[i] = maskEmail(email)
		}
		count[names[i]]++
	}
	for i, a := range auths {
		if count[names[i]] < 2 {
			continue
		}
		// An empty id hashes to nothing; the row index stands in for it.
		tag := "#" + publish(a.AuthID)
		if len(tag) < 1+seatTagLen {
			tag = "#" + strconv.Itoa(i)
		} else {
			tag = tag[:1+seatTagLen]
		}
		if names[i] == "" {
			names[i] = tag
		} else {
			names[i] += " " + tag
		}
	}
	return names
}

// seatTagLen is how many hex characters of the published id a seat tag
// carries. Four is short enough to read aloud and, with sixteen bits, keeps a
// pool of a dozen same-named seats clear of collisions in practice.
const seatTagLen = 4

// nameSeparators are the characters a credential file name uses between its
// parts, which a removed part leaves dangling.
const nameSeparators = "-_. "

// fileNameResidue is what an operator wrote into a credential file name over
// and above what the host derives: the extension, the provider, and the
// account address or its local part are taken out, and the separators they
// leave behind are trimmed. The host's default name is the address alone, so
// its residue is empty.
func fileNameResidue(name, email, provider string) string {
	if name == "" {
		return ""
	}
	name = strings.TrimSuffix(name, ".json")
	name = bareEmail.ReplaceAllString(name, "")
	if email != "" {
		name = deleteFold(name, email)
		if at := strings.Index(email, "@"); at > 0 {
			name = deleteFold(name, email[:at])
		}
	}
	if provider != "" {
		trimmed := strings.TrimLeft(name, nameSeparators)
		if len(trimmed) > len(provider) && strings.EqualFold(trimmed[:len(provider)], provider) &&
			strings.ContainsRune(nameSeparators, rune(trimmed[len(provider)])) {
			name = trimmed[len(provider):]
		}
	}
	for {
		next := strings.Trim(name, nameSeparators)
		next = strings.ReplaceAll(next, "--", "-")
		if next == name {
			return name
		}
		name = next
	}
}

// deleteFold removes every case-insensitive occurrence of old from s. It
// matches on s itself, because a lowercased copy is not byte-aligned with it:
// a letter such as U+023A or the Kelvin sign changes length when lowercased.
func deleteFold(s, old string) string {
	if old == "" {
		return s
	}
	return regexp.MustCompile("(?i)"+regexp.QuoteMeta(old)).ReplaceAllLiteralString(s, "")
}

// maskEmail masks an account email down to its first letter and domain. The
// host label falls back to the credential's email address, which this route
// would otherwise hand to anyone who can reach the port. The domain is kept
// whole, and that is the page's contract: a published address names the
// organization a seat belongs to, which the operator reads it for, and never
// the account. A string that is not an email comes back unchanged.
func maskEmail(addr string) string {
	at := strings.LastIndex(addr, "@")
	if at <= 0 || at == len(addr)-1 {
		return addr
	}
	local, domain := addr[:at], addr[at+1:]
	if !strings.Contains(domain, ".") || strings.ContainsAny(domain, " \t") {
		return addr
	}
	first := []rune(local)[0]
	return string(first) + "…@" + domain
}

// finite replaces a value JSON cannot express with the sentinel encodeData
// turns into null.
func finite(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nonFiniteSentinel
	}
	return f
}

func finiteWindows(windows []model.Window) []model.Window {
	if len(windows) == 0 {
		return []model.Window{}
	}
	out := make([]model.Window, len(windows))
	for i, w := range windows {
		w.Utilization = finite(w.Utilization)
		out[i] = w
	}
	return out
}

// finiteHistory replaces every non-finite sample utilization with the
// sentinel. Sample.MarshalJSON refuses a non-finite value outright, so one
// such sample would otherwise fail the whole status encode.
func finiteHistory(hs []model.WindowHistory) []model.WindowHistory {
	if len(hs) == 0 {
		return hs
	}
	out := make([]model.WindowHistory, len(hs))
	for i, h := range hs {
		cycles := make([]model.Cycle, len(h.Cycles))
		for j, c := range h.Cycles {
			samples := make([]model.Sample, len(c.Samples))
			for k, s := range c.Samples {
				s.Utilization = finite(s.Utilization)
				samples[k] = s
			}
			c.Samples = samples
			cycles[j] = c
		}
		h.Cycles = cycles
		out[i] = h
	}
	return out
}

func finiteScore(s model.Score) model.Score {
	s.Cost = finite(s.Cost)
	if len(s.Windows) == 0 {
		return s
	}
	out := make([]model.WindowScore, len(s.Windows))
	for i, ws := range s.Windows {
		ws.Elapsed = finite(ws.Elapsed)
		ws.Target = finite(ws.Target)
		ws.Utilization = finite(ws.Utilization)
		ws.Slack = finite(ws.Slack)
		ws.Weight = finite(ws.Weight)
		out[i] = ws
	}
	s.Windows = out
	return s
}

func finitePace(p model.PaceConfig) model.PaceConfig {
	p.CurveExponent = finite(p.CurveExponent)
	p.Steepness = finite(p.Steepness)
	p.LandingTarget = finite(p.LandingTarget)
	p.WeeklyWeight = finite(p.WeeklyWeight)
	p.SessionWeight = finite(p.SessionWeight)
	p.ScopedWeight = finite(p.ScopedWeight)
	return p
}
