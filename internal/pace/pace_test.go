package pace

import (
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

func TestTarget(t *testing.T) {
	// A curve landing exactly at full is the reference the others bend away
	// from, and the one the tilt is measured against.
	flat := model.Defaults().Pace
	flat.LandingTarget = 1

	tilted := model.Defaults().Pace

	steep := flat
	steep.Shape = model.ShapePower
	steep.CurveExponent = 2

	shallow := flat
	shallow.Shape = model.ShapePower
	shallow.CurveExponent = 0.5

	cautious := flat
	cautious.LandingTarget = 0.9

	sigmoid := flat
	sigmoid.Shape = model.ShapeSigmoid

	held := tilted
	held.HoldAtFull = true

	cases := []struct {
		name    string
		cfg     model.PaceConfig
		elapsed float64
		want    float64
	}{
		// A linear curve landing at 1.0 makes target and elapsed the same
		// number, and elapsed is clamped to the window before the curve reads
		// it.
		{"linear half", flat, 0.5, 0.5},
		{"clamps below zero", flat, -0.5, 0},
		{"clamps above one", flat, 1.5, 1},
		{"exponent above one lands late", steep, 0.5, 0.25},
		{"exponent below one lands early", shallow, 0.25, 0.5},
		{"landing target scales the curve", cautious, 0.5, 0.45},
		// The default landing runs the curve a tenth ahead of elapsed all the
		// way to the close, past full; holding at full stops it there, which it
		// reaches a landing-reciprocal of the way through.
		{"the tilt runs ahead of elapsed", tilted, 0.5, 0.55},
		{"the tilt reaches full at 1/landing", tilted, 1 / 1.10, 1},
		{"the tilt lands past full", tilted, 1, 1.10},
		{"holding stays at full past 1/landing", held, 0.95, 1},
		{"holding leaves the climb below 1/landing", held, 0.5, 0.55},
		{"holding leaves a landing below full", func() model.PaceConfig { c := cautious; c.HoldAtFull = true; return c }(), 1, 0.9},
		{"sigmoid crosses linear at the middle", sigmoid, 0.5, 0.5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Target(tc.cfg, tc.elapsed)
			if math.Abs(got-tc.want) > tolerance {
				t.Fatalf("Target(elapsed=%v) = %v, want %v", tc.elapsed, got, tc.want)
			}
		})
	}
}

// The target rises from nothing to the landing and never past it, and HoldAtFull
// holds it at full, for every curve, every landing Normalize admits, and every
// elapsed a caller can reach it with.
func TestTargetStaysWithinTheLanding(t *testing.T) {
	for _, holdAtFull := range []bool{false, true} {
		for _, shape := range []string{model.ShapeLinear, model.ShapePower, model.ShapeSigmoid, "unrecognised"} {
			for _, landing := range []float64{0.5, 1, 1.10, 2, 4} {
				for _, exponent := range []float64{0.25, 1, 3} {
					cfg := model.Defaults().Pace
					cfg.Shape = shape
					cfg.LandingTarget = landing
					cfg.CurveExponent = exponent
					cfg.HoldAtFull = holdAtFull
					ceiling := landing
					if holdAtFull {
						ceiling = math.Min(landing, 1)
					}
					for step := -2; step <= 12; step++ {
						elapsed := float64(step) / 10
						got := Target(cfg, elapsed)
						if math.IsNaN(got) || got < 0 || got > ceiling+tolerance {
							t.Fatalf("Target(shape=%s landing=%v exponent=%v hold=%v, elapsed=%v) = %v, want 0..%v",
								shape, landing, exponent, holdAtFull, elapsed, got, ceiling)
						}
					}
				}
			}
		}
	}
}

// Each shape is the unit curve a target rides, so they are pinned against each
// other rather than against absolute numbers.
func TestShapes(t *testing.T) {
	linear := model.Defaults().Pace

	sigmoid := linear
	sigmoid.Shape = model.ShapeSigmoid

	steps := []float64{0, 0.1, 0.25, 0.4, 0.5, 0.6, 0.75, 0.9, 1}

	t.Run("linear is the identity", func(t *testing.T) {
		for _, e := range steps {
			if got := shape(linear, e); math.Abs(got-e) > tolerance {
				t.Errorf("shape(linear, %v) = %v, want %v", e, got, e)
			}
		}
	})

	// Both ends are exact rather than near, so a window at its open has no
	// target to be behind and one at its close targets the whole landing.
	t.Run("sigmoid is exact at both ends", func(t *testing.T) {
		if got := shape(sigmoid, 0); got != 0 {
			t.Errorf("shape(sigmoid, 0) = %v, want exactly 0", got)
		}
		if got := shape(sigmoid, 1); got != 1 {
			t.Errorf("shape(sigmoid, 1) = %v, want exactly 1", got)
		}
	})

	t.Run("sigmoid holds back early and makes it up late", func(t *testing.T) {
		for _, e := range []float64{0.1, 0.25, 0.4} {
			if got := shape(sigmoid, e); got >= e {
				t.Errorf("shape(sigmoid, %v) = %v, want below the linear %v", e, got, e)
			}
		}
		if got := shape(sigmoid, 0.5); math.Abs(got-0.5) > tolerance {
			t.Errorf("shape(sigmoid, 0.5) = %v, want it to cross linear at the midpoint", got)
		}
		for _, e := range []float64{0.6, 0.75, 0.9} {
			if got := shape(sigmoid, e); got <= e {
				t.Errorf("shape(sigmoid, %v) = %v, want above the linear %v", e, got, e)
			}
		}
	})

	t.Run("steepness deepens the S", func(t *testing.T) {
		shallow, steep := sigmoid, sigmoid
		shallow.Steepness = 2
		steep.Steepness = 16
		if got, want := shape(steep, 0.25), shape(shallow, 0.25); got >= want {
			t.Errorf("shape(k=16, 0.25) = %v, want further below the shallower %v", got, want)
		}
	})
}

// Weekly quota is perishable: it expires at reset rather than carrying over.
// Two credentials exactly on a flat curve — nine tenths through a week with
// nine tenths spent, and a tenth through with a tenth spent — are not equally
// good picks, because only one of them holds budget that survives the night.
// The landing above full is what breaks that tie toward the closing window.
func TestPerishableBudgetTiltsThePickTowardTheClosingWindow(t *testing.T) {
	now := testNow

	// Named so that an alphabetical tie-break would pick the fresh seat.
	closing := seat("b-closing", now, weekly(now, 0.9, 0.9))
	fresh := seat("a-fresh", now, weekly(now, 0.1, 0.1))
	snaps := snapshots(closing, fresh)
	ids := []string{"a-fresh", "b-closing"}

	// A curve landing exactly at full calls it a tie: both seats sit on the
	// line, so both cost nothing and the id decides.
	flat := model.Defaults().Pace
	flat.LandingTarget = 1
	flatRanked := Rank(flat, snaps, ids, opus, now)
	for _, id := range ids {
		if cost := scoreOf(t, flatRanked, id).Cost; math.Abs(cost) > tolerance {
			t.Fatalf("%s cost on a flat curve = %v, want a seat exactly on pace", id, cost)
		}
	}

	cfg := model.Defaults().Pace
	ranked := Rank(cfg, snaps, ids, opus, now)
	closingCost := scoreOf(t, ranked, "b-closing").Cost
	freshCost := scoreOf(t, ranked, "a-fresh").Cost
	if closingCost >= freshCost {
		t.Fatalf("closing cost %v, fresh cost %v, want the closing window to cost less",
			closingCost, freshCost)
	}
	best, ok := Best(ranked)
	if !ok || best.AuthID != "b-closing" {
		t.Fatalf("winner = (%q, %v), want b-closing: its budget expires first", best.AuthID, ok)
	}
}

// Past the point where the curve reaches full, the target keeps climbing, so a
// seat's lead over its plan keeps growing toward its reset: a seat with a
// little left that expires in hours goes ahead of one mid-week that is further
// behind but has days to catch up. HoldAtFull stops that growth, and the mid-week
// seat wins again.
func TestTiltKeepsGrowingPastFullUnlessHeld(t *testing.T) {
	now := testNow

	// Named so that an alphabetical tie-break would pick the mid-week seat.
	closing := seat("b-closing", now, weekly(now, 6.85/7, 0.91))
	midweek := seat("a-midweek", now, weekly(now, 5.35/7, 0.71))
	snaps := snapshots(closing, midweek)
	ids := []string{"a-midweek", "b-closing"}

	cfg := model.Defaults().Pace
	if best, ok := Best(Rank(cfg, snaps, ids, opus, now)); !ok || best.AuthID != "b-closing" {
		t.Fatalf("unheld winner = (%q, %v), want b-closing: its budget expires in hours", best.AuthID, ok)
	}
	late := windowScoreOf(t, ScoreAuth(cfg, closing, opus, now), model.WindowWeekly, "")
	if late.Target <= 1 {
		t.Fatalf("unheld target at day 6.85 = %v, want past full", late.Target)
	}

	cfg.HoldAtFull = true
	if best, ok := Best(Rank(cfg, snaps, ids, opus, now)); !ok || best.AuthID != "a-midweek" {
		t.Fatalf("held winner = (%q, %v), want a-midweek: holding scores b-closing by its budget alone", best.AuthID, ok)
	}
}

// A seat with no weekly cap is paced on its 5-hour window, which is as
// perishable at its reset as a weekly window is at its own, so the same tilt
// runs past full there.
func TestSessionOnlyTiltKeepsGrowingPastFullUnlessHeld(t *testing.T) {
	now := testNow
	closing := seat("b-closing", now, paced(model.WindowSession, "", now, 0.97, 0.9))
	midway := seat("a-midway", now, paced(model.WindowSession, "", now, 0.6, 0.55))
	snaps := snapshots(closing, midway)
	ids := []string{"a-midway", "b-closing"}

	cfg := model.Defaults().Pace
	if best, ok := Best(Rank(cfg, snaps, ids, opus, now)); !ok || best.AuthID != "b-closing" {
		t.Fatalf("unheld winner = (%q, %v), want b-closing: its 5-hour budget expires first", best.AuthID, ok)
	}
	cfg.HoldAtFull = true
	if best, ok := Best(Rank(cfg, snaps, ids, opus, now)); !ok || best.AuthID != "a-midway" {
		t.Fatalf("held winner = (%q, %v), want a-midway", best.AuthID, ok)
	}
}

// Past full, slack overstates a seat's budget by up to the landing's excess
// over full, so a seat with almost nothing left near its reset outranks a
// mid-week seat on its plan with half its budget left. The fullness gate is
// the bound: the moment the seat reads full it leaves the pool.
func TestNearlySpentSeatNearItsResetOutranksAnOnPlanSeat(t *testing.T) {
	now := testNow
	cfg := model.Defaults().Pace
	nearlySpent := seat("b-nearly-spent", now, weekly(now, 0.98, 0.995))
	onPlan := seat("a-on-plan", now, weekly(now, 0.5, 0.55))
	ids := []string{"a-on-plan", "b-nearly-spent"}

	if best, ok := Best(Rank(cfg, snapshots(nearlySpent, onPlan), ids, opus, now)); !ok || best.AuthID != "b-nearly-spent" {
		t.Fatalf("winner = (%q, %v), want b-nearly-spent", best.AuthID, ok)
	}
	spent := seat("b-nearly-spent", now, weekly(now, 0.98, 1.0))
	if best, ok := Best(Rank(cfg, snapshots(spent, onPlan), ids, opus, now)); !ok || best.AuthID != "a-on-plan" {
		t.Fatalf("winner once full = (%q, %v), want a-on-plan", best.AuthID, ok)
	}
}

// A target past full scores a full seat as ahead of its plan, so the fullness
// gate is all that keeps it out of the pick.
func TestFullSeatIsGatedPastFull(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	// Named so that an alphabetical tie-break would pick the spent seat.
	spent := seat("a-spent", now, weekly(now, 0.99, 1.0))
	onPlan := seat("b-on-plan", now, weekly(now, 0.5, 0.6))
	ranked := Rank(cfg, snapshots(spent, onPlan), []string{"a-spent", "b-on-plan"}, opus, now)

	spentScore := scoreOf(t, ranked, "a-spent")
	if slack := windowScoreOf(t, spentScore, model.WindowWeekly, "").Slack; slack <= 0 {
		t.Fatalf("spent slack = %v, want positive: the target is past full", slack)
	}
	if spentScore.Eligible || spentScore.Reason != model.ReasonSpent {
		t.Fatalf("a-spent: eligible=%v reason=%q, want eligible=false reason=%q",
			spentScore.Eligible, spentScore.Reason, model.ReasonSpent)
	}
	if best, ok := Best(ranked); !ok || best.AuthID != "b-on-plan" {
		t.Fatalf("winner = (%q, %v), want b-on-plan: the only seat with anything left", best.AuthID, ok)
	}
}

// HoldAtFull fixes where the tilt stops climbing: the target reaches full at the
// landing's reciprocal and holds there, so a window at its cap has a slack of
// exactly zero rather than a negative one. A cost of zero is cheaper than any
// credential running over its own curve, so holding does not order a
// credential with nothing left behind one with budget; the fullness gate is
// what takes the two full seats below out of the pool. Running over your own
// curve is the ordinary state just after serving a burst.
func TestHoldAtFullFixesWhereTheTiltSaturates(t *testing.T) {
	cfg := model.Defaults().Pace
	cfg.HoldAtFull = true
	now := testNow

	saturates := 1 / cfg.LandingTarget
	if target := Target(cfg, saturates); target != 1 {
		t.Fatalf("Target(%v) = %v, want exactly full at the landing's reciprocal", saturates, target)
	}
	if target := Target(cfg, saturates*0.99); target >= 1 {
		t.Fatalf("Target(%v) = %v, want the curve still climbing below the reciprocal",
			saturates*0.99, target)
	}

	// Past the saturation point, where a credential with nothing left would
	// win on cost alone.
	const late = 0.95
	if target := Target(cfg, late); target != 1 {
		t.Fatalf("Target(%v) = %v, want the tilt saturated at full", late, target)
	}

	// Named so that an alphabetical tie-break would pick the spent seat.
	spent := seat("a-spent", now, weekly(now, late, 1.0))
	over := seat("b-over", now, weekly(now, late, 1.2))
	headroom := seat("c-headroom", now, weekly(now, late, 0.999))

	ids := []string{"a-spent", "b-over", "c-headroom"}
	ranked := Rank(cfg, snapshots(spent, over, headroom), ids, opus, now)

	spentScore := scoreOf(t, ranked, "a-spent")
	if slack := windowScoreOf(t, spentScore, model.WindowWeekly, "").Slack; slack != 0 {
		t.Fatalf("spent slack = %v, want exactly 0: holding keeps its target at full", slack)
	}
	if spentScore.Cost != 0 {
		t.Fatalf("spent cost = %v, want exactly 0", spentScore.Cost)
	}
	if got := scoreOf(t, ranked, "b-over").Cost; got <= spentScore.Cost {
		t.Fatalf("over-cap cost = %v, want above the spent seat's %v", got, spentScore.Cost)
	}

	// Neither seat has anything left to spend, so neither is in the pool, and
	// the reason names the reading rather than a forecast.
	for _, id := range []string{"a-spent", "b-over"} {
		s := scoreOf(t, ranked, id)
		if s.Eligible || s.Reason != model.ReasonSpent {
			t.Fatalf("%s: eligible=%v reason=%q, want eligible=false reason=%q",
				id, s.Eligible, s.Reason, model.ReasonSpent)
		}
	}
	headroomScore := scoreOf(t, ranked, "c-headroom")
	if !headroomScore.Eligible {
		t.Fatalf("c-headroom: eligible=false reason=%q, want a thousandth of headroom to be budget",
			headroomScore.Reason)
	}

	best, ok := Best(ranked)
	if !ok || best.AuthID != "c-headroom" {
		t.Fatalf("winner = (%q, %v), want c-headroom: the only seat with anything left",
			best.AuthID, ok)
	}
	if got, want := rankedIDs(ranked), []string{"c-headroom", "a-spent", "b-over"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Rank = %v, want %v", got, want)
	}
}

func TestScoreAuthBreakdownCoversEveryWindow(t *testing.T) {
	cfg := model.Defaults().Pace
	cfg.SessionWeight = 0.35
	now := testNow

	snap := seat("seat", now,
		paced(model.WindowSession, "", now, 0.5, 0.7),
		weekly(now, 0.25, 0.1),
		paced(model.WindowWeeklyScoped, model.FamilyOpus, now, 0.25, 0.6),
		paced(model.WindowWeeklyScoped, model.FamilyFable, now, 0.25, 0.1),
		unopened(model.WindowWeekly, "", 0.5),
	)
	score := ScoreAuth(cfg, snap, fable, now)

	// The default curve is linear landing at 1.10, so target is elapsed and a
	// tenth again, and every number below is arithmetic a reader can redo by
	// hand. The Weight column is the whole of it: every window is rendered, in
	// the order the reading lists them, and only the ones that bear on the
	// request carry a weight.
	want := []model.WindowScore{
		// Halfway through the 5-hour window the line stands at 50%.
		{Kind: model.WindowSession, Elapsed: 0.5, Target: 0.5, Utilization: 0.7, Slack: -0.2, Weight: cfg.SessionWeight},
		{Kind: model.WindowWeekly, Elapsed: 0.25, Target: 0.275, Utilization: 0.1, Slack: 0.175, Weight: cfg.WeeklyWeight},
		// An Opus cap is invisible to a Fable request, so it is rendered but
		// carries no weight.
		{Kind: model.WindowWeeklyScoped, Scope: model.FamilyOpus, Elapsed: 0.25, Target: 0.275, Utilization: 0.6, Slack: -0.325},
		{Kind: model.WindowWeeklyScoped, Scope: model.FamilyFable, Elapsed: 0.25, Target: 0.275, Utilization: 0.1, Slack: 0.175, Weight: cfg.ScopedWeight},
		// A bearing window with no period on the clock sits at the curve's
		// origin, so it too is rendered weightless.
		{Kind: model.WindowWeekly, Elapsed: 0, Target: 0, Utilization: 0.5, Slack: -0.5},
	}
	if len(score.Windows) != len(want) {
		t.Fatalf("breakdown has %d windows, want %d", len(score.Windows), len(want))
	}
	for i, got := range score.Windows {
		w := want[i]
		if got.Kind != w.Kind || got.Scope != w.Scope {
			t.Fatalf("window %d = %s/%q, want %s/%q", i, got.Kind, got.Scope, w.Kind, w.Scope)
		}
		if !got.ResetsAt.Equal(snap.Windows[i].ResetsAt) {
			t.Fatalf("window %d ResetsAt = %v, want %v", i, got.ResetsAt, snap.Windows[i].ResetsAt)
		}
		for _, f := range []struct {
			name      string
			got, want float64
		}{
			{"Elapsed", got.Elapsed, w.Elapsed},
			{"Target", got.Target, w.Target},
			{"Utilization", got.Utilization, w.Utilization},
			{"Slack", got.Slack, w.Slack},
			{"Weight", got.Weight, w.Weight},
		} {
			if math.Abs(f.got-f.want) > tolerance {
				t.Fatalf("window %d %s = %v, want %v", i, f.name, f.got, f.want)
			}
		}
	}

	// 0.35*0.2 - 1.0*0.175 - 0.5*0.175: the 5-hour window sits over its line and
	// takes back part of the lead the weekly windows give, and the two
	// weightless windows add nothing however they read.
	if wantCost := -0.1925; math.Abs(score.Cost-wantCost) > tolerance {
		t.Fatalf("Cost = %v, want %v", score.Cost, wantCost)
	}
}

func TestScoreAuthEligibility(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	rejected := weekly(now, 0.5, 0.5)
	rejected.Status = model.StatusRejected

	critical := weekly(now, 0.5, 0.5)
	critical.Severity = model.SeverityCritical

	rejectedAndFull := weekly(now, 0.5, 1.0)
	rejectedAndFull.Status = model.StatusRejected

	criticalAndFull := weekly(now, 0.5, 1.0)
	criticalAndFull.Severity = model.SeverityCritical

	warned := weekly(now, 0.5, 0.5)
	warned.Status = model.StatusAllowedWarning
	warned.Severity = model.SeverityWarning

	cases := []struct {
		name     string
		windows  []model.Window
		eligible bool
		reason   string
		// dear marks a credential whose windows run over their target, so its
		// cost is positive: any credential under its own curve outranks it.
		dear bool
	}{
		{"healthy", []model.Window{weekly(now, 0.5, 0.2)}, true, model.ReasonEligible, false},
		{"warning is not blocking", []model.Window{warned}, true, model.ReasonEligible, false},
		{"provider rejected", []model.Window{rejected}, false, model.ReasonRejected, false},
		{"severity critical is not a gate", []model.Window{critical}, true, model.ReasonEligible, false},
		// A full window is the provider's own report that this cap has nothing
		// left, so it gates. Being over target is not that report: a window a
		// thousandth short of full is dear to route to and still routable.
		{"a hair under full is dear but eligible", []model.Window{weekly(now, 0.5, 0.999)}, true, model.ReasonEligible, true},
		{"full gates", []model.Window{weekly(now, 0.5, 1.0)}, false, model.ReasonSpent, true},
		{"past full gates too", []model.Window{weekly(now, 0.5, 1.5)}, false, model.ReasonSpent, true},
		// Reason order: a recorded refusal is the more specific fact about a
		// window that is both full and refused.
		{"a rejection outranks fullness", []model.Window{rejectedAndFull}, false, model.ReasonRejected, true},
		{"fullness gates whatever the severity says", []model.Window{criticalAndFull}, false, model.ReasonSpent, true},
		{"no windows", nil, false, model.ReasonNoWindow, false},
		{
			"only another family's cap",
			[]model.Window{paced(model.WindowWeeklyScoped, model.FamilyOpus, now, 0.5, 0.2)},
			false,
			model.ReasonNoWindow,
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			score := ScoreAuth(cfg, seat("seat", now, tc.windows...), fable, now)
			if score.Eligible != tc.eligible || score.Reason != tc.reason {
				t.Fatalf("eligible=%v reason=%q, want eligible=%v reason=%q",
					score.Eligible, score.Reason, tc.eligible, tc.reason)
			}
			if math.IsNaN(score.Cost) || math.IsInf(score.Cost, 0) {
				t.Fatalf("cost = %v, want a finite score", score.Cost)
			}
			if got := score.Cost > 0; got != tc.dear {
				t.Fatalf("cost = %v, want a positive cost = %v", score.Cost, tc.dear)
			}
		})
	}

	// Age is the caller's policy: scoring itself ignores ObservedAt.
	t.Run("snapshot age does not gate", func(t *testing.T) {
		stale := seat("seat", now.Add(-24*time.Hour), weekly(now, 0.5, 0.2))
		if score := ScoreAuth(cfg, stale, fable, now); !score.Eligible {
			t.Fatalf("eligible=false reason=%q, want scoring to ignore snapshot age", score.Reason)
		}
	})
}

// The gate is the provider's own report that a window is full, so its threshold
// is exactly full and nothing configures it. A window a thousandth short of
// full is a window with something left in it.
func TestFullnessGatesAtExactlyFullAndNoSooner(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	cases := []struct {
		name     string
		util     float64
		eligible bool
	}{
		{"the last step below full", math.Nextafter(1, 0), true},
		{"exactly full", 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantReason := model.ReasonEligible
			if !tc.eligible {
				wantReason = model.ReasonSpent
			}
			score := ScoreAuth(cfg, seat("seat", now, weekly(now, 0.5, tc.util)), opus, now)
			if score.Eligible != tc.eligible || score.Reason != wantReason {
				t.Fatalf("at %v: eligible=%v reason=%q, want eligible=%v reason=%q",
					tc.util, score.Eligible, score.Reason, tc.eligible, wantReason)
			}
		})
	}
}

// The gate reads Utilization and nothing else. The usage endpoint never writes
// Status, and quota.Store.Put replaces a credential's windows wholesale, so the
// poll that follows a refusal drops the rejected status along with the window
// that carried it. A gate keyed on Status would hand a credential with nothing
// left back to the pool on that poll.
func TestFullnessGatesWithNoStatusSoAUsagePollCannotClearIt(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	refused := weekly(now, 0.5, 1.0)
	refused.Status = model.StatusRejected
	if score := ScoreAuth(cfg, seat("seat", now, refused), opus, now); score.Eligible {
		t.Fatal("eligible=true on a refused window, want it gated before the poll lands")
	}

	// What the usage endpoint writes in its place: the same window, full, with
	// neither a status nor a severity to condemn it.
	polled := weekly(now, 0.5, 1.0)
	if polled.Status != "" || polled.Severity != "" {
		t.Fatalf("fixture = status %q severity %q, want both unset as the usage endpoint leaves them",
			polled.Status, polled.Severity)
	}
	if polled.Blocking() {
		t.Fatal("fixture reads as blocking, want a window only its utilization condemns")
	}

	score := ScoreAuth(cfg, seat("seat", now, polled), opus, now)
	if score.Eligible || score.Reason != model.ReasonSpent {
		t.Fatalf("eligible=%v reason=%q, want eligible=false reason=%q",
			score.Eligible, score.Reason, model.ReasonSpent)
	}
}

// A missing snapshot and a snapshot that says nothing about this request are
// different operator problems, so they carry different reasons.
func TestNoSnapshotAndNoBearingWindowDiffer(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	snaps := snapshots(
		seat("empty", now),
		seat("other-family", now, paced(model.WindowWeeklyScoped, model.FamilyOpus, now, 0.5, 0.2)),
	)
	ranked := Rank(cfg, snaps, []string{"missing", "empty", "other-family"}, fable, now)

	for _, tc := range []struct{ id, reason string }{
		{"missing", model.ReasonNoSnapshot},
		{"empty", model.ReasonNoWindow},
		{"other-family", model.ReasonNoWindow},
	} {
		s := scoreOf(t, ranked, tc.id)
		if s.Eligible || s.Reason != tc.reason {
			t.Fatalf("%s: eligible=%v reason=%q, want eligible=false reason=%q",
				tc.id, s.Eligible, s.Reason, tc.reason)
		}
	}
}

// A window with no open period has no place on the curve, so it adds no slack
// and no weight. Its recorded state still gates: a credential the provider has
// refused is refused whether or not the plugin knows when the window turns
// over.
func TestUnopenedWindowScoresNothingAndStillGates(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow
	live := weekly(now, 0.5, 0.2)

	idle := func(util float64) model.Window { return unopened(model.WindowSession, "", util) }

	t.Run("a reading under full does not gate", func(t *testing.T) {
		for _, util := range []float64{0, 0.9, 0.999} {
			score := ScoreAuth(cfg, seat("seat", now, live, idle(util)), opus, now)
			if !score.Eligible {
				t.Errorf("at %v: eligible=false reason=%q, want an unopened window with room not to gate",
					util, score.Reason)
			}
		}
	})

	t.Run("provider rejection gates", func(t *testing.T) {
		dead := idle(0)
		dead.Status = model.StatusRejected

		score := ScoreAuth(cfg, seat("seat", now, live, dead), opus, now)
		if score.Eligible || score.Reason != model.ReasonRejected {
			t.Fatalf("eligible=%v reason=%q, want eligible=false reason=%q",
				score.Eligible, score.Reason, model.ReasonRejected)
		}
	})

	t.Run("another family's unopened cap does not gate", func(t *testing.T) {
		opusCap := unopened(model.WindowWeeklyScoped, model.FamilyOpus, 1.0)
		if score := ScoreAuth(cfg, seat("seat", now, live, opusCap), fable, now); !score.Eligible {
			t.Fatalf("eligible=false reason=%q, want an Opus cap not to gate a Fable request", score.Reason)
		}
	})

	// A seat whose only reading is a rejection is out of the pool, not the
	// winner of a one-candidate field.
	t.Run("a rejected seat never wins", func(t *testing.T) {
		dead := idle(0)
		dead.Status = model.StatusRejected

		snaps := snapshots(seat("a-rejected", now, dead), seat("b-healthy", now, live))
		ranked := Rank(cfg, snaps, []string{"a-rejected", "b-healthy"}, opus, now)

		if r := scoreOf(t, ranked, "a-rejected"); r.Eligible || r.Reason != model.ReasonRejected {
			t.Fatalf("a-rejected: eligible=%v reason=%q, want eligible=false reason=%q",
				r.Eligible, r.Reason, model.ReasonRejected)
		}
		best, ok := Best(ranked)
		if !ok || best.AuthID != "b-healthy" {
			t.Fatalf("winner = (%q, %v), want (b-healthy, true)", best.AuthID, ok)
		}
		if _, ok := Best(Rank(cfg, snaps, []string{"a-rejected"}, opus, now)); ok {
			t.Fatal("Best returned a provider-rejected credential from a one-candidate field")
		}
	})
}

// The fullness gate sits outside the open-period guard, so a bearing window
// with no period on the clock is read for fullness all the same. Such a window
// has no place on the curve — no weight, and no term in the cost — and a
// provider reporting it full has still reported that this cap has nothing left.
func TestFullnessIsReadOnAWindowWithNoOpenPeriod(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow
	live := weekly(now, 0.5, 0.1)
	bare := ScoreAuth(cfg, seat("seat", now, live), opus, now)

	for _, util := range []float64{1.0, 1.5} {
		full := unopened(model.WindowWeeklyScoped, model.FamilyOpus, util)
		if !full.ResetsAt.IsZero() || full.Duration <= 0 {
			t.Fatalf("fixture = ResetsAt %v Duration %v, want a length and no reset instant",
				full.ResetsAt, full.Duration)
		}

		score := ScoreAuth(cfg, seat("seat", now, live, full), opus, now)
		if score.Eligible || score.Reason != model.ReasonSpent {
			t.Fatalf("at %v: eligible=%v reason=%q, want eligible=false reason=%q",
				util, score.Eligible, score.Reason, model.ReasonSpent)
		}
		if got := windowScoreOf(t, score, model.WindowWeeklyScoped, model.FamilyOpus).Weight; got != 0 {
			t.Fatalf("at %v: weight = %v, want 0: it has no place on the curve", util, got)
		}
		if score.Cost != bare.Cost {
			t.Fatalf("at %v: cost = %v, want the live window's own %v", util, score.Cost, bare.Cost)
		}
	}
}

// A utilization that is not a finite number cannot be placed against the curve
// or ordered against another seat's score.
func TestNonFiniteUtilizationIsIneligible(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	for _, tc := range []struct {
		name string
		util float64
	}{
		{"NaN", math.NaN()},
		{"positive infinity", math.Inf(1)},
		{"negative infinity", math.Inf(-1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			score := ScoreAuth(cfg, seat("seat", now, weekly(now, 0.5, tc.util)), opus, now)
			if score.Eligible || score.Reason != model.ReasonBadReading {
				t.Fatalf("eligible=%v reason=%q, want eligible=false reason=%q",
					score.Eligible, score.Reason, model.ReasonBadReading)
			}
		})
	}

	t.Run("an unopened window's reading is still read", func(t *testing.T) {
		dead := model.Window{Kind: model.WindowSession, Utilization: math.NaN(), Duration: model.SessionDuration}
		score := ScoreAuth(cfg, seat("seat", now, weekly(now, 0.5, 0.2), dead), opus, now)
		if score.Eligible || score.Reason != model.ReasonBadReading {
			t.Fatalf("eligible=%v reason=%q, want eligible=false reason=%q",
				score.Eligible, score.Reason, model.ReasonBadReading)
		}
	})

	t.Run("another family's cap is not read", func(t *testing.T) {
		score := ScoreAuth(cfg, seat("seat", now,
			weekly(now, 0.5, 0.2),
			paced(model.WindowWeeklyScoped, model.FamilyOpus, now, 0.5, math.NaN()),
		), fable, now)
		if !score.Eligible {
			t.Fatalf("eligible=false reason=%q, want an Opus cap unread by a Fable request", score.Reason)
		}
	})
}

// NaN compares false against every number, so a comparator without a branch for
// it is not transitive and orders by whatever order the host offered.
func TestRankOrdersUnreadableCostsLast(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	snaps := snapshots(
		seat("good-high", now, weekly(now, 0.9, 0.1)),
		seat("good-low", now, weekly(now, 0.5, 0.4)),
		// Sorts before the dear seat by id, after it by eligibility order.
		seat("nan-a", now, weekly(now, 0.5, math.NaN())),
		seat("nan-b", now, weekly(now, 0.5, math.NaN())),
		// A hair short of full, so it is still in the pool and dear enough to
		// sort behind both good seats.
		seat("y-dear", now, weekly(now, 0.5, 0.999)),
	)
	want := []string{"good-high", "good-low", "y-dear", "nan-a", "nan-b"}

	orders := [][]string{
		{"good-high", "good-low", "y-dear", "nan-a", "nan-b"},
		{"nan-a", "nan-b", "y-dear", "good-low", "good-high"},
		{"nan-b", "good-low", "y-dear", "nan-a", "good-high"},
		{"y-dear", "nan-a", "good-high", "nan-b", "good-low"},
	}
	for _, order := range orders {
		ranked := Rank(cfg, snaps, append([]string{}, order...), opus, now)
		if got := rankedIDs(ranked); !reflect.DeepEqual(got, want) {
			t.Fatalf("Rank(%v) = %v, want %v", order, got, want)
		}
	}

	ranked := Rank(cfg, snaps, orders[0], opus, now)
	// The order above is an eligible dear seat ahead of two unreadable ones,
	// not one ineligible seat ahead of another.
	if dear := scoreOf(t, ranked, "y-dear"); !dear.Eligible || dear.Cost <= 0 {
		t.Fatalf("y-dear = eligible %v cost %v, want an eligible seat with a positive cost",
			dear.Eligible, dear.Cost)
	}
	best, ok := Best(ranked)
	if !ok || best.AuthID != "good-high" {
		t.Fatalf("winner = (%q, %v), want (good-high, true)", best.AuthID, ok)
	}
}

// Cost is the weighted window sum and nothing else: no penalty term, no
// tie-break, no bonus for a credential that happens to be idle. It is
// reconstructible from the breakdown the same score carries.
// The scoped term keys on model.FamilyOf on both sides, so provider prefixes,
// date suffixes and context markers on the model id resolve, and a Scope
// spelled as the usage endpoint's display name matches too.
func TestScopedWindowCountsOnlyForItsOwnFamily(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	cases := []struct {
		modelID string
		scope   string
		counts  bool
	}{
		{opus, model.FamilyOpus, true},
		{fable, model.FamilyOpus, false},
	}
	for _, tc := range cases {
		t.Run(tc.modelID+" vs "+tc.scope, func(t *testing.T) {
			// A full cap: it moves the cost, and gates, only when it counts.
			snap := seat("seat", now,
				weekly(now, 0.5, 0.3),
				paced(model.WindowWeeklyScoped, tc.scope, now, 0.5, 1.0),
			)
			score := ScoreAuth(cfg, snap, tc.modelID, now)
			bare := ScoreAuth(cfg, seat("seat", now, weekly(now, 0.5, 0.3)), tc.modelID, now)

			wantWeight := 0.0
			if tc.counts {
				wantWeight = cfg.ScopedWeight
			}
			scoped := windowScoreOf(t, score, model.WindowWeeklyScoped, tc.scope)
			if scoped.Weight != wantWeight {
				t.Fatalf("scoped weight = %v, want %v", scoped.Weight, wantWeight)
			}
			if want := -wantWeight * scoped.Slack; math.Abs(score.Cost-bare.Cost-want) > tolerance {
				t.Fatalf("the scoped cap moved the cost by %v, want %v", score.Cost-bare.Cost, want)
			}
			wantReason := model.ReasonSpent
			if !tc.counts {
				wantReason = model.ReasonEligible
			}
			if score.Eligible == tc.counts || score.Reason != wantReason {
				t.Fatalf("eligible=%v reason=%q, want a full cap to gate exactly when it counts",
					score.Eligible, score.Reason)
			}
		})
	}
}

// Two live seats, read from the usage endpoint at the same instant. Seat B has
// nearly spent its session window and most of a weekly window that resets
// tonight; seat A is barely into a weekly window that resets in a week. Seat
// B's remaining weekly budget is the perishable one, so both readings route to
// it.
func TestLiveSeatsRouteIntoTheClosingWindow(t *testing.T) {
	cfg := model.Defaults().Pace

	// The two readings, parameterised on the session window because that is
	// the only reading the first two cases differ in.
	readSeatA := func(t *testing.T, now time.Time, session float64) model.AuthSnapshot {
		return seat("seat-a", now,
			window(model.WindowSession, "", session, at(t, "2026-09-04T22:09:59Z")),
			window(model.WindowWeekly, "", 0.04, at(t, "2026-09-11T18:59:59Z")),
			window(model.WindowWeeklyScoped, model.FamilyFable, 0, at(t, "2026-09-11T18:59:59Z")),
		)
	}
	readSeatB := func(t *testing.T, now time.Time, session float64) model.AuthSnapshot {
		return seat("seat-b", now,
			window(model.WindowSession, "", session, at(t, "2026-09-04T22:20:00Z")),
			window(model.WindowWeekly, "", 0.54, at(t, "2026-09-05T06:00:00Z")),
			window(model.WindowWeeklyScoped, model.FamilyFable, 0.67, at(t, "2026-09-05T06:00:00Z")),
		)
	}

	t.Run("a nearly spent session window does not take a seat out of the pool", func(t *testing.T) {
		now := testNow
		seatA := readSeatA(t, now, 0.80)
		seatB := readSeatB(t, now, 0.99)

		ranked := Rank(cfg, snapshots(seatA, seatB), []string{"seat-a", "seat-b"}, fable, now)
		b := scoreOf(t, ranked, "seat-b")
		if !b.Eligible {
			t.Fatalf("seat-b eligible=false reason=%q, want a session window with room not to gate",
				b.Reason)
		}
		// The session window is a rate limit rather than a budget, so it
		// carries no weight and the pick still turns on the weekly windows.
		if got := windowScoreOf(t, b, model.WindowSession, "").Weight; got != 0 {
			t.Fatalf("seat-b session weight = %v, want 0", got)
		}

		best, ok := Best(ranked)
		if !ok {
			t.Fatal("no eligible credential")
		}
		if best.AuthID != "seat-b" {
			t.Fatalf("winner = %q (seat-a %v, seat-b %v), want seat-b: its weekly headroom expires tonight",
				best.AuthID, scoreOf(t, ranked, "seat-a").Cost, b.Cost)
		}
	})

	// The same two seats, with seat B's session window at its cap. The
	// provider says that seat can serve nothing for the next few hours, so its
	// perishable weekly budget no longer buys it the request.
	t.Run("a spent session window does take a seat out of the pool", func(t *testing.T) {
		now := testNow
		seatA := readSeatA(t, now, 0.80)
		seatB := readSeatB(t, now, 1.00)

		ranked := Rank(cfg, snapshots(seatA, seatB), []string{"seat-a", "seat-b"}, fable, now)
		b := scoreOf(t, ranked, "seat-b")
		if b.Eligible || b.Reason != model.ReasonSpent {
			t.Fatalf("seat-b eligible=%v reason=%q, want eligible=false reason=%q",
				b.Eligible, b.Reason, model.ReasonSpent)
		}
		// Gated on the reading, not on a weight: the window still contributes
		// nothing to the cost, and seat B is still the cheaper of the two.
		if got := windowScoreOf(t, b, model.WindowSession, "").Weight; got != 0 {
			t.Fatalf("seat-b session weight = %v, want 0", got)
		}
		a := scoreOf(t, ranked, "seat-a")
		if b.Cost >= a.Cost {
			t.Fatalf("seat-a cost %v, seat-b cost %v, want seat-b still the cheaper: only the gate keeps it out",
				a.Cost, b.Cost)
		}

		best, ok := Best(ranked)
		if !ok || best.AuthID != "seat-a" {
			t.Fatalf("winner = (%q, %v), want seat-a: seat-b can serve nothing until its session resets",
				best.AuthID, ok)
		}
	})

}

// The curve exponent is a policy dial, not a constant factor: on the power
// shape it reorders candidates that sit at different points in their windows.
func TestCurveExponentReordersCandidates(t *testing.T) {
	now := testNow
	early := seat("early", now, weekly(now, 0.25, 0.10))
	late := seat("late", now, weekly(now, 0.90, 0.60))
	snaps := snapshots(early, late)
	ids := []string{"early", "late"}

	cases := []struct {
		name     string
		exponent float64
		want     string
	}{
		// Front-loaded spending expects a lot early, so the lightly used seat
		// looks furthest behind.
		{"below one", 0.5, "early"},
		// Conservative early spending expects almost nothing at a quarter
		// elapsed, so the heavily used seat late in its window wins instead.
		{"above one", 3, "late"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := model.Defaults().Pace
			cfg.Shape = model.ShapePower
			cfg.CurveExponent = tc.exponent
			ranked := Rank(cfg, snaps, ids, opus, now)
			best, ok := Best(ranked)
			if !ok {
				t.Fatal("no eligible credential")
			}
			if best.AuthID != tc.want {
				t.Fatalf("winner = %q (early %v, late %v), want %q", best.AuthID,
					scoreOf(t, ranked, "early").Cost, scoreOf(t, ranked, "late").Cost, tc.want)
			}
		})
	}
}

func TestRankIsDeterministicAndLeavesInputsAlone(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	snaps := snapshots(
		seat("a", now, weekly(now, 0.9, 0.1)),
		seat("b", now, weekly(now, 0.5, 0.5)),
		seat("c", now, weekly(now, 0.5, 0.5)),
		seat("d", now, weekly(now, 0.5, 0.99)),
		seat("f", now, weekly(now, 0.5, 1.0)),
	)
	// Eligible by cost, ties broken by id, then the ineligible by the same
	// rule: "d" runs over its target and so is the dearest seat still in the
	// pool, "e" has no snapshot and scores zero, and "f" is spent and carries
	// the cost that puts it last.
	want := []string{"a", "b", "c", "d", "e", "f"}

	orders := [][]string{
		{"a", "b", "c", "d", "e", "f"},
		{"f", "e", "d", "c", "b", "a"},
		{"c", "a", "e", "b", "f", "d"},
		{"b", "e", "a", "d", "c", "f"},
	}
	for _, order := range orders {
		candidates := append([]string{}, order...)
		before := append([]string{}, order...)
		originalWindows := append([]model.Window{}, snaps["a"].Windows...)

		got := rankedIDs(Rank(cfg, snaps, candidates, opus, now))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Rank(%v) = %v, want %v", order, got, want)
		}
		if !reflect.DeepEqual(candidates, before) {
			t.Fatalf("candidate ids reordered to %v, want %v", candidates, before)
		}
		if !reflect.DeepEqual(snaps["a"].Windows, originalWindows) {
			t.Fatal("snapshot windows modified")
		}
	}
}

// The host offers a candidate list, not a set. A repeated id is one credential
// and must not occupy two places in the ranking.
func TestRankScoresARepeatedCandidateOnce(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	snaps := snapshots(seat("a", now, weekly(now, 0.5, 0.2)))
	ranked := Rank(cfg, snaps, []string{"a", "ghost", "a", "ghost", "a"}, opus, now)

	if got, want := rankedIDs(ranked), []string{"a", "ghost"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Rank = %v, want %v", got, want)
	}
}

func TestRankScoresACandidateWithNoSnapshot(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	ranked := Rank(cfg, nil, []string{"ghost"}, opus, now)
	if len(ranked) != 1 {
		t.Fatalf("Rank returned %d scores, want 1", len(ranked))
	}
	if ranked[0].AuthID != "ghost" || ranked[0].Eligible || ranked[0].Reason != model.ReasonNoSnapshot {
		t.Fatalf("score = %+v, want ghost ineligible with %q", ranked[0], model.ReasonNoSnapshot)
	}
	if _, ok := Best(ranked); ok {
		t.Fatal("Best returned a credential with no snapshot")
	}
}

// Rank carries the id the host offered even when the stored snapshot disagrees,
// since that id is what the caller binds and reports.
func TestRankUsesTheCandidateID(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	snaps := map[string]model.AuthSnapshot{
		"candidate": seat("", now, weekly(now, 0.5, 0.2)),
	}
	ranked := Rank(cfg, snaps, []string{"candidate"}, opus, now)
	if ranked[0].AuthID != "candidate" {
		t.Fatalf("AuthID = %q, want %q", ranked[0].AuthID, "candidate")
	}
}

func TestBest(t *testing.T) {
	cases := []struct {
		name   string
		scores []model.Score
		want   string
		ok     bool
	}{
		{"empty", nil, "", false},
		{
			"none eligible",
			[]model.Score{
				{AuthID: "a", Cost: 1, Reason: model.ReasonBadReading},
				{AuthID: "b", Cost: 2, Reason: model.ReasonRejected},
			},
			"", false,
		},
		{
			"skips a cheaper ineligible",
			[]model.Score{
				{AuthID: "a", Cost: 0.1},
				{AuthID: "b", Cost: 1, Eligible: true},
			},
			"b", true,
		},
		{
			"unsorted input",
			[]model.Score{
				{AuthID: "a", Cost: 0.1, Eligible: true},
				{AuthID: "b", Cost: 0.9, Eligible: true},
				{AuthID: "c", Cost: 0.5, Eligible: true},
			},
			"a", true,
		},
		{
			"ties break on id",
			[]model.Score{
				{AuthID: "z", Cost: 0.5, Eligible: true},
				{AuthID: "y", Cost: 0.5, Eligible: true},
			},
			"y", true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			best, ok := Best(tc.scores)
			if ok != tc.ok || best.AuthID != tc.want {
				t.Fatalf("Best = (%q, %v), want (%q, %v)", best.AuthID, ok, tc.want, tc.ok)
			}
		})
	}
}

// The split the default weights rely on: on a seat with a weekly cap the
// session window is a rate limit rather than a budget, so no reading of it
// moves the cost, whatever the reading says. Eligibility is the other half of
// the split, and it turns only on what the provider has reported — a refusal
// recorded against the window, or a window it reports as full.
func TestSessionWindowPacesNothingAndGatesOnWhatTheProviderReports(t *testing.T) {
	cfg := model.Defaults().Pace
	now := testNow

	bare := ScoreAuth(cfg, seat("bare", now, weekly(now, 0.5, 0.1)), opus, now)
	busy := func(util float64) model.Score {
		return ScoreAuth(cfg, seat("busy", now,
			paced(model.WindowSession, "", now, 0.5, util),
			weekly(now, 0.5, 0.1),
		), opus, now)
	}

	// Costing nothing holds at every reading, including a full one: the gate
	// below is not a weight in disguise.
	for _, util := range []float64{0, 0.2, 1.0, 1.5} {
		if score := busy(util); score.Cost != bare.Cost {
			t.Errorf("cost with a session window at %v = %v, want the weekly window's %v",
				util, score.Cost, bare.Cost)
		}
	}

	for _, util := range []float64{0, 0.2, 0.9, 0.999} {
		if score := busy(util); !score.Eligible {
			t.Errorf("session window at %v: eligible=false reason=%q, want a window with room not to gate",
				util, score.Reason)
		}
	}

	for _, util := range []float64{1.0, 1.5} {
		score := busy(util)
		if score.Eligible || score.Reason != model.ReasonSpent {
			t.Errorf("session window at %v: eligible=%v reason=%q, want eligible=false reason=%q",
				util, score.Eligible, score.Reason, model.ReasonSpent)
		}
	}

	refused := paced(model.WindowSession, "", now, 0.5, 0.4)
	refused.Status = model.StatusRejected
	score := ScoreAuth(cfg, seat("refused", now, refused, weekly(now, 0.5, 0.1)), opus, now)
	if score.Eligible || score.Reason != model.ReasonRejected {
		t.Fatalf("eligible=%v reason=%q, want a refused session window to gate",
			score.Eligible, score.Reason)
	}
}

// A credential whose usage read failed is not a credential without caps: the
// first tells an operator to look at the endpoint, the second at the model.
func TestFailedReadIsNotAMissingCap(t *testing.T) {
	now := time.Now().UTC()
	cfg := model.Defaults().Pace

	read := model.AuthSnapshot{AuthID: "seat", ObservedAt: now}
	if score := ScoreAuth(cfg, read, fable, now); score.Reason != model.ReasonNoWindow {
		t.Errorf("reason = %q, want %q", score.Reason, model.ReasonNoWindow)
	}

	failed := model.AuthSnapshot{AuthID: "seat", ObservedAt: now, Err: "usage endpoint throttled"}
	score := ScoreAuth(cfg, failed, fable, now)
	if score.Eligible || score.Reason != model.ReasonFetchFailed {
		t.Errorf("eligible=%v reason=%q, want eligible=false reason=%q",
			score.Eligible, score.Reason, model.ReasonFetchFailed)
	}
}

// Cost counts against a credential, so a credential nothing is known about
// scores zero, which is the cheapest a real one can be. Eligibility is what
// keeps it out of the running, and this pins that: an unread credential must
// never take a request from one carrying an honest cost.
func TestAnUnreadCredentialNeverLooksCheapest(t *testing.T) {
	now := time.Now().UTC()
	cfg := model.Defaults().Pace

	read := seat("read", now, weekly(now, 0.5, 0.9))
	unread := model.AuthSnapshot{AuthID: "unread", ObservedAt: now, Err: "usage endpoint throttled"}

	ranked := Rank(cfg, snapshots(read, unread), []string{"read", "unread"}, opus, now)
	if got := scoreOf(t, ranked, "unread"); got.Cost != 0 || got.Eligible {
		t.Fatalf("unread = cost %v eligible %v, want zero cost and ineligible", got.Cost, got.Eligible)
	}
	if got := scoreOf(t, ranked, "read"); got.Cost <= 0 {
		t.Fatalf("read = cost %v, want a positive cost so the zero is the cheaper number", got.Cost)
	}

	best, ok := Best(ranked)
	if !ok || best.AuthID != "read" {
		t.Fatalf("Best = %q (%v), want the read credential despite its dearer cost", best.AuthID, ok)
	}
	if ranked[0].AuthID != "read" {
		t.Errorf("Rank put %q first, want the read credential", ranked[0].AuthID)
	}
}

// A window carrying no weight contributes no term, so an unreadable reading on
// one must not reach Cost. It still gates the credential — the reading is
// unusable — but the cost it reports has to stay a number the status page can
// print, because the page derives its own total from the weighted windows and
// would otherwise disagree with the scorer.
func TestAnUnreadableZeroWeightWindowLeavesCostFinite(t *testing.T) {
	now := time.Now().UTC()
	cfg := model.Defaults().Pace

	snap := seat("seat", now,
		paced(model.WindowSession, "", now, 0.5, math.NaN()),
		weekly(now, 0.5, 0.4),
	)
	score := ScoreAuth(cfg, snap, opus, now)

	if math.IsNaN(score.Cost) || math.IsInf(score.Cost, 0) {
		t.Errorf("cost = %v, want a finite number", score.Cost)
	}
	// The weekly window alone sets it, and the reading still gates.
	weeklyOnly := ScoreAuth(cfg, seat("seat", now, weekly(now, 0.5, 0.4)), opus, now)
	if math.Abs(score.Cost-weeklyOnly.Cost) > tolerance {
		t.Errorf("cost = %v, want the weighted windows' own total %v", score.Cost, weeklyOnly.Cost)
	}
	if score.Eligible || score.Reason != model.ReasonBadReading {
		t.Errorf("eligible=%v reason=%q, want ineligible with %q",
			score.Eligible, score.Reason, model.ReasonBadReading)
	}
}

// The two staleness gates the pick applies before a reading is scored at all.
// A credential with no reading and one whose reading is too old are different
// facts, and each names its own reason in place of a window breakdown.
func TestStalenessGatesRunBeforeScoring(t *testing.T) {
	cfg := model.Defaults()
	now := testNow
	fresh := seat("fresh", now, weekly(now, 0.5, 0.2))
	old := seat("old", now.Add(-cfg.Quota.MaxStaleness-time.Minute), weekly(now, 0.5, 0.2))

	if s := ScoreWithStaleness(cfg, model.AuthSnapshot{}, false, "missing", opus, now); s.Eligible ||
		s.Reason != model.ReasonNoSnapshot || s.AuthID != "missing" {
		t.Errorf("no snapshot = %+v, want ineligible %q for the id the caller holds", s, model.ReasonNoSnapshot)
	}
	if s := ScoreWithStaleness(cfg, old, true, "old", opus, now); s.Eligible || s.Reason != model.ReasonStale {
		t.Errorf("stale snapshot = %+v, want ineligible %q", s, model.ReasonStale)
	}
	// The candidate id wins over the snapshot's own, which may be spelled
	// differently or not at all.
	if s := ScoreWithStaleness(cfg, fresh, true, "offered-as", opus, now); !s.Eligible ||
		s.AuthID != "offered-as" || len(s.Windows) == 0 {
		t.Errorf("fresh snapshot = %+v, want it scored under the offered id", s)
	}

	ranked := RankWithStaleness(cfg, snapshots(fresh, old), []string{"fresh", "old"}, opus, now)
	if got := rankedIDs(ranked); !reflect.DeepEqual(got, []string{"fresh", "old"}) {
		t.Fatalf("Rank = %v, want the fresh seat ahead of the stale one", got)
	}
	if s := scoreOf(t, ranked, "old"); s.Eligible || s.Reason != model.ReasonStale {
		t.Errorf("stale candidate = %+v, want ineligible %q rather than %q",
			s, model.ReasonStale, model.ReasonNoSnapshot)
	}
	if s := scoreOf(t, ranked, "fresh"); !s.Eligible {
		t.Errorf("fresh candidate = %+v, want it scored", s)
	}
}

// A pool mixing seats with an all-models weekly window and seats without one,
// each with a Fable weekly window. On a model outside Fable, a SessionOnly
// seat ranks ahead of every capped seat whatever their costs, and among
// SessionOnly seats the 5-hour window is paced: the one furthest behind its
// plan first, an unopened one next, one ahead of its plan last. On Fable every
// seat has a weekly cap, so the order is the weekly pacing alone.
func TestSessionOnlySeatsRankAheadOfCappedSeats(t *testing.T) {
	now := testNow
	fableCap := paced(model.WindowWeeklyScoped, model.FamilyFable, now, 0.5, 0.2)
	pool := snapshots(
		seat("capped-behind", now, paced(model.WindowSession, "", now, 0.5, 0.1), weekly(now, 0.9, 0.1), fableCap),
		seat("capped-ahead", now, paced(model.WindowSession, "", now, 0.5, 0.1), weekly(now, 0.2, 0.8), fableCap),
		seat("session-only-behind", now, paced(model.WindowSession, "", now, 0.5, 0.1), fableCap),
		seat("session-only-unopened", now, unopened(model.WindowSession, "", 0), fableCap),
		seat("session-only-ahead", now, paced(model.WindowSession, "", now, 0.5, 0.8), fableCap),
	)
	ids := []string{"capped-ahead", "capped-behind", "session-only-ahead", "session-only-behind", "session-only-unopened"}
	cfg := model.Defaults().Pace

	opusRank := Rank(cfg, pool, ids, opus, now)
	if got, want := rankedIDs(opusRank), []string{"session-only-behind", "session-only-unopened", "session-only-ahead", "capped-behind", "capped-ahead"}; !slices.Equal(got, want) {
		t.Fatalf("opus ranked %v, want %v", got, want)
	}
	for _, s := range opusRank {
		if want := strings.HasPrefix(s.AuthID, "session-only-"); s.SessionOnly != want {
			t.Errorf("%s: SessionOnly = %v, want %v", s.AuthID, s.SessionOnly, want)
		}
	}
	if w := windowScoreOf(t, scoreOf(t, opusRank, "session-only-behind"), model.WindowSession, "").Weight; w != 1 {
		t.Errorf("session-only-behind 5-hour weight = %v, want 1", w)
	}
	if w := windowScoreOf(t, scoreOf(t, opusRank, "capped-behind"), model.WindowSession, "").Weight; w != cfg.SessionWeight {
		t.Errorf("capped-behind 5-hour weight = %v, want the session weight %v", w, cfg.SessionWeight)
	}

	fableRank := Rank(cfg, pool, ids, fable, now)
	if got, want := rankedIDs(fableRank), []string{"capped-behind", "session-only-ahead", "session-only-behind", "session-only-unopened", "capped-ahead"}; !slices.Equal(got, want) {
		t.Fatalf("fable ranked %v, want %v", got, want)
	}
	for _, s := range fableRank {
		if s.SessionOnly {
			t.Errorf("%s: SessionOnly on a Fable request, want the Fable cap to count", s.AuthID)
		}
	}
}

// A SessionOnly seat's 5-hour window weighs 1 whatever the weights are, so
// zero weights still pace it and a large one does not inflate its cost.
func TestSessionOnlySeatWeighsItsSessionWindowAtOne(t *testing.T) {
	now := testNow
	for _, wts := range [][2]float64{{0, 0}, {3, 0}, {0, 5}} {
		cfg := model.Defaults().Pace
		cfg.SessionWeight, cfg.WeeklyWeight = wts[0], wts[1]
		s := ScoreAuth(cfg, seat("session-only", now, paced(model.WindowSession, "", now, 0.5, 0.1)), opus, now)
		if w := windowScoreOf(t, s, model.WindowSession, "").Weight; w != 1 {
			t.Errorf("session-weight %v, weekly-weight %v: 5-hour weight = %v, want 1", wts[0], wts[1], w)
		}
	}
}

// A SessionOnly seat is still gated: once its 5-hour window is full, a capped
// seat takes the conversation.
func TestFullSessionOnlySeatFallsThroughToACappedSeat(t *testing.T) {
	now := testNow
	cfg := model.Defaults().Pace
	pool := snapshots(
		seat("capped", now, paced(model.WindowSession, "", now, 0.5, 0.1), weekly(now, 0.2, 0.8)),
		seat("session-only", now, paced(model.WindowSession, "", now, 0.5, 1.0)),
	)
	scores := Rank(cfg, pool, []string{"capped", "session-only"}, opus, now)
	if s := scoreOf(t, scores, "session-only"); s.Eligible || s.Reason != model.ReasonSpent {
		t.Fatalf("session-only eligible=%v reason=%q, want a full 5-hour window to gate", s.Eligible, s.Reason)
	}
	if best, ok := Best(scores); !ok || best.AuthID != "capped" {
		t.Fatalf("best = %q (ok=%v), want capped", best.AuthID, ok)
	}
}

// SessionOnly needs a 5-hour window to pace: a reading holding only another
// family's cap bears on nothing and is not SessionOnly.
func TestSessionOnlyNeedsASessionWindow(t *testing.T) {
	now := testNow
	s := ScoreAuth(model.Defaults().Pace, seat("odd", now, paced(model.WindowWeeklyScoped, model.FamilyFable, now, 0.5, 0.2)), opus, now)
	if s.SessionOnly || s.Eligible || s.Reason != model.ReasonNoWindow {
		t.Fatalf("SessionOnly=%v eligible=%v reason=%q, want an ineligible seat with no bearing window", s.SessionOnly, s.Eligible, s.Reason)
	}
}

// Only a usage-endpoint read covers every window. A reading built from
// response headers alone holds the windows traffic touched, so a capped seat
// read that way is not taken for a SessionOnly one.
func TestHeaderOnlyReadingIsNeverSessionOnly(t *testing.T) {
	now := testNow
	snap := seat("max", now, paced(model.WindowSession, "", now, 0.5, 0.9))
	snap.Source = model.SourceResponseHeaders
	if s := ScoreAuth(model.Defaults().Pace, snap, opus, now); s.SessionOnly {
		t.Fatalf("SessionOnly on a header-only reading, want a missing weekly window to count only from the usage endpoint")
	}
}

// A seat whose usage-endpoint reading holds weekly windows and no 5-hour
// window is a capped seat: it is not SessionOnly, and its cost is its weekly
// terms, the all-models window's and on Fable its family cap's.
func TestSeatWithNoSessionWindowPacesOnItsWeeklyWindows(t *testing.T) {
	now := testNow
	cfg := model.Defaults().Pace
	snap := seat("no-session", now, weekly(now, 0.5, 0.3), paced(model.WindowWeeklyScoped, model.FamilyFable, now, 0.5, 0.1))
	target := Target(cfg, 0.5)
	for _, tc := range []struct {
		modelID string
		want    float64
	}{
		{opus, -cfg.WeeklyWeight * (target - 0.3)},
		{fable, -cfg.WeeklyWeight*(target-0.3) - cfg.ScopedWeight*(target-0.1)},
	} {
		s := ScoreAuth(cfg, snap, tc.modelID, now)
		if !s.Eligible || s.SessionOnly {
			t.Fatalf("%s: eligible=%v SessionOnly=%v reason=%q, want an eligible capped seat", tc.modelID, s.Eligible, s.SessionOnly, s.Reason)
		}
		if math.Abs(s.Cost-tc.want) > 1e-12 {
			t.Errorf("%s: cost = %v, want the weekly terms, %v", tc.modelID, s.Cost, tc.want)
		}
	}
}

func TestApplyCeilings(t *testing.T) {
	now := testNow
	cfg := model.Defaults().Pace
	snaps := snapshots(
		seat("weekly-at", now, weekly(now, 0.9, 0.9)),
		seat("session-at", now, paced(model.WindowSession, "", now, 0.5, 0.95), weekly(now, 0.5, 0.2)),
		seat("fable-scope-at", now, weekly(now, 0.5, 0.2), paced(model.WindowWeeklyScoped, model.FamilyFable, now, 0.5, 0.95)),
		seat("under", now, weekly(now, 0.5, 0.89)),
		seat("no-ceiling", now, weekly(now, 0.5, 0.95)),
		seat("spent", now, weekly(now, 0.5, 1)),
	)
	ids := []string{"weekly-at", "session-at", "fable-scope-at", "under", "no-ceiling", "spent"}
	ceilingOf := func(id string) (model.Ceiling, bool) {
		if id == "no-ceiling" {
			return model.Ceiling{}, false
		}
		return model.Ceiling{AuthID: id, Levels: map[string]model.CeilingLevel{"five_hour": {Level: 0.9}, "seven_day": {Level: 0.9}, "weekly_scoped:Fable": {Level: 0.9}}}, true
	}
	for _, tc := range []struct {
		modelID string
		want    map[string]string
	}{
		{opus, map[string]string{
			"weekly-at": model.ReasonCeiling, "session-at": model.ReasonCeiling, "fable-scope-at": model.ReasonEligible,
			"under": model.ReasonEligible, "no-ceiling": model.ReasonEligible, "spent": model.ReasonSpent,
		}},
		{fable, map[string]string{
			"weekly-at": model.ReasonCeiling, "session-at": model.ReasonCeiling, "fable-scope-at": model.ReasonCeiling,
			"under": model.ReasonEligible, "no-ceiling": model.ReasonEligible, "spent": model.ReasonSpent,
		}},
	} {
		scores := Rank(cfg, snaps, ids, tc.modelID, now)
		ApplyCeilings(scores, snaps, tc.modelID, now, ceilingOf)
		for id, reason := range tc.want {
			s := scoreOf(t, scores, id)
			if s.Reason != reason || s.Eligible != (reason == model.ReasonEligible) {
				t.Errorf("%s %s: score %+v, want reason %q", tc.modelID, id, s, reason)
			}
		}
		for i := 1; i < len(scores); i++ {
			if scores[i].Eligible && !scores[i-1].Eligible {
				t.Errorf("%s: ranked %v puts an ineligible seat ahead of an eligible one", tc.modelID, rankedIDs(scores))
			}
		}
	}

	// A level on the weekly window alone leaves a seat whose 5-hour window
	// is past it eligible.
	weeklyOnly := func(id string) (model.Ceiling, bool) {
		return model.Ceiling{AuthID: id, Levels: map[string]model.CeilingLevel{"seven_day": {Level: 0.9}}}, true
	}
	scores := Rank(cfg, snaps, ids, fable, now)
	ApplyCeilings(scores, snaps, fable, now, weeklyOnly)
	for id, reason := range map[string]string{"weekly-at": model.ReasonCeiling, "session-at": model.ReasonEligible, "fable-scope-at": model.ReasonEligible} {
		if s := scoreOf(t, scores, id); s.Reason != reason {
			t.Errorf("weekly level only, %s: score %+v, want reason %q", id, s, reason)
		}
	}

	// No lookup leaves every score as ranked.
	scores = Rank(cfg, snaps, ids, opus, now)
	before := slices.Clone(scores)
	ApplyCeilings(scores, snaps, opus, testNow, nil)
	if !slices.EqualFunc(scores, before, func(a, b model.Score) bool { return a.AuthID == b.AuthID && a.Reason == b.Reason }) {
		t.Errorf("a nil lookup changed the scores: %v", rankedIDs(scores))
	}
}

// A paused seat is ineligible with ReasonPaused whatever it scored, a full
// one included, and ranks behind every eligible seat.
func TestApplyPauses(t *testing.T) {
	now := testNow
	cfg := model.Defaults().Pace
	snaps := snapshots(
		seat("winner", now, weekly(now, 0.9, 0.95)),
		seat("open", now, weekly(now, 0.5, 0.2)),
		seat("spent", now, weekly(now, 0.5, 1)),
	)
	ids := []string{"winner", "open", "spent"}
	scores := Rank(cfg, snaps, ids, opus, now)
	ApplyPauses(scores, func(id string) bool { return id != "open" })
	for id, reason := range map[string]string{"winner": model.ReasonPaused, "open": model.ReasonEligible, "spent": model.ReasonPaused} {
		if s := scoreOf(t, scores, id); s.Reason != reason || s.Eligible != (reason == model.ReasonEligible) {
			t.Errorf("%s: score %+v, want reason %q", id, s, reason)
		}
	}
	if scores[0].AuthID != "open" {
		t.Errorf("ranked %v, want the open seat first", rankedIDs(scores))
	}

	before := slices.Clone(scores)
	ApplyPauses(scores, nil)
	if !slices.EqualFunc(scores, before, func(a, b model.Score) bool { return a.AuthID == b.AuthID && a.Reason == b.Reason }) {
		t.Errorf("a nil lookup changed the scores: %v", rankedIDs(scores))
	}
}

// A boosted seat ranks ahead of every other eligible seat, a SessionOnly one
// and a seat further behind its plan included, and never ahead of an eligible
// seat while it is ineligible itself.
func TestApplyBoostsRanksAnEligibleBoostedSeatFirst(t *testing.T) {
	now := testNow
	cfg := model.Defaults().Pace
	snaps := snapshots(
		seat("a-behind", now, weekly(now, 0.9, 0.1)),
		seat("b-session-only", now, paced(model.WindowSession, "", now, 0.5, 0.1)),
		seat("c-boosted", now, weekly(now, 0.2, 0.8)),
		seat("d-boosted-full", now, weekly(now, 0.5, 1)),
	)
	ranked := Rank(cfg, snaps, []string{"a-behind", "b-session-only", "c-boosted", "d-boosted-full"}, opus, now)
	ApplyBoosts(ranked, func(id string) bool { return strings.Contains(id, "boosted") })
	if got, want := rankedIDs(ranked), []string{"c-boosted", "b-session-only", "a-behind", "d-boosted-full"}; !slices.Equal(got, want) {
		t.Fatalf("ranked %v, want %v", got, want)
	}
	if !ranked[0].Boosted || ranked[1].Boosted || !ranked[3].Boosted {
		t.Fatalf("Boosted marks = %v %v %v %v", ranked[0].Boosted, ranked[1].Boosted, ranked[2].Boosted, ranked[3].Boosted)
	}
}

// TestSessionLineOnlyTakesLeadAway holds the 5-hour window to one direction: a
// point over the line costs a point of lead at weight 1, and use under it earns
// nothing.
func TestSessionLineOnlyTakesLeadAway(t *testing.T) {
	now := testNow
	cfg := model.Defaults().Pace
	bare := ScoreAuth(cfg, seat("seat", now, weekly(now, 0.5, 0.2)), opus, now)
	cfg.SessionWeight = 1

	for _, tc := range []struct {
		name          string
		elapsed, used float64
		wantLoss      float64
	}{
		{"just opened, at the line", 0, 0.10, 0},
		{"just opened, over it", 0, 0.25, 0.15},
		{"an hour in, under it", 0.2, 0.20, 0},
		{"an hour in, 19 points over", 0.2, 0.45, 0.19},
		{"about to reset, at the line", 1, 0.90, 0},
		{"idle", 0.5, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ScoreAuth(cfg, seat("seat", now, weekly(now, 0.5, 0.2), paced(model.WindowSession, "", now, tc.elapsed, tc.used)), opus, now)
			if loss := got.Cost - bare.Cost; math.Abs(loss-tc.wantLoss) > tolerance {
				t.Fatalf("lead lost = %v, want %v", loss, tc.wantLoss)
			}
			if over := OverSessionLine(got); math.Abs(over-tc.wantLoss) > tolerance {
				t.Fatalf("OverSessionLine = %v at a loss of %v", over, tc.wantLoss)
			}
		})
	}

	t.Run("weight 0 ignores it", func(t *testing.T) {
		off := cfg
		off.SessionWeight = 0
		got := ScoreAuth(off, seat("seat", now, weekly(now, 0.5, 0.2), paced(model.WindowSession, "", now, 0.2, 0.95)), opus, now)
		if got.Cost != bare.Cost || OverSessionLine(got) != 0 {
			t.Fatalf("cost = %v over = %v, want the weekly cost %v alone", got.Cost, OverSessionLine(got), bare.Cost)
		}
	})
	t.Run("no weekly cap keeps the curve", func(t *testing.T) {
		got := ScoreAuth(cfg, seat("seat", now, paced(model.WindowSession, "", now, 0.5, 0.2)), opus, now)
		if want := -0.35; !got.SessionOnly || math.Abs(got.Cost-want) > tolerance || OverSessionLine(got) != 0 {
			t.Fatalf("score = %+v, want session-only at cost %v", got, want)
		}
	})
}

// TestSessionLineKeepsALastDaySeatFirst runs a plan that jumps at day 6: a
// seat a day from its reset with 10% left goes ahead of a day-4 seat with
// nothing used, however far its 5-hour use runs over the line, short of full.
func TestSessionLineKeepsALastDaySeatFirst(t *testing.T) {
	now := testNow
	cfg := model.Defaults()
	cfg.Pace.Shape = model.ShapePoints
	cfg.Pace.Points = []string{"0:0", "5.9:100 via 2.95:0", "6:200 step", "7:400 straight"}
	cfg.Pace.SessionWeight = 1
	if warnings := cfg.Normalize(); len(warnings) > 0 {
		t.Fatal(warnings)
	}
	for _, used := range []float64{0, 0.42, 0.85, 0.99} {
		snaps := map[string]model.AuthSnapshot{
			"a-day4": seat("a-day4", now, weekly(now, 4./7, 0), paced(model.WindowSession, "", now, 0.4, 0)),
			"b-day6": seat("b-day6", now, weekly(now, 6.01/7, 0.90), paced(model.WindowSession, "", now, 0.4, used)),
		}
		ranked := Rank(cfg.Pace, snaps, []string{"a-day4", "b-day6"}, opus, now)
		if best, _ := Best(ranked); best.AuthID != "b-day6" {
			t.Errorf("at %v of its 5 hours: %s first, want b-day6 (costs %v, %v)", used, best.AuthID, ranked[0].Cost, ranked[1].Cost)
		}
	}
}
