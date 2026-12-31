// Package model holds the domain types shared by the quota, pace, session,
// runtime, and web packages. It depends on nothing else in this module so any
// package may import it without creating a cycle.
package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// WindowKind identifies which Anthropic rate-limit window a reading describes.
type WindowKind string

const (
	// WindowSession is the rolling 5-hour session window.
	WindowSession WindowKind = "five_hour"
	// WindowWeekly is the 7-day all-models window. Its reset is a fixed
	// per-account anchor rather than a rolling offset from first use.
	WindowWeekly WindowKind = "seven_day"
	// WindowWeeklyScoped is a model-family weekly cap (Opus, Sonnet, Fable).
	// Scope carries the family name.
	WindowWeeklyScoped WindowKind = "weekly_scoped"
)

// Length is how long one cycle of a window of kind k lasts.
func (k WindowKind) Length() time.Duration {
	if k == WindowSession {
		return SessionDuration
	}
	return WeeklyDuration
}

// Model families. The usage endpoint names them in scope.model.display_name
// and WindowWeeklyScoped.Scope carries the same spelling, so both parsers and
// the scorer key on these exact strings.
const (
	FamilyOpus   = "Opus"
	FamilySonnet = "Sonnet"
	FamilyFable  = "Fable"
	FamilyHaiku  = "Haiku"
)

// Families lists every known family, in the order a model id is matched
// against them.
var Families = []string{FamilyOpus, FamilySonnet, FamilyFable, FamilyHaiku}

// FamilyOf folds a model id, a usage-endpoint display name such as
// "Claude Sonnet 4.5", or a header claim such as "seven_day_opus" onto its
// family. It matches case-insensitively on the family token and returns ""
// when no family matches, in which case the model has no scoped window.
func FamilyOf(s string) string {
	lower := strings.ToLower(s)
	for _, f := range Families {
		if strings.Contains(lower, strings.ToLower(f)) {
			return f
		}
	}
	return ""
}

// Window durations. Anthropic publishes no absolute token caps, so a window is
// only ever expressed as a utilization fraction plus a reset instant, and the
// duration is needed to convert a reset instant into elapsed fraction.
const (
	SessionDuration = 5 * time.Hour
	WeeklyDuration  = 7 * 24 * time.Hour
)

// Status values from the Anthropic-Ratelimit-Unified-*-Status headers.
const (
	StatusAllowed        = "allowed"
	StatusAllowedWarning = "allowed_warning"
	StatusRejected       = "rejected"
)

// Severity values from the /api/oauth/usage limits[] array.
const (
	SeverityNormal   = "normal"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Window is one rate-limit window reading for one credential.
//
// Utilization is normalized to 0..1 regardless of source: the usage endpoint
// reports 0..100 while the response headers report 0..1. Values above 1 are
// legitimate and occur when usage runs past a window's cap.
type Window struct {
	Kind        WindowKind    `json:"kind"`
	Scope       string        `json:"scope,omitempty"`
	Utilization float64       `json:"utilization"`
	ResetsAt    time.Time     `json:"resets_at"`
	Duration    time.Duration `json:"duration"`
	Status      string        `json:"status,omitempty"`
	Severity    string        `json:"severity,omitempty"`
	// Active marks the window the provider currently treats as binding.
	Active bool `json:"active"`
	// Derived marks a utilization the reading did not state: a family cap the
	// response headers refuse without reporting, standing in the 7-day
	// figure. Such a reading carries the refusal and is not recorded as the
	// cap's history.
	Derived bool `json:"-"`
}

// Elapsed is the fraction of the window that has passed, clamped to 0..1. A
// zero ResetsAt means no window is open, which reports 0.
func (w Window) Elapsed(now time.Time) float64 {
	if w.ResetsAt.IsZero() || w.Duration <= 0 {
		return 0
	}
	remaining := w.ResetsAt.Sub(now)
	if remaining <= 0 {
		return 1
	}
	if remaining >= w.Duration {
		return 0
	}
	return 1 - remaining.Seconds()/w.Duration.Seconds()
}

// Blocking reports whether the provider has already refused this window. Only
// an observed refusal counts: the status field is set from a response the
// provider actually rejected, so it names a request that failed rather than
// one predicted to.
func (w Window) Blocking() bool {
	return w.Status == StatusRejected
}

// BearsOn reports whether this window caps a request for a model family. The
// session and all-models weekly windows cap every request; a scoped weekly
// window caps only its own family, and an empty family names no scoped window,
// so every scoped cap is another family's.
//
// This is the definition of "does this cap apply to this model": the scorer,
// the pick and the status app all answer it from here.
func (w Window) BearsOn(family string) bool {
	switch w.Kind {
	case WindowSession, WindowWeekly:
		return true
	case WindowWeeklyScoped:
		return family != "" && FamilyOf(w.Scope) == family
	}
	return false
}

// Sample is one utilization observation of one window. It travels as the
// two-element array [unix_seconds, utilization], which is a third of the size
// of an object with two keys over the thousands of samples a status response
// carries.
type Sample struct {
	At          time.Time
	Utilization float64
}

// Usable reports whether the sample's utilization is a finite, non-negative
// fraction; the status page's stand-in for a reading that is not a number is
// not.
func (s Sample) Usable() bool {
	return s.Utilization >= 0 && !math.IsInf(s.Utilization, 1)
}

// MarshalJSON writes [unix_seconds, utilization].
func (s Sample) MarshalJSON() ([]byte, error) {
	if math.IsNaN(s.Utilization) || math.IsInf(s.Utilization, 0) {
		return nil, fmt.Errorf("sample utilization %v is not finite", s.Utilization)
	}
	return []byte("[" + strconv.FormatInt(s.At.Unix(), 10) + "," + strconv.FormatFloat(s.Utilization, 'g', -1, 64) + "]"), nil
}

// UnmarshalJSON reads the array MarshalJSON writes. The instant is UTC at
// second precision, which is the precision the array carries.
func (s *Sample) UnmarshalJSON(b []byte) error {
	var raw [2]float64
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	s.At = time.Unix(int64(raw[0]), 0).UTC()
	s.Utilization = raw[1]
	return nil
}

// Cycle is one pass through a window: the samples observed while the window
// carried one reset instant. A window that rolls over starts a new cycle, so
// the boundary between two cycles is where a chart breaks its line rather than
// drawing utilization falling back to zero. ResetsAt is zero for a cycle whose
// readings never carried a reset.
//
// A sample reconstructed from a token log rather than read from the provider
// is an estimate: its shape is exact and its level fitted. Estimated marks a
// cycle whose every sample is one. A cycle that holds estimated samples ahead
// of observed ones carries EstimatedUntil instead, the instant of its last
// estimated sample; every sample at or before it is an estimate. A cycle with
// neither is observed throughout.
type Cycle struct {
	ResetsAt       time.Time  `json:"resets_at"`
	Samples        []Sample   `json:"samples"`
	Estimated      bool       `json:"estimated,omitempty"`
	EstimatedUntil *time.Time `json:"estimated_until,omitempty"`
	// ClearedAt is when the first fallen reading of the clearing that opened
	// the cycle was taken, where the cycle opens on a later, lower reading;
	// zero otherwise.
	ClearedAt time.Time `json:"cleared_at,omitzero"`
}

// SampleEstimated reports whether a sample of the cycle is an estimate.
func (c Cycle) SampleEstimated(s Sample) bool {
	return c.Estimated || (c.EstimatedUntil != nil && !s.At.After(*c.EstimatedUntil))
}

// WindowHistory is the recorded utilization and refusal spans of one window of
// one credential, oldest cycle first and oldest sample first within a cycle. It carries no
// identity beyond the window's own, so the page's status route serves it as
// is.
type WindowHistory struct {
	Kind   WindowKind `json:"kind"`
	Scope  string     `json:"scope,omitempty"`
	Cycles []Cycle    `json:"cycles"`
	// Locks are the spans in which the provider refused requests on this
	// window, oldest first and disjoint. Only the newest can be ongoing.
	Locks []Lock `json:"locks,omitempty"`
}

// LockEnd names what ended a refusal span.
type LockEnd string

const (
	// LockEndReset is a span that ran to a reset: the one its refusals
	// expected, or the window rolling onto a new reset, earlier or later.
	LockEndReset LockEnd = "reset"
	// LockEndServed is a span ended by a request for a model the window caps,
	// admitted after the span's latest refusal.
	LockEndServed LockEnd = "served"
	// LockEndCleared is a span ended by the provider clearing the window's
	// usage early and keeping its reset.
	LockEndCleared LockEnd = "cleared"
)

// Lock is one span in which the provider refused requests on a window, its
// ends in Unix seconds. End is empty while the span is ongoing, and To is
// then the reset its latest refusal expected. A span that ended before that
// reset keeps it in Expected; zero otherwise.
type Lock struct {
	From     int64   `json:"from"`
	To       int64   `json:"to"`
	End      LockEnd `json:"end,omitempty"`
	Expected int64   `json:"expected,omitempty"`
}

// ExpectedEnd is the reset the span's latest refusal expected, whether or not
// the span ran to it.
func (l Lock) ExpectedEnd() int64 {
	if l.Expected != 0 {
		return l.Expected
	}
	return l.To
}

// Rise is how much of the window was used from since to the newest sample:
// within each cycle, its last level less its level at since, and a cycle
// that began after since counts from nothing. A cycle's level at an instant
// is its latest sample at or before it, and a cycle with no sample by since
// counts from its first. A sample that is not Usable is skipped.
func (h WindowHistory) Rise(since time.Time) float64 {
	rise := 0.0
	for _, c := range h.Cycles {
		var first, atSince, last *Sample
		for i := range c.Samples {
			s := &c.Samples[i]
			if !s.Usable() {
				continue
			}
			if first == nil {
				first = s
			}
			if !s.At.After(since) {
				atSince = s
			}
			last = s
		}
		if last == nil || last.At.Before(since) {
			continue
		}
		base := 0.0
		switch {
		case !c.ResetsAt.Add(-h.Kind.Length()).Before(since):
		case atSince != nil:
			base = atSince.Utilization
		default:
			base = first.Utilization
		}
		rise += max(0, last.Utilization-base)
	}
	return rise
}

// Samples counts the samples across every cycle.
func (h WindowHistory) Samples() int {
	n := 0
	for _, c := range h.Cycles {
		n += len(c.Samples)
	}
	return n
}

// Source identifies where a snapshot's readings came from.
const (
	// SourceUsageEndpoint is an active GET of /api/oauth/usage. It covers
	// every window including those for models the credential has not served.
	SourceUsageEndpoint = "usage-endpoint"
	// SourceResponseHeaders is a passive read of the unified rate-limit
	// headers on a real response. Free, but only for windows that traffic
	// has actually touched.
	SourceResponseHeaders = "response-headers"
)

// AuthSnapshot is the most recent quota reading for one credential.
type AuthSnapshot struct {
	AuthID     string    `json:"auth_id"`
	AuthIndex  string    `json:"auth_index,omitempty"`
	Label      string    `json:"label,omitempty"`
	Windows    []Window  `json:"windows"`
	ObservedAt time.Time `json:"observed_at"`
	Source     string    `json:"source"`
	// Err records the last fetch failure. A snapshot with Err set retains
	// whatever readings it already held.
	Err string `json:"err,omitempty"`
	// ErrCategory is the machine-readable class of Err, such as auth or
	// timeout, so the status app can render it without parsing the message.
	ErrCategory string `json:"err_category,omitempty"`
	// Resets is the seat's limit-reset grants as of its latest usage read,
	// and nil when that read carried no grants list it could read, or before
	// the first read since the plugin started.
	Resets *ResetGrants `json:"resets,omitempty"`
}

// Limit-reset grant types, as the usage endpoint names them.
const (
	ResetTypeFull    = "full"
	ResetTypeWeekly  = "weekly"
	ResetTypeSession = "session"
)

// ResetGrants is a seat's limit-reset grants: resets Anthropic hands an
// account, each used by hand on claude.ai or from the status page, which
// empty the windows they clear. A reset keeps each window's reset time, so it gives back what the
// window had used, to spend before that window resets.
type ResetGrants struct {
	Grants []ResetGrant `json:"grants"`
}

// ResetGrant is one grant of limit resets.
type ResetGrant struct {
	ID string `json:"id"`
	// Type is ResetTypeFull, ResetTypeWeekly or ResetTypeSession, or a type
	// the endpoint added since.
	Type string `json:"type"`
	// Family names the model family whose weekly cap the grant clears, for a
	// grant that clears such a cap and not the 7-day window, as a Fable reset
	// does.
	Family string `json:"family,omitempty"`
	Left   int    `json:"left"`
	// EndsAt is when the grant's unused resets expire.
	EndsAt *time.Time `json:"ends_at,omitempty"`
	// Clears lists the windows a reset empties.
	Clears []WindowRef `json:"clears"`
	// UsableNow reports whether a reset could be used now.
	UsableNow bool `json:"usable_now"`
	Paused    bool `json:"paused,omitempty"`
	// GivesBack marks a grant that also returns its family's use to the 7-day
	// window.
	GivesBack bool `json:"gives_back,omitempty"`
	// Unavailable is the endpoint's reason a reset cannot be used now.
	Unavailable string `json:"unavailable,omitempty"`
}

// Answers to a reset claim, as the endpoint names them. A claim the endpoint
// refuses names its reason in ResetClaim.Reason.
const (
	ClaimReset       = "reset"
	ClaimAlreadyUsed = "already_used"
	ClaimNotLimited  = "not_limited"
	ClaimCooldown    = "cooldown"
	ClaimIneligible  = "ineligible"
	ClaimUnavailable = "unavailable"
)

// ErrClaimNotSent is what errors.Is finds in an error that stopped a reset
// claim before it was sent, so no reset can have been used.
var ErrClaimNotSent = errors.New("the claim was not sent")

// ResetClaim is the endpoint's answer to a claim of one limit reset.
type ResetClaim struct {
	// Result is ClaimReset for a reset used, else why none was.
	Result string `json:"result"`
	Reason string `json:"reason,omitempty"`
	// ResetsLeft is the grant's resets left after the claim, nil when the
	// answer names none.
	ResetsLeft *int `json:"resets_left,omitempty"`
	// Cleared lists the windows the claim emptied.
	Cleared []WindowRef `json:"cleared"`
	// CooldownUntil is when the account may claim again, nil when the answer
	// names none.
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
}

// WindowRef names one window by its identity.
type WindowRef struct {
	Kind  WindowKind `json:"kind"`
	Scope string     `json:"scope,omitempty"`
}

// Window returns the reading for a kind and scope, and whether it exists.
func (s AuthSnapshot) Window(kind WindowKind, scope string) (Window, bool) {
	for _, w := range s.Windows {
		if w.Kind == kind && w.Scope == scope {
			return w, true
		}
	}
	return Window{}, false
}

// Stale reports whether the snapshot is older than the given bound.
func (s AuthSnapshot) Stale(now time.Time, maxAge time.Duration) bool {
	return s.ObservedAt.IsZero() || now.Sub(s.ObservedAt) > maxAge
}

// WindowScore is the pace evaluation of one window.
type WindowScore struct {
	Kind  WindowKind `json:"kind"`
	Scope string     `json:"scope,omitempty"`
	// Elapsed is the fraction of the window that has passed.
	Elapsed float64 `json:"elapsed"`
	// Target is the utilization the pace curve expects at Elapsed, or, for a
	// 5-hour window measured against pace.SessionLine, that line's level.
	Target float64 `json:"target"`
	// Lined marks an open 5-hour window measured against pace.SessionLine.
	Lined bool `json:"lined,omitempty"`
	// Utilization is the observed fraction consumed.
	Utilization float64 `json:"utilization"`
	// Slack is Target-Utilization, so it is positive when the window is
	// under-consumed relative to pace. Cost charges its negation, which is how
	// far the window runs over target; the status page prints that direction
	// instead of this one, and never the word.
	Slack float64 `json:"slack"`
	// Weight is the coefficient this window contributes with.
	Weight float64 `json:"weight"`
	// ResetsAt is carried through so the timeline view can plot the window
	// without a second lookup.
	ResetsAt time.Time `json:"resets_at"`
}

// Ineligibility reasons.
const (
	ReasonEligible   = ""
	ReasonRejected   = "provider-rejected"
	ReasonNoSnapshot = "no-snapshot"
	// ReasonSpent marks a credential whose bearing window the provider reports
	// as full: the endpoint says there is nothing left in that window.
	ReasonSpent = "spent"
	// ReasonCeiling marks a credential with a bearing window at or above the
	// ceiling an operator set on it: the plugin treats the window as full
	// although the provider would still serve it.
	ReasonCeiling = "at-ceiling"
	// ReasonPaused marks a credential an operator paused: the plugin sends
	// it nothing while the pause lasts, whatever its windows read.
	ReasonPaused = "paused"
	// ReasonFetchFailed marks a credential whose usage read has never
	// succeeded, so nothing is known about its caps. It is distinct from
	// ReasonNoWindow, which says the caps were read and none of them applies.
	ReasonFetchFailed = "fetch-failed"
	// ReasonNoWindow marks a snapshot that exists but has no window bearing on
	// the requested model, such as one holding only another family's cap.
	ReasonNoWindow = "no-bearing-window"
	// ReasonBadReading marks a snapshot whose utilization is not a finite
	// number, which no comparison can order safely.
	ReasonBadReading = "bad-reading"
	ReasonStale      = "stale-snapshot"
	// ReasonNotCandidate marks a credential the host does not offer: in a
	// pick, one outside its candidates; in the status view, one the host has
	// disabled or holds in a credential-wide cooldown.
	ReasonNotCandidate = "not-a-candidate"
)

// Score is the routing evaluation of one credential for one request.
type Score struct {
	AuthID string `json:"auth_id"`
	// Cost is how much a request on this credential costs the pool: the
	// weighted sum of how far each window runs over its target. Running over
	// target counts against the credential and running under counts for it,
	// so lower is better; SessionOnly orders credentials before Cost does.
	// Every term is one window's; nothing else enters it.
	Cost float64 `json:"cost"`
	// SessionOnly marks a credential with no weekly cap on the requested
	// model: no weekly window bears on it, so the 5-hour window is its only
	// quota there. That window resets several times a day rather than running
	// down over a week, so an eligible one ranks ahead of every credential
	// with a weekly cap that is not Boosted, whatever their costs.
	SessionOnly bool `json:"session_only,omitempty"`
	// Boosted marks a credential an operator boosted for the scored model
	// (Boost.Covers its family): eligible, it ranks ahead of every credential
	// that is not, SessionOnly ones included, whatever their costs. A boost
	// never makes an ineligible credential eligible.
	Boosted  bool          `json:"boosted,omitempty"`
	Windows  []WindowScore `json:"windows"`
	Eligible bool          `json:"eligible"`
	Reason   string        `json:"reason,omitempty"`
}

// Decision kinds.
const (
	// DecisionAffinityHit reuses an existing session binding.
	DecisionAffinityHit = "affinity-hit"
	// DecisionColdPick selects a credential without following a binding: for
	// a request with no live binding, or for a pinned request routed off its
	// binding's seat, which leaves the binding in place.
	DecisionColdPick = "cold-pick"
	// DecisionFailover moves a conversation off the credential it is bound to:
	// the host no longer offers it, it is held or refused, or a higher priority
	// tier is free again.
	DecisionFailover = "failover"
	// DecisionDeclined hands the choice back to the host, which offers it to
	// the next scheduler plugin (8.1.1+) or its own selector.
	DecisionDeclined = "declined"
)

// Decision records one routing outcome for the status and timeline views.
type Decision struct {
	At             time.Time `json:"at"`
	SessionKey     string    `json:"session_key,omitempty"`
	Model          string    `json:"model"`
	Provider       string    `json:"provider"`
	ChosenAuthID   string    `json:"chosen_auth_id,omitempty"`
	PreviousAuthID string    `json:"previous_auth_id,omitempty"`
	Kind           string    `json:"kind"`
	// Note explains a declined or unusual decision.
	Note string `json:"note,omitempty"`
	// Scores holds the evaluation of every candidate, so the UI can show why
	// the winner won.
	Scores []Score `json:"scores,omitempty"`
	// Subagent marks a request routed as a child of another session.
	Subagent bool `json:"subagent"`
}

// Binding pins one conversation to one credential so Anthropic prompt caches
// keep hitting. Caches are isolated between organizations, so moving a live
// conversation to another credential guarantees a full cache miss.
//
// A binding is scoped per provider and model as well as per conversation,
// because prompt caches are per model and different models may be served by
// different credential sets. SessionKey is the bare conversation key, the same
// value Decision.SessionKey carries. The JSON names are also the bindings
// file's format, so renaming one needs a new bindings file version, or the
// next update restores bindings that are lost or never match.
type Binding struct {
	SessionKey string    `json:"session_key"`
	Provider   string    `json:"provider"`
	Model      string    `json:"model"`
	AuthID     string    `json:"auth_id"`
	BoundAt    time.Time `json:"bound_at"`
	LastSeen   time.Time `json:"last_seen"`
	Hits       int       `json:"hits"`
}

// CacheStats accumulates the cache-token counters reported by the host for one
// credential, which is how the plugin measures whether its routing is actually
// preserving caches.
type CacheStats struct {
	Requests            int64 `json:"requests"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens"`
	FreshInputTokens    int64 `json:"fresh_input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
}

// PluginInfo identifies the running plugin build and its host to the status
// app.
type PluginInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	// HostSchemaVersion is the RPC contract version the host announced at
	// registration.
	HostSchemaVersion uint32 `json:"host_schema_version"`
	// SchemaVersion is the RPC contract version the plugin declared back. The
	// host HTML-escapes the strings of a management JSON body below version 6.
	SchemaVersion uint32    `json:"schema_version"`
	StartedAt     time.Time `json:"started_at"`
}

// AuthStatus is one credential's row in the status app: the host's view of
// it, its latest quota reading, and its pace evaluation for one model.
type AuthStatus struct {
	AuthID string `json:"auth_id"`
	// Label is the host's operator-facing name: the credential's label field,
	// else its account email. Two credentials of one account share it.
	Label string `json:"label,omitempty"`
	// Name is the credential file name as the host lists it. Files in one
	// directory are distinct, so it tells two credentials of one account
	// apart where Label cannot.
	Name string `json:"name,omitempty"`
	// Email is the account address the host reads off the credential.
	Email    string `json:"email,omitempty"`
	Provider string `json:"provider,omitempty"`
	Priority int    `json:"priority"`
	// HostStatus is the credential state the host reports, such as active,
	// disabled or unavailable.
	HostStatus string `json:"host_status,omitempty"`
	// HostHeldUntil is when the host's cooldown on an unavailable credential
	// ends; nil when the host names no instant ahead.
	HostHeldUntil *time.Time   `json:"host_held_until,omitempty"`
	Snapshot      AuthSnapshot `json:"snapshot"`
	// ReadThrottled marks a last usage read whose 429 the poll took for the
	// endpoint throttling the caller, rather than refusing this seat alone.
	ReadThrottled bool `json:"read_throttled,omitempty"`
	// Score is the pace evaluation for Status.Model at Status.Now.
	Score Score `json:"score"`
	// Bindings counts live conversations pinned to this credential.
	Bindings int        `json:"bindings"`
	Cache    CacheStats `json:"cache"`
	// History is each window's recorded utilization, thinned to what a chart
	// can draw, with every refusal span. No identity travels in it.
	History []WindowHistory `json:"history"`
	// Spend is what the plugin saw spent on the credential in each finished
	// hour, and SpendNow in the hour under way, by model family.
	Spend    []FamilySpend `json:"spend,omitempty"`
	SpendNow []FamilySpend `json:"spend_now,omitempty"`
	// Login is what the plugin can tell about the credential's OAuth login;
	// nil for a credential with no OAuth login or none read yet.
	Login *Login `json:"login,omitempty"`
	// Boost is the operator's live boost on the credential; nil when none.
	Boost *Boost `json:"boost,omitempty"`
	// BoostsEnded is the operator's ended boosts on the credential, oldest
	// first, at most BoostsEndedMax of them.
	BoostsEnded []BoostSpan `json:"boosts_ended,omitempty"`
	// Ceiling is the operator's ceiling on the credential; nil when none.
	Ceiling *Ceiling `json:"ceiling,omitempty"`
	// Pause is the operator's live pause on the credential; nil when none.
	Pause *Pause `json:"pause,omitempty"`
}

// Held reports whether the operator holds the credential off family's requests
// at now: it is paused, or its reading stands at its ceiling.
func (a AuthStatus) Held(family string, now time.Time) bool {
	return a.Pause != nil || a.Ceiling != nil && a.Ceiling.Reached(a.Snapshot.Windows, family, now)
}

// Ceiling bounds, as fractions of a window.
const (
	CeilingMin = 0.01
	CeilingMax = 0.99
)

// Ceiling is an operator's limit on how full the plugin lets one credential's
// windows get, set window by window. Once a window bearing on a request
// reaches its level, the plugin sends that request elsewhere: it starts no
// conversation there, moves the conversations bound there, and when every
// other seat is unusable, declines with the credential excluded rather than
// send it there. A window with no level never holds the credential. Each
// level stands until its own Until or until the operator clears it, and
// holds the credential off only until its window resets. A credential with
// no level left that holds has no ceiling.
type Ceiling struct {
	AuthID string `json:"auth_id"`
	// Levels maps a window's CeilingKey to its level.
	Levels map[string]CeilingLevel `json:"levels"`
	// SetAt is when a level last changed.
	SetAt time.Time `json:"set_at"`
}

// CeilingLevel is a ceiling's level on one window and how long it lasts.
type CeilingLevel struct {
	// Level is a fraction that passes ValidCeilingLevel.
	Level float64 `json:"level"`
	// Span is the boost span the level lasts for; "" stands for
	// BoostUntilCleared.
	Span string `json:"span,omitempty"`
	// Until is when the level ends; zero for one that lasts until cleared.
	Until time.Time `json:"until"`
	// Since is when the level's span began. A BoostReset span set since
	// then also ends when the window resets earlier than Until; zero for a
	// level that predates the field, which ends at Until alone.
	Since time.Time `json:"since,omitzero"`
}

// ErrCeilingEndChanged is the error a ceiling write that names the end it
// expects returns when the level would end elsewhere: the level it keeps the
// end of has ended or changed, or the window's reset has moved, since the
// writer read it. A clear that names the end it expects returns it when the
// level in force ends elsewhere.
var ErrCeilingEndChanged = errors.New("the level's end has changed since it was read")

// ErrPauseEndChanged is the error a pause write that names the end it expects
// returns when the pause would end elsewhere: the reset it lasts until has
// moved, or is no longer read, since the writer read it. A clear that names
// the end it expects returns it when the pause in force ends elsewhere.
var ErrPauseEndChanged = errors.New("the pause's end has changed since it was read")

// ErrBoostEndChanged is the error a boost clear that names the end it
// expects returns when the boost in force ends elsewhere.
var ErrBoostEndChanged = errors.New("the boost's end has changed since it was read")

// CeilingEndTolerance is how far a level's end may lie from the end a writer
// expects and still count as that end: readings name a window's reset to
// the sub-second, and two readings of one reset differ by that much.
const CeilingEndTolerance = time.Minute

// EndsAt reports whether the level ends at want, within CeilingEndTolerance:
// a zero want is a level with no end.
func (l CeilingLevel) EndsAt(want time.Time) bool {
	if l.Until.IsZero() || want.IsZero() {
		return l.Until.IsZero() && want.IsZero()
	}
	d := l.Until.Sub(want)
	return d <= CeilingEndTolerance && d >= -CeilingEndTolerance
}

// Active reports whether the level holds at now.
func (l CeilingLevel) Active(now time.Time) bool {
	return l.Until.IsZero() || now.Before(l.Until)
}

// At returns c with only the levels that hold at now, and reports whether
// any does. It builds a new Levels map when it drops one, so a Ceiling shared
// with a reader is never written.
func (c Ceiling) At(now time.Time) (Ceiling, bool) {
	ended := 0
	for _, l := range c.Levels {
		if !l.Active(now) {
			ended++
		}
	}
	if ended > 0 {
		levels := make(map[string]CeilingLevel, len(c.Levels)-ended)
		for key, l := range c.Levels {
			if l.Active(now) {
				levels[key] = l
			}
		}
		c.Levels = levels
	}
	return c, len(c.Levels) > 0
}

// ceilingScopedPrefix opens the CeilingKey of a model-family weekly window.
const ceilingScopedPrefix = string(WindowWeeklyScoped) + ":"

// CeilingKey names w in Ceiling.Levels: "five_hour" for the 5-hour window,
// "seven_day" for the all-models weekly window, and "weekly_scoped:" plus the
// family for a model-family weekly window, such as "weekly_scoped:Fable". It
// returns "" for a model-family window of no known family, which no level
// can hold.
func CeilingKey(w Window) string {
	switch w.Kind {
	case WindowSession, WindowWeekly:
		return string(w.Kind)
	case WindowWeeklyScoped:
		if f := FamilyOf(w.Scope); f != "" {
			return ceilingScopedPrefix + f
		}
	}
	return ""
}

// ValidCeilingKey reports whether key is a CeilingKey an operator can set a
// level on: "five_hour", "seven_day", or "weekly_scoped:" plus a family in
// Families, spelled as Families spells it.
func ValidCeilingKey(key string) bool {
	switch key {
	case string(WindowSession), string(WindowWeekly):
		return true
	}
	family, ok := strings.CutPrefix(key, ceilingScopedPrefix)
	return ok && slices.Contains(Families, family)
}

// ValidCeilingLevel reports whether level is a ceiling an operator can set.
func ValidCeilingLevel(level float64) bool {
	return level >= CeilingMin-1e-9 && level <= CeilingMax+1e-9 && math.Abs(level*100-math.Round(level*100)) < 1e-9
}

// WithLevel returns c holding the levels that hold at now, with key's level
// set to l and SetAt at now. It builds a new Levels map, so a Ceiling shared
// with a reader is never written. The caller validates key and l.
func (c Ceiling) WithLevel(key string, l CeilingLevel, now time.Time) Ceiling {
	c, _ = c.At(now)
	levels := make(map[string]CeilingLevel, len(c.Levels)+1)
	maps.Copy(levels, c.Levels)
	levels[key] = l
	c.Levels = levels
	c.SetAt = now
	return c
}

// WithoutLevel returns c holding the levels that hold at now, with key's
// level cleared and SetAt at now, and reports whether key had a level that
// held; c with its ended levels dropped and false when it had none. It builds a new Levels map,
// as WithLevel does. A result with no level left stands for no ceiling.
func (c Ceiling) WithoutLevel(key string, now time.Time) (Ceiling, bool) {
	c, _ = c.At(now)
	if _, ok := c.Levels[key]; !ok {
		return c, false
	}
	levels := maps.Clone(c.Levels)
	delete(levels, key)
	c.Levels = levels
	c.SetAt = now
	return c, true
}

// Reached reports whether a window bearing on family has reached a level
// that holds at now. A window whose reset has passed holds nothing: the
// provider has emptied it, whatever the last reading says.
func (c Ceiling) Reached(windows []Window, family string, now time.Time) bool {
	for _, w := range windows {
		if !w.ResetsAt.IsZero() && !now.Before(w.ResetsAt) {
			continue
		}
		if !w.BearsOn(family) {
			continue
		}
		key := CeilingKey(w)
		if l, ok := c.Levels[key]; ok && key != "" && l.Active(now) && w.Utilization >= l.Level {
			return true
		}
	}
	return false
}

// Boost spans an operator picks from.
const (
	BoostHour      = "1h"
	BoostFourHours = "4h"
	// BoostReset lasts until the next reset of one window: for a boost on
	// one family, that family's weekly window when it names a reset; for
	// every other boost, and for one whose family's window names none, the
	// credential's all-models weekly window, else its soonest-resetting
	// model-family weekly window, else its 5-hour window, of those that name
	// a reset when the boost is set. It ends at the reset that reading names, or earlier
	// when the window resets before it.
	BoostReset = "reset"
	// BoostUntilCleared lasts until the operator clears it.
	BoostUntilCleared = "cleared"
)

// Boost is an operator's instruction to send new conversations to one
// credential ahead of the pace ranking while it lasts. It moves no bound
// conversation.
type Boost struct {
	AuthID string    `json:"auth_id"`
	Span   string    `json:"span"`
	SetAt  time.Time `json:"set_at"`
	// Until is when the boost ends; zero for one that lasts until cleared.
	Until time.Time `json:"until"`
	// ResetWindow is the CeilingKey of the window a BoostReset span follows:
	// the boost also ends when that window resets earlier than Until. Empty
	// for any other span.
	ResetWindow string `json:"reset_window,omitempty"`
	// Family is the model family the boost covers, spelled as Families
	// spells it; empty for one that covers every request.
	Family string `json:"family,omitempty"`
}

// Active reports whether the boost holds at now.
func (b Boost) Active(now time.Time) bool {
	return b.Until.IsZero() || now.Before(b.Until)
}

// Covers reports whether the boost bears on a request whose model FamilyOf
// folds onto family.
func (b Boost) Covers(family string) bool {
	return b.Family == "" || b.Family == family
}

// Pause is an operator's hold on one credential while it lasts: the plugin
// starts no conversation there, moves the conversations bound to it, and
// declines with it excluded when no other seat is left, whatever its windows
// read. It takes the boost spans.
type Pause struct {
	AuthID string    `json:"auth_id"`
	Span   string    `json:"span"`
	SetAt  time.Time `json:"set_at"`
	// Until is when the pause ends; zero for one that lasts until cleared.
	Until time.Time `json:"until"`
	// ResetWindow is the CeilingKey of the window a BoostReset span follows:
	// the pause also ends when that window resets earlier than Until. Empty
	// for any other span.
	ResetWindow string `json:"reset_window,omitempty"`
}

// Active reports whether the pause holds at now.
func (p Pause) Active(now time.Time) bool {
	return p.Until.IsZero() || now.Before(p.Until)
}

// How a boost ended.
const (
	// BoostEndRanOut is a boost that lasted to its Until.
	BoostEndRanOut = "ran-out"
	// BoostEndCleared is a boost the operator cleared.
	BoostEndCleared = "cleared"
	// BoostEndReplaced is a boost the operator replaced with another on the
	// same credential, which starts where it ends.
	BoostEndReplaced = "replaced"
)

// BoostsEndedMax is the most ended boosts kept for one credential; past it
// the oldest go.
const BoostsEndedMax = 64

// BoostSpan is a boost that has ended: its span, when it was set, and when
// and how it ended.
type BoostSpan struct {
	Span  string    `json:"span"`
	SetAt time.Time `json:"set_at"`
	Ended time.Time `json:"ended"`
	// End is one of the BoostEnd values.
	End string `json:"end"`
	// Family is the model family the boost covered; empty for one that
	// covered every request.
	Family string `json:"family,omitempty"`
}

// Ended is b as ended at t for the reason end.
func (b Boost) Ended(t time.Time, end string) BoostSpan {
	return BoostSpan{Span: b.Span, SetAt: b.SetAt, Ended: t, End: end, Family: b.Family}
}

// SpendRates is how much of a seat's 7-day window, and of its 5-hour window,
// one US dollar of list-price spend used on it lately, each a fraction; nil
// until the plugin has seen enough of both.
type SpendRates struct {
	Weekly   *float64
	FiveHour *float64
}

// Login states, from what the host and the usage endpoint show of a seat's
// login. The host renews a Claude access token LoginRefreshLead before it
// runs out and keeps serving on it while a renewal fails, so a token closer
// than that to its end means renewals are failing.
const (
	// LoginOK is a login whose access token the host keeps renewing.
	LoginOK = "ok"
	// LoginAgeing is a login the plugin saw made, old enough that its
	// expected end is near.
	LoginAgeing = "ageing"
	// LoginFailing is a login whose renewals fail while some usage read
	// reaches Anthropic: the seat serves until its access token runs out.
	LoginFailing = "failing"
	// LoginStalled is a seat whose renewal is overdue, or whose token ran out
	// with no refusal from the host, while no usage read reaches Anthropic,
	// as during a network outage.
	LoginStalled = "stalled"
	// LoginExpired is a login the host can no longer renew, or whose tokens
	// Anthropic revoked: the seat serves nothing until someone logs in again.
	LoginExpired = "expired"
)

// LoginRefreshLead is how long before a Claude access token runs out the
// host renews it. Source: CLIProxyAPI sdk/auth/claude.go RefreshLead.
const LoginRefreshLead = 4 * time.Hour

// LoginLifetime is about how long a Claude login lasts from the moment it is
// made. Anthropic publishes no figure; this one is observed.
const LoginLifetime = 30 * 24 * time.Hour

// LoginAgeingLead is how long before a login's expected end the plugin calls
// it ageing.
const LoginAgeingLead = 3 * 24 * time.Hour

// Login is one seat's OAuth login as the plugin sees it.
type Login struct {
	State string `json:"state"`
	// Team is the organization the login belongs to, which a new login has
	// to pick again to replace the same file.
	Team string `json:"team,omitempty"`
	// TeamID is a keyed digest of Team the page's copy carries, so the page
	// can tell teams apart that read the same once masked.
	TeamID string `json:"team_id,omitempty"`
	// AccessExpiresAt is when the seat's current access token runs out: the
	// instant a failing seat stops serving, or the one an expired seat
	// stopped at.
	AccessExpiresAt *time.Time `json:"access_expires_at,omitempty"`
	// LoggedInAt is when the plugin saw the current login made; nil when it
	// was made before the plugin was watching.
	LoggedInAt *time.Time `json:"logged_in_at,omitempty"`
	// EndsAround is when a login made at LoggedInAt is expected to end.
	EndsAround *time.Time `json:"ends_around,omitempty"`
}

// Status is the complete state the status app renders. It carries no
// credential material: labels and ids only.
type Status struct {
	Now    time.Time  `json:"now"`
	Plugin PluginInfo `json:"plugin"`
	Config Config     `json:"config"`
	// Model is the model id every AuthStatus.Score was evaluated for.
	Model string `json:"model"`
	// PolledAt is when the last background poll finished and NextPollAt when
	// the next is due. Both are absent before the first poll returns.
	PolledAt   time.Time    `json:"polled_at,omitempty"`
	NextPollAt time.Time    `json:"next_poll_at,omitempty"`
	Auths      []AuthStatus `json:"auths"`
	Bindings   []Binding    `json:"bindings"`
	// BindingsTotal counts every binding held when Bindings carries only the
	// ones seen last; zero when Bindings is whole.
	BindingsTotal int `json:"bindings_total,omitempty"`
	// SpendFrom is when the spend the Auths carry starts, and SpendRates what
	// a dollar of it uses of each weekly window.
	SpendFrom  *time.Time  `json:"spend_from,omitempty"`
	SpendRates []SpendRate `json:"spend_rates,omitempty"`
	Decisions  []Decision  `json:"decisions"`
	// Warnings are operator-facing conditions that leave the plugin inert or
	// degraded, such as a seat not read yet or a failing usage poll.
	Warnings []string `json:"warnings"`
	// Preview marks a status scored against draft pace settings rather than
	// the running ones: Config.Pace is the draft, and nothing routes by it.
	Preview bool `json:"preview,omitempty"`
}
