package model

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"strings"
	"time"
)

// Config is the plugin's block under plugins.configs.<plugin-id> in the
// CLIProxyAPI config file. The host owns Enabled and Priority and injects them
// even when absent; every other key belongs to the plugin.
type Config struct {
	Enabled  bool `yaml:"enabled" json:"enabled"`
	Priority int  `yaml:"priority" json:"priority"`

	// Providers names the upstream providers the plugin governs. Normalize
	// keeps ProviderClaude alone. A request for any other provider is
	// declined, so the host routes it as it would without this plugin.
	Providers []string `yaml:"providers" json:"providers"`
	// Models limits which models the plugin governs. Empty governs all.
	Models []string `yaml:"models" json:"models"`

	Affinity AffinityConfig `yaml:"affinity" json:"affinity"`
	Pace     PaceConfig     `yaml:"pace" json:"pace"`
	Quota    QuotaConfig    `yaml:"quota" json:"quota"`
	Web      WebConfig      `yaml:"web" json:"web"`
}

// AffinityConfig governs conversation stickiness.
type AffinityConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// TTL bounds idle time rather than total session length: reuse refreshes
	// it.
	TTL time.Duration `yaml:"ttl" json:"ttl"`
	// MaxSessions caps the binding table, evicting least-recently-seen.
	MaxSessions int `yaml:"max-sessions" json:"max_sessions"`
	// Subagents places a subagent that holds no live binding of its own on its
	// parent's credential. Subagents replay the parent's prefix, so sharing its
	// credential is a large cache win at the cost of parallel spread. Once
	// bound, a subagent keeps its own credential like any conversation, and its
	// requests keep its parent's binding on the same model alive.
	Subagents bool `yaml:"subagents" json:"subagents"`
	// Persist carries the live bindings across a plugin update and a host
	// restart, in a file beside the history file.
	Persist bool `yaml:"persist" json:"persist"`
}

// PaceConfig governs cold-start credential choice.
//
// The pace model compares each window's observed utilization against the
// utilization a target curve expects at the same point in the window.
// Boosted credentials, then SessionOnly ones (Score.SessionOnly), rank ahead
// of the rest, and within each group the one furthest behind its curve wins,
// which drains a window that is about to reset while holding back one with
// days left.
type PaceConfig struct {
	// Shape names the curve the target follows across a window: "linear"
	// spends evenly, "power" bends it by CurveExponent, "sigmoid" holds back early,
	// climbs through the middle and eases off near the end, and "points" runs
	// through Points. An unknown name reads as linear.
	Shape string `yaml:"shape" json:"shape"`
	// Points is the curve of the points shape, as ParsePoints reads it. The
	// points shape ignores LandingTarget, CurveExponent, Steepness and
	// HoldAtFull: its last point is its landing, and a flat run at 100% holds.
	Points []string `yaml:"points" json:"points,omitempty"`
	// Curve is Points as Normalize parses them, and empty under any other
	// shape.
	Curve []CurvePoint `yaml:"-" json:"curve,omitempty"`
	// CurveExponent is gamma in landing * elapsed^gamma, and applies to the
	// power shape alone. Above 1.0 is conservative early and aggressive late;
	// below 1.0 front-loads spending and risks early exhaustion.
	CurveExponent float64 `yaml:"curve-exponent" json:"curve_exponent"`
	// Steepness is the sigmoid's slope through its midpoint, and applies to
	// that shape alone. Higher is more S-shaped; near zero is almost linear.
	Steepness float64 `yaml:"steepness" json:"steepness"`
	// LandingTarget is the utilization the curve aims for at window end.
	//
	// Above 1.0 tilts the pick toward a credential near its reset: weekly
	// quota is perishable, so budget that expires in hours is worth spending
	// ahead of budget that has days left. The target keeps rising past full
	// to the landing, so the tilt grows until the reset; HoldAtFull stops it at
	// full. Either way a full window is gated in ScoreAuth. Below 1.0 leaves a
	// deliberate safety margin instead.
	LandingTarget float64 `yaml:"landing-target" json:"landing_target"`
	// HoldAtFull holds the target at full once the curve reaches it, where the
	// shape reaches the reciprocal of the landing: that fraction of the way
	// through a linear window, earlier or later under the other shapes. From
	// there a credential's slack is the budget it has left, and the tilt
	// toward its reset stops growing. It has no effect on a landing at or
	// below full.
	HoldAtFull bool `yaml:"hold-at-full" json:"hold_at_full"`

	// WeeklyWeight scales the weekly window's slack. The weekly window is the
	// resource actually lost at reset, so it dominates.
	WeeklyWeight float64 `yaml:"weekly-weight" json:"weekly_weight"`
	// SessionWeight is what each point of 5-hour use over pace.SessionLine
	// costs a credential that is not SessionOnly, in points of its weekly lead;
	// use under the line earns nothing. While it is above zero, a subagent is
	// also ranked rather than following its parent to a credential over the
	// line, as long as some credential is eligible. At zero the
	// 5-hour window never moves the ranking. Whatever it is, a refusal recorded
	// against the window, a reading of it that is not finite, or a reading of it
	// at full gates the credential, and a SessionOnly credential's 5-hour window
	// weighs 1 against the curve.
	SessionWeight float64 `yaml:"session-weight" json:"session_weight"`
	// ScopedWeight scales a model-family weekly window's slack when the
	// requested model falls in that family. Both weekly windows are paced
	// against the same curve and differ only in weight.
	ScopedWeight float64 `yaml:"scoped-weight" json:"scoped_weight"`
}

// Curve shapes for PaceConfig.Shape.
const (
	ShapeLinear  = "linear"
	ShapePower   = "power"
	ShapeSigmoid = "sigmoid"
	ShapePoints  = "points"
)

// QuotaConfig governs quota observation.
type QuotaConfig struct {
	// PollInterval is how often each credential's usage endpoint is read.
	// Claude Code itself caches this for an hour, so minutes are generous.
	PollInterval time.Duration `yaml:"poll-interval" json:"poll_interval"`
	// RequestTimeout bounds one usage fetch, at most a minute.
	RequestTimeout time.Duration `yaml:"request-timeout" json:"request_timeout"`
	// MaxStaleness is the age past which a snapshot stops being trusted and
	// the plugin declines rather than routing on stale data. It is at least
	// twice PollInterval.
	MaxStaleness time.Duration `yaml:"max-staleness" json:"max_staleness"`
	// UsageURL is the endpoint read for per-window utilization. Every seat's
	// OAuth bearer token goes to it, so it is https to Anthropic's API host,
	// or http to a loopback host.
	UsageURL string `yaml:"usage-url" json:"usage_url"`
	// PersistHistory writes the utilization history to disk between polls,
	// so a chart and each seat's last reading survive a host restart. The
	// file holds the utilization history, the refusal spans and each seat's
	// last reading by credential id and nothing else.
	PersistHistory bool `yaml:"persist-history" json:"persist_history"`
}

// WebConfig governs the built-in status app.
type WebConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// HistoryLimit caps retained routing decisions, at most 10000.
	HistoryLimit int `yaml:"history-limit" json:"history_limit"`
	// Socket serves the local API, a read-only Unix socket beside the
	// history file that only the host's own user can open, while Enabled
	// is on too.
	Socket bool `yaml:"socket" json:"socket"`
}

// ProviderClaude is the host's key for a Claude credential, the one kind whose
// token the usage endpoint may receive.
const ProviderClaude = "claude"

// DefaultUsageURL reports per-window utilization for a subscription credential
// without consuming message quota.
const DefaultUsageURL = "https://api.anthropic.com/api/oauth/usage"

// Defaults returns a config that is safe to run unattended: stickiness on, and
// a linear pace curve landing past full so a credential near its reset spends
// the budget that is about to expire.
func Defaults() Config {
	return Config{
		Providers: []string{ProviderClaude},
		Affinity: AffinityConfig{
			Enabled:     true,
			TTL:         time.Hour,
			MaxSessions: 65536,
			Subagents:   true,
			Persist:     true,
		},
		Pace: PaceConfig{
			Shape:         ShapeLinear,
			CurveExponent: 1.0,
			Steepness:     8.0,
			LandingTarget: 1.10,
			WeeklyWeight:  1.0,
			SessionWeight: 1.0,
			ScopedWeight:  0.5,
		},
		Quota: QuotaConfig{
			PollInterval:   2 * time.Minute,
			RequestTimeout: 10 * time.Second,
			MaxStaleness:   15 * time.Minute,
			UsageURL:       DefaultUsageURL,
			PersistHistory: true,
		},
		Web: WebConfig{
			Enabled:      true,
			HistoryLimit: 500,
			Socket:       false,
		},
	}
}

// Normalize fills zero values with defaults and clamps out-of-range settings
// so a partial or hostile config block cannot produce a scorer that divides by
// zero, compares against NaN, or a poller that spins. It returns a warning for
// each setting it clamps to an upper bound, a provider it drops, a usage URL it
// refuses, a points curve it cannot read, and a setting the operator chose that
// it raises to fit another; every other correction is a silent fallback.
func (c *Config) Normalize() (warnings []string) {
	d := Defaults()
	for _, f := range []struct {
		v   *float64
		def float64
	}{
		{&c.Pace.CurveExponent, d.Pace.CurveExponent},
		{&c.Pace.Steepness, d.Pace.Steepness},
		{&c.Pace.LandingTarget, d.Pace.LandingTarget},
		{&c.Pace.WeeklyWeight, d.Pace.WeeklyWeight},
		{&c.Pace.SessionWeight, d.Pace.SessionWeight},
		{&c.Pace.ScopedWeight, d.Pace.ScopedWeight},
	} {
		if math.IsNaN(*f.v) || math.IsInf(*f.v, 0) {
			*f.v = f.def
		}
	}
	var ignored []string
	for _, provider := range foldKeys(c.Providers) {
		if provider != ProviderClaude {
			ignored = append(ignored, provider)
		}
	}
	if len(ignored) > 0 {
		warnings = append(warnings,
			"providers lists "+strings.Join(ignored, ", ")+", which the plugin ignores: it paces Claude seats only")
	}
	c.Providers = d.Providers
	c.Models = foldKeys(c.Models)
	if c.Affinity.TTL <= 0 {
		c.Affinity.TTL = d.Affinity.TTL
	}
	if c.Affinity.MaxSessions <= 0 {
		c.Affinity.MaxSessions = d.Affinity.MaxSessions
	}
	if c.Pace.CurveExponent <= 0 {
		c.Pace.CurveExponent = d.Pace.CurveExponent
	}
	// A landing above full is the use-it-or-lose-it tilt and is admissible.
	// Past 4 the curve aims at four times a budget no window can hold, which
	// reads as a misconfiguration rather than a policy whatever the shape.
	if c.Pace.LandingTarget <= 0 || c.Pace.LandingTarget > 4 {
		c.Pace.LandingTarget = d.Pace.LandingTarget
	}
	if c.Pace.Steepness <= 0 {
		c.Pace.Steepness = d.Pace.Steepness
	}
	// A negative weight would invert the pace preference, sending work to the
	// credential furthest over its target. Zero is meaningful — it retires a
	// window from the score without retiring its gates — so only the sign is
	// corrected. Weights are relative, so 100 leaves ample range; far past it a
	// weighted slack overflows to an infinite cost, which JSON cannot encode.
	for _, w := range []struct {
		v    *float64
		name string
	}{
		{&c.Pace.WeeklyWeight, "pace.weekly-weight"},
		{&c.Pace.SessionWeight, "pace.session-weight"},
		{&c.Pace.ScopedWeight, "pace.scoped-weight"},
	} {
		switch {
		case *w.v < 0:
			*w.v = 0
		case *w.v > maxWeight:
			warnings = append(warnings, aboveBound(w.name, *w.v, maxWeight))
			*w.v = maxWeight
		}
	}
	c.Pace.Curve = nil
	switch shape := strings.ToLower(strings.TrimSpace(c.Pace.Shape)); {
	case shape == ShapePoints:
		curve, err := ParsePoints(c.Pace.Points)
		if err != nil {
			warnings = append(warnings, "pace.points "+err.Error()+", so the plan runs on the "+d.Pace.Shape+" curve")
			c.Pace.Shape = d.Pace.Shape
			break
		}
		c.Pace.Shape = ShapePoints
		c.Pace.Curve = curve
	case shape == ShapeLinear || shape == ShapePower || shape == ShapeSigmoid:
		c.Pace.Shape = shape
	case shape == "" && c.Pace.CurveExponent != d.Pace.CurveExponent:
		// Only the power shape reads an exponent, so an exponent set with no
		// shape named names the power shape.
		c.Pace.Shape = ShapePower
	default:
		c.Pace.Shape = d.Pace.Shape
	}
	if c.Quota.PollInterval < 30*time.Second {
		c.Quota.PollInterval = d.Quota.PollInterval
	}
	// One poll shares a fixed budget across every credential, so a fetch
	// allowed to hang past a minute can spend it alone.
	switch {
	case c.Quota.RequestTimeout <= 0:
		c.Quota.RequestTimeout = d.Quota.RequestTimeout
	case c.Quota.RequestTimeout > maxRequestTimeout:
		warnings = append(warnings, aboveBound("quota.request-timeout", c.Quota.RequestTimeout, maxRequestTimeout))
		c.Quota.RequestTimeout = maxRequestTimeout
	}
	if c.Quota.MaxStaleness <= 0 {
		c.Quota.MaxStaleness = d.Quota.MaxStaleness
	}
	// A reading has to outlive the wait for the next one, with an interval to
	// spare for a slow or failed read, or a seat idle between polls goes stale
	// and cannot take a new conversation. A doubling that overflows leaves
	// MaxStaleness as set. Raising the default is silent: the operator did not
	// choose it.
	if floor := 2 * c.Quota.PollInterval; floor > c.Quota.MaxStaleness {
		if c.Quota.MaxStaleness != d.Quota.MaxStaleness {
			warnings = append(warnings, fmt.Sprintf(
				"quota.max-staleness %v is under twice quota.poll-interval %v, so it runs at %v to keep a seat idle between polls from going stale",
				c.Quota.MaxStaleness, c.Quota.PollInterval, floor))
		}
		c.Quota.MaxStaleness = floor
	}
	if !trustedUsageURL(c.Quota.UsageURL) {
		if c.Quota.UsageURL != "" {
			warnings = append(warnings,
				"quota.usage-url is not https to "+usageHost+" or loopback http, so it runs at the default Anthropic endpoint")
		}
		c.Quota.UsageURL = d.Quota.UsageURL
	}
	// The decision log allocates every slot up front, so a cap in the
	// billions is an allocation no recover survives.
	switch {
	case c.Web.HistoryLimit <= 0:
		c.Web.HistoryLimit = d.Web.HistoryLimit
	case c.Web.HistoryLimit > maxHistoryLimit:
		warnings = append(warnings, aboveBound("web.history-limit", c.Web.HistoryLimit, maxHistoryLimit))
		c.Web.HistoryLimit = maxHistoryLimit
	}
	return warnings
}

// Upper bounds Normalize clamps to.
const (
	maxWeight         = 100.0
	maxRequestTimeout = time.Minute
	maxHistoryLimit   = 10000
)

// aboveBound is the warning for a setting clamped to its upper bound.
func aboveBound[T int | float64 | time.Duration](key string, given, bound T) string {
	return fmt.Sprintf("%s %v is above its bound, so it runs at %v", key, given, bound)
}

// usageHost is the one remote host a usage URL may name: the host that issued
// the tokens it carries.
const usageHost = "api.anthropic.com"

// trustedUsageURL reports whether a usage URL may receive every seat's OAuth
// bearer token: https to usageHost on its default port, or plain http to a
// loopback host, which is how a test stands in for the endpoint.
func trustedUsageURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return strings.EqualFold(u.Hostname(), usageHost) && (u.Port() == "" || u.Port() == "443")
	case "http":
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	default:
		return false
	}
}

// foldKeys lowercases and trims every entry and drops the blanks. Provider and
// model keys are case-insensitive identifiers, and the callers that match
// against them compare lowercase, so a config written "Claude" has to fold to
// the key the host uses or it matches nothing.
func foldKeys(in []string) []string {
	if len(in) == 0 {
		return in
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// GovernsProvider reports whether the plugin should decide for a provider.
// The argument is a lowercase provider key, as Normalize leaves
// Providers.
func (c Config) GovernsProvider(provider string) bool {
	for _, p := range c.Providers {
		if p == provider {
			return true
		}
	}
	return false
}

// GovernsModel reports whether the plugin should decide for a model. An empty
// Models list governs every model.
func (c Config) GovernsModel(modelID string) bool {
	if len(c.Models) == 0 {
		return true
	}
	modelID = strings.ToLower(strings.TrimSpace(modelID))
	for _, m := range c.Models {
		if m == modelID {
			return true
		}
	}
	return false
}
