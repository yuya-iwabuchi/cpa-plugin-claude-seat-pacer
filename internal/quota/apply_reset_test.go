package quota

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

const resetGrant = "full-reset-2611"

// refusedSeat is a store whose auth-1 is refused on its spent 7-day window at
// testNow and holds two limit resets.
func refusedSeat(t *testing.T) *Store {
	t.Helper()
	s := NewStore()
	snap := endpointSnapshot("auth-1", testNow.Add(-time.Minute),
		model.Window{Kind: model.WindowSession, Utilization: 0.4, ResetsAt: at(21, 0), Duration: model.SessionDuration},
		model.Window{Kind: model.WindowWeekly, Utilization: 0.99, ResetsAt: day(10, 14), Duration: model.WeeklyDuration, Severity: model.SeverityCritical})
	snap.Resets = &model.ResetGrants{Grants: []model.ResetGrant{{ID: "other", Left: 1, UsableNow: true}, {ID: resetGrant, Left: 2, UsableNow: true}}}
	s.Put(snap)
	refuse(s, "auth-1", weeklyRefusal(day(10, 14)), testNow, testNow)
	return s
}

func weeklyClaim(left *int) model.ResetClaim {
	return model.ResetClaim{Result: model.ClaimReset, ResetsLeft: left, Cleared: []model.WindowRef{{Kind: model.WindowWeekly}}}
}

func TestApplyResetEmptiesTheWindowsTheClaimCleared(t *testing.T) {
	s := refusedSeat(t)
	before, _ := s.Get("auth-1")
	used := testNow.Add(time.Minute)
	if !s.ApplyReset("auth-1", resetGrant, weeklyClaim(nil), used) {
		t.Fatal("ApplyReset emptied nothing")
	}

	snap, _ := s.Get("auth-1")
	if w, _ := snap.Window(model.WindowWeekly, ""); w.Utilization != 0 || w.Blocking() || w.Severity != model.SeverityNormal || !w.ResetsAt.Equal(day(10, 14)) {
		t.Errorf("7-day window = %+v, want it empty under the same reset", w)
	}
	if w, _ := snap.Window(model.WindowSession, ""); w.Utilization != 0.4 {
		t.Errorf("5-hour window = %+v, want it as it was", w)
	}
	if !snap.ObservedAt.Equal(used) {
		t.Errorf("observed at %v, want the claim's %v", snap.ObservedAt, used)
	}
	if g := snap.Resets.Grants; g[0].Left != 1 || g[1].Left != 1 || !g[1].UsableNow {
		t.Errorf("grants = %+v, want one reset fewer on %s alone", g, resetGrant)
	}
	if g := before.Resets.Grants[1]; g.Left != 2 {
		t.Errorf("a snapshot read before the claim now has %d resets left, want its own 2", g.Left)
	}

	weekly := windowKey{kind: model.WindowWeekly}
	if got, want := locksOf(s, "auth-1")[weekly], ended(testNow, used, model.LockEndCleared, day(10, 14)); len(got) != 1 || got[0] != want {
		t.Errorf("refusal spans = %+v, want %+v", got, want)
	}
	if at, ok := s.ResetSince("auth-1", "seven_day", testNow); !ok || !at.Equal(used) {
		t.Errorf("ResetSince = %v, %v; want the claim's %v", at, ok, used)
	}

	none := 0
	s.ApplyReset("auth-1", resetGrant, weeklyClaim(&none), used.Add(time.Minute))
	if snap, _ = s.Get("auth-1"); snap.Resets.Grants[1].Left != 0 || snap.Resets.Grants[1].UsableNow {
		t.Errorf("grant = %+v, want the answer's 0 left and none usable", snap.Resets.Grants[1])
	}
}

// A request sent before the reset can be refused after it. That refusal is of
// the window before it was emptied, while a later request's is not.
func TestARefusalFromBeforeAReset(t *testing.T) {
	used, reset := testNow.Add(time.Minute), day(10, 14)
	weekly := windowKey{kind: model.WindowWeekly}

	s := refusedSeat(t)
	s.ApplyReset("auth-1", resetGrant, weeklyClaim(nil), used)
	refuse(s, "auth-1", weeklyRefusal(reset), used.Add(-time.Second), used.Add(2*time.Second))
	if got := locksOf(s, "auth-1")[weekly]; len(got) != 1 || got[0] != ended(testNow, used, model.LockEndCleared, reset) {
		t.Errorf("spans after an older request's refusal = %+v, want the cleared one alone", got)
	}
	refuse(s, "auth-1", weeklyRefusal(reset), used.Add(3*time.Second), used.Add(4*time.Second))
	if got := locksOf(s, "auth-1")[weekly]; len(got) != 2 || got[1].End != "" {
		t.Errorf("spans after a newer request's refusal = %+v, want a second, ongoing one", got)
	}

	// With no span before the reset, the older request's refusal leaves one,
	// which is what explains the cooldown the host set for it.
	s = NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, model.Window{Kind: model.WindowWeekly, Utilization: 1, ResetsAt: reset, Duration: model.WeeklyDuration}))
	s.ApplyReset("auth-1", resetGrant, weeklyClaim(nil), used)
	refuse(s, "auth-1", weeklyRefusal(reset), used.Add(-time.Second), used.Add(2*time.Second))
	if got := locksOf(s, "auth-1")[weekly]; len(got) != 1 || got[0] != ended(used.Add(-time.Second), used, model.LockEndCleared, reset) {
		t.Errorf("spans = %+v, want one the reset ended", got)
	}
}

// A refusal in the same second as the reset still ends with it.
func TestAResetEndsARefusalOfTheSameSecond(t *testing.T) {
	s := refusedSeat(t)
	s.ApplyReset("auth-1", resetGrant, weeklyClaim(nil), testNow.Add(400*time.Millisecond))
	got := locksOf(s, "auth-1")[windowKey{kind: model.WindowWeekly}]
	if len(got) != 1 || got[0] != ended(testNow, testNow.Add(time.Second), model.LockEndCleared, day(10, 14)) {
		t.Errorf("spans = %+v, want the refusal cleared a second after it began", got)
	}
}

// A usage read that trails the reset reaches the snapshot, which the next read
// corrects, but not the history, where it would draw a climb no request made.
func TestATrailingReadLeavesNoClimbInTheHistory(t *testing.T) {
	used := testNow.Add(time.Minute)
	read := func(s *Store, after time.Duration, level float64) {
		s.Put(endpointSnapshot("auth-1", used.Add(after), model.Window{Kind: model.WindowWeekly, Utilization: level, ResetsAt: day(10, 14), Duration: model.WeeklyDuration}))
	}
	s := refusedSeat(t)
	s.ApplyReset("auth-1", resetGrant, weeklyClaim(nil), used)
	read(s, 5*time.Second, 1)
	read(s, 20*time.Second, 0)
	read(s, 3*time.Minute, 0.01)
	h := historyOf(t, s, "auth-1", model.WindowWeekly)
	if len(h.Cycles) != 2 || h.Cycles[1].Samples[len(h.Cycles[1].Samples)-1].Utilization != 0.01 {
		t.Errorf("cycles = %+v, want one after the reset, up to 0.01", h.Cycles)
	}
	for _, x := range h.Cycles[1].Samples {
		if x.Utilization > 0.01 {
			t.Errorf("the cycle after the reset holds the trailing read: %+v", h.Cycles[1].Samples)
		}
	}

	// A reading still at the old level later on is the window's own.
	s = refusedSeat(t)
	s.ApplyReset("auth-1", resetGrant, weeklyClaim(nil), used)
	read(s, 2*time.Minute, 1)
	h = historyOf(t, s, "auth-1", model.WindowWeekly)
	if last := h.Cycles[len(h.Cycles)-1].Samples; last[len(last)-1].Utilization != 1 {
		t.Errorf("samples = %+v, want the full reading two minutes on", last)
	}
}

func TestTheNextUsageReadOverrulesAnAppliedReset(t *testing.T) {
	used := testNow.Add(time.Minute)
	full := model.Window{Kind: model.WindowWeekly, Utilization: 1, ResetsAt: day(10, 14), Duration: model.WeeklyDuration}
	for _, tc := range []struct {
		name string
		read time.Time
		want float64
	}{
		{"a read taken before the claim", used.Add(-time.Second), 0},
		{"a read taken after it", used.Add(20 * time.Second), 1},
	} {
		s := refusedSeat(t)
		s.ApplyReset("auth-1", resetGrant, weeklyClaim(nil), used)
		s.Put(endpointSnapshot("auth-1", tc.read, full))
		snap, _ := s.Get("auth-1")
		if w, _ := snap.Window(model.WindowWeekly, ""); w.Utilization != tc.want {
			t.Errorf("%s: 7-day window at %v, want %v", tc.name, w.Utilization, tc.want)
		}
	}
}

// ApplyReset leaves alone what it cannot place: a seat the store does not
// hold, a window the seat does not report, and one seen since the claim.
func TestApplyResetLeavesOtherReadingsAlone(t *testing.T) {
	s := refusedSeat(t)
	version := s.HistoryVersion()
	fable := model.ResetClaim{Result: model.ClaimReset, Cleared: []model.WindowRef{{Kind: model.WindowWeeklyScoped, Scope: model.FamilyFable}}}
	if s.ApplyReset("auth-2", resetGrant, weeklyClaim(nil), testNow.Add(time.Minute)) ||
		s.ApplyReset("auth-1", resetGrant, fable, testNow.Add(time.Minute)) ||
		s.ApplyReset("auth-1", resetGrant, weeklyClaim(nil), testNow.Add(-time.Second)) {
		t.Error("ApplyReset reports it emptied a window")
	}
	if got := s.HistoryVersion(); got != version {
		t.Errorf("history version went from %d to %d, want no change", version, got)
	}
	if snap, _ := s.Get("auth-1"); snap.Resets.Grants[1].Left != 2 {
		t.Errorf("grant = %+v, want its 2 resets", snap.Resets.Grants[1])
	}
}

// A reset in the same second as the last reading keeps its own cycle and its
// span's end across a restart.
func TestAnAppliedResetSurvivesARestart(t *testing.T) {
	s := refusedSeat(t)
	s.ApplyReset("auth-1", resetGrant, weeklyClaim(nil), testNow.Add(500*time.Millisecond))
	want := historyOf(t, s, "auth-1", model.WindowWeekly)
	if n := len(want.Cycles); n != 2 || want.Cycles[1].Samples[0].Utilization != 0 {
		t.Fatalf("cycles = %+v, want the reset to open a second, empty one", want.Cycles)
	}

	file, err := json.Marshal(s.ExportHistory(testNow))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string][]model.WindowHistory
	if err := json.Unmarshal(file, &saved); err != nil {
		t.Fatal(err)
	}
	r := NewStore()
	r.ImportHistory(saved, testNow)
	r.Put(endpointSnapshot("auth-1", testNow.Add(time.Minute), model.Window{Kind: model.WindowWeekly, ResetsAt: day(10, 14), Duration: model.WeeklyDuration}))
	if got := historyOf(t, r, "auth-1", model.WindowWeekly); len(got.Cycles) != 2 {
		t.Errorf("cycles after a restart = %+v, want both", got.Cycles)
	}
}
