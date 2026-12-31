// Package pace scores credentials against the burn-pace curve that
// model.PaceConfig defines and documents.
//
// Every function here is a pure function of its arguments: no clocks, no I/O,
// no package state. Where time matters it arrives as a now argument.
package pace

import (
	"math"
	"sort"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// Target is the utilization the curve expects at elapsed, a fraction of the
// window that is clamped to 0..1 before the curve reads it.
//
// A landing above full keeps the target rising past full to the landing at
// the window's close, so a credential's lead over its plan grows with every
// hour its unused budget has left before it expires. HoldAtFull holds the
// target at full instead: past the point where the shape reaches the
// reciprocal of the landing, a credential's slack is then its remaining
// budget and stops growing toward the reset.
//
// Above full, slack overstates the budget a credential holds by at most the
// landing's excess over full, so a credential with little left near its reset
// can outrank one on its own curve. ScoreAuth gates a full window whatever the
// target, which is what keeps a credential with nothing left out of the pick.
//
// A points curve runs through its points alone: its last point is its
// landing, and HoldAtFull does not apply to it.
func Target(cfg model.PaceConfig, elapsed float64) float64 {
	switch {
	case math.IsNaN(elapsed) || elapsed < 0:
		elapsed = 0
	case elapsed > 1:
		elapsed = 1
	}
	if cfg.Shape == model.ShapePoints && len(cfg.Curve) >= 2 {
		return pointsAt(cfg.Curve, elapsed)
	}
	t := cfg.LandingTarget * shape(cfg, elapsed)
	if cfg.HoldAtFull {
		return math.Min(t, 1)
	}
	return t
}

// shape is the unit curve the target follows, rising from 0 at a window's open
// to 1 at its close.
func shape(cfg model.PaceConfig, elapsed float64) float64 {
	switch cfg.Shape {
	case model.ShapePower:
		return math.Pow(elapsed, cfg.CurveExponent)
	case model.ShapeSigmoid:
		return sigmoid(cfg.Steepness, elapsed)
	default:
		return elapsed
	}
}

// sigmoid is a logistic curve through (0,0) and (1,1), rescaled from the raw
// logistic so both ends are exact. It holds back over the first half, climbs
// through the middle and eases off near the close, which suits a budget whose
// last few points are worth no more urgency than its last few tenths.
func sigmoid(k, elapsed float64) float64 {
	if k <= 0 {
		return elapsed
	}
	logistic := func(x float64) float64 { return 1 / (1 + math.Exp(-k*(x-0.5))) }
	lo, hi := logistic(0), logistic(1)
	if hi == lo {
		return elapsed
	}
	return (logistic(elapsed) - lo) / (hi - lo)
}

// SessionLine is the 5-hour use a credential with a weekly cap may reach at
// elapsed, a fraction of the 5-hour window, before the excess counts against
// it: 10% as the window opens, rising evenly to 90% at its reset.
func SessionLine(elapsed float64) float64 {
	return 0.1 + 0.8*elapsed
}

// ScoreAuth evaluates one credential for one model.
//
// A window bears on the request when it is a session or an all-models weekly
// window, or a scoped weekly window whose Scope names the requested model's
// family; a scoped cap for another family is not a cap this request can reach.
// Every bearing window gates, open or not, on an observation rather than a
// forecast: a provider rejection recorded against it, a utilization the
// provider reports as full, or one that is not a finite number, makes the
// credential ineligible.
//
// Fullness has to gate rather than only cost more. Each window is measured at
// its own elapsed, so cost does not order credentials by the budget they hold:
// a full window late in its period targets full or more, so its slack is zero
// or positive, which beats any credential running over its own curve however
// much it has left. Only a bearing window with an
// open period — non-zero ResetsAt and positive Duration — has a place on the
// curve, so only it carries a weight and a term in Cost; fullness is read
// whether or not the window has one.
//
// The breakdown carries every window in the snapshot, including those that
// contribute nothing, so the status UI renders the whole picture from one
// value; a non-zero Weight marks a window that moved the score.
//
// A credential whose usage-endpoint reading holds a 5-hour window and no
// weekly window bearing on the model is SessionOnly, and its 5-hour window
// weighs 1 whatever SessionWeight is. On any other credential, a SessionWeight
// above zero measures the 5-hour window against SessionLine instead of the
// curve, and the window weighs in only while it is over that line: being under
// it earns nothing. Response headers carry only the windows
// a request touched, so a reading from them alone says nothing about a missing
// weekly window and never makes a credential SessionOnly.
//
// Snapshot age is not gated here; the caller applies QuotaConfig.MaxStaleness
// and model.ReasonStale.
func ScoreAuth(cfg model.PaceConfig, snap model.AuthSnapshot, modelID string, now time.Time) model.Score {
	score := model.Score{AuthID: snap.AuthID, Eligible: true}
	if len(snap.Windows) == 0 {
		score.Eligible = false
		// A snapshot with no window and an error has never been read, which is
		// a different fact from a credential whose caps do not cover the model.
		score.Reason = model.ReasonNoWindow
		if snap.Err != "" {
			score.Reason = model.ReasonFetchFailed
		}
		return score
	}

	family := model.FamilyOf(modelID)
	score.SessionOnly = snap.Source == model.SourceUsageEndpoint && sessionOnly(snap.Windows, family)
	score.Windows = make([]model.WindowScore, 0, len(snap.Windows))

	var (
		bearing    int
		rejected   bool
		spent      bool
		unreadable bool
	)
	for _, w := range snap.Windows {
		elapsed := w.Elapsed(now)
		target := Target(cfg, elapsed)
		lined := w.Kind == model.WindowSession && !score.SessionOnly && cfg.SessionWeight > 0
		if lined {
			target = SessionLine(elapsed)
		}
		ws := model.WindowScore{
			Kind:        w.Kind,
			Scope:       w.Scope,
			Elapsed:     elapsed,
			Target:      target,
			Lined:       lined && open(w),
			Utilization: w.Utilization,
			Slack:       target - w.Utilization,
			ResetsAt:    w.ResetsAt,
		}
		if w.BearsOn(family) {
			bearing++
			rejected = rejected || w.Blocking()
			spent = spent || w.Utilization >= 1
			unreadable = unreadable || math.IsNaN(w.Utilization) || math.IsInf(w.Utilization, 0)
			if open(w) && (!lined || ws.Slack < 0) {
				ws.Weight = weightOf(cfg, w, score.SessionOnly)
				// A window carrying no weight contributes no term. Skipping
				// the product rather than adding a zero keeps an unreadable
				// reading on such a window out of the total, where it would
				// otherwise arrive as a NaN the credential never earned.
				if ws.Weight != 0 {
					score.Cost -= ws.Weight * ws.Slack
				}
			}
		}
		score.Windows = append(score.Windows, ws)
	}

	switch {
	case bearing == 0:
		score.Eligible = false
		score.Reason = model.ReasonNoWindow
	case rejected:
		score.Eligible = false
		score.Reason = model.ReasonRejected
	case unreadable:
		score.Eligible = false
		score.Reason = model.ReasonBadReading
	case spent:
		score.Eligible = false
		score.Reason = model.ReasonSpent
	}
	return score
}

// OverSessionLine is how far a score's 5-hour use runs over SessionLine, as a
// fraction of the window, where the score counts it; zero otherwise.
func OverSessionLine(s model.Score) float64 {
	if s.SessionOnly {
		return 0
	}
	for _, w := range s.Windows {
		if w.Kind == model.WindowSession && w.Weight != 0 {
			return -w.Slack
		}
	}
	return 0
}

// open reports whether a window has a period to place on the curve.
func open(w model.Window) bool {
	return !w.ResetsAt.IsZero() && w.Duration > 0
}

// sessionOnly reports whether a reading holds a 5-hour window and no weekly
// window, all-models or scoped, bearing on family.
func sessionOnly(windows []model.Window, family string) bool {
	session := false
	for _, w := range windows {
		switch {
		case w.Kind == model.WindowSession:
			session = true
		case w.BearsOn(family):
			return false
		}
	}
	return session
}

// weightOf is the coefficient an open, bearing window contributes with.
func weightOf(cfg model.PaceConfig, w model.Window, onlySession bool) float64 {
	switch w.Kind {
	case model.WindowSession:
		if onlySession {
			return 1
		}
		return cfg.SessionWeight
	case model.WindowWeekly:
		return cfg.WeeklyWeight
	case model.WindowWeeklyScoped:
		return cfg.ScopedWeight
	}
	return 0
}

// Rank scores every candidate and orders the results: eligible before
// ineligible, then Boosted, then SessionOnly, then Cost ascending, then AuthID
// ascending so repeated calls on the same inputs agree regardless of the order
// the host offered candidates in. A repeated id is scored and returned once. A
// candidate with no snapshot scores ineligible with model.ReasonNoSnapshot. The
// arguments are not modified.
func Rank(cfg model.PaceConfig, snaps map[string]model.AuthSnapshot, candidateIDs []string, modelID string, now time.Time) []model.Score {
	scores := make([]model.Score, 0, len(candidateIDs))
	seen := make(map[string]struct{}, len(candidateIDs))
	for _, id := range candidateIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		snap, ok := snaps[id]
		if !ok {
			scores = append(scores, model.Score{AuthID: id, Reason: model.ReasonNoSnapshot})
			continue
		}
		s := ScoreAuth(cfg, snap, modelID, now)
		// The candidate id the host offered is authoritative; a snapshot may
		// carry an empty or differently spelled AuthID.
		s.AuthID = id
		scores = append(scores, s)
	}
	sort.Slice(scores, func(i, j int) bool { return better(scores[i], scores[j]) })
	return scores
}

// ScoreWithStaleness is ScoreAuth behind the gates a pick applies first: a
// credential with no reading, or one whose reading is older than
// QuotaConfig.MaxStaleness, is not scored at all and carries the reason in
// place of a window breakdown. The id the caller holds is authoritative, since
// a snapshot may carry an empty or differently spelled AuthID.
func ScoreWithStaleness(cfg model.Config, snap model.AuthSnapshot, hasSnap bool, id, modelID string, now time.Time) model.Score {
	switch {
	case !hasSnap:
		return model.Score{AuthID: id, Reason: model.ReasonNoSnapshot}
	case snap.Stale(now, cfg.Quota.MaxStaleness):
		return model.Score{AuthID: id, Reason: model.ReasonStale}
	}
	score := ScoreAuth(cfg.Pace, snap, modelID, now)
	score.AuthID = id
	return score
}

// RankWithStaleness is Rank with a snapshot older than QuotaConfig.MaxStaleness
// treated as no snapshot, then named as stale so a reader distinguishes "never
// read" from "read too long ago".
func RankWithStaleness(cfg model.Config, snaps map[string]model.AuthSnapshot, candidateIDs []string, modelID string, now time.Time) []model.Score {
	fresh := make(map[string]model.AuthSnapshot, len(snaps))
	stale := make(map[string]bool)
	for id, snap := range snaps {
		if snap.Stale(now, cfg.Quota.MaxStaleness) {
			stale[id] = true
			continue
		}
		fresh[id] = snap
	}
	scores := Rank(cfg.Pace, fresh, candidateIDs, modelID, now)
	for i := range scores {
		if stale[scores[i].AuthID] {
			scores[i].Reason = model.ReasonStale
		}
	}
	return scores
}

// ApplyBoosts marks each score whose credential boosted names and orders the
// scores again, so an eligible boosted credential ranks first. The slice is
// sorted in place.
func ApplyBoosts(scores []model.Score, boosted func(authID string) bool) {
	if boosted == nil {
		return
	}
	for i := range scores {
		scores[i].Boosted = boosted(scores[i].AuthID)
	}
	sort.SliceStable(scores, func(i, j int) bool { return better(scores[i], scores[j]) })
}

// ApplyPauses marks each score whose credential paused names ineligible with
// model.ReasonPaused, whatever its reason was, and orders the scores again.
// The slice is sorted in place.
func ApplyPauses(scores []model.Score, paused func(authID string) bool) {
	if paused == nil {
		return
	}
	changed := false
	for i := range scores {
		if paused(scores[i].AuthID) {
			scores[i].Eligible = false
			scores[i].Reason = model.ReasonPaused
			changed = true
		}
	}
	if changed {
		sort.SliceStable(scores, func(i, j int) bool { return better(scores[i], scores[j]) })
	}
}

// ApplyCeilings marks each eligible score ineligible with
// model.ReasonCeiling when ceilingOf names a ceiling on its credential with a
// level on a window of the credential's snapshot bearing on modelID that the
// window has reached, and orders the scores again. An ineligible score keeps
// its reason. The slice is sorted in place.
func ApplyCeilings(scores []model.Score, snaps map[string]model.AuthSnapshot, modelID string, now time.Time, ceilingOf func(authID string) (model.Ceiling, bool)) {
	if ceilingOf == nil {
		return
	}
	family := model.FamilyOf(modelID)
	changed := false
	for i := range scores {
		if !scores[i].Eligible {
			continue
		}
		c, ok := ceilingOf(scores[i].AuthID)
		if ok && c.Reached(snaps[scores[i].AuthID].Windows, family, now) {
			scores[i].Eligible = false
			scores[i].Reason = model.ReasonCeiling
			changed = true
		}
	}
	if changed {
		sort.SliceStable(scores, func(i, j int) bool { return better(scores[i], scores[j]) })
	}
}

// better is the ranking order: eligible first, then Boosted, then
// SessionOnly, then a comparable Cost ahead of a NaN one, then lower Cost,
// then lower AuthID. NaN compares false against every number, so it needs its
// own branch for the order to stay transitive.
func better(a, b model.Score) bool {
	if a.Eligible != b.Eligible {
		return a.Eligible
	}
	if a.Boosted != b.Boosted {
		return a.Boosted
	}
	if a.SessionOnly != b.SessionOnly {
		return a.SessionOnly
	}
	aNaN, bNaN := math.IsNaN(a.Cost), math.IsNaN(b.Cost)
	if aNaN != bNaN {
		return bNaN
	}
	if !aNaN && a.Cost != b.Cost {
		return a.Cost < b.Cost
	}
	return a.AuthID < b.AuthID
}

// Best is the eligible credential better ranks first, and false when none is
// eligible. The slice need not be sorted.
func Best(scores []model.Score) (model.Score, bool) {
	var best model.Score
	found := false
	for _, s := range scores {
		if !s.Eligible {
			continue
		}
		if !found || better(s, best) {
			best, found = s, true
		}
	}
	return best, found
}
