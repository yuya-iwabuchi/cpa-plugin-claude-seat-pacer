package model

import (
	"math"
	"testing"
	"time"
)

// TestScopedWindowOfAnUnknownFamilyBearsOnNoFamilylessModel covers a scoped cap
// the endpoint names for a family this build does not know: its scope maps to
// no family, as a model with no family does, and the two must not match.
func TestScopedWindowOfAnUnknownFamilyBearsOnNoFamilylessModel(t *testing.T) {
	w := Window{Kind: WindowWeeklyScoped, Scope: "Claude Nova 1"}
	if FamilyOf(w.Scope) != "" {
		t.Fatalf("FamilyOf(%q) = %q, want no known family", w.Scope, FamilyOf(w.Scope))
	}
	if w.BearsOn("") {
		t.Error("a scoped cap of an unknown family bears on a model with no family")
	}
}

func TestRiseCountsEachCycleFromItsLevelAtSince(t *testing.T) {
	midnight := time.Date(2026, 10, 18, 0, 0, 0, 0, time.UTC)
	at := func(h float64, u float64) Sample {
		return Sample{At: midnight.Add(time.Duration(h * float64(time.Hour))), Utilization: u}
	}
	// A cycle that resets at 06:00 and one that began then: 0.30 at midnight
	// rising to 0.42, then 0.05 rising to 0.20 after the reset.
	h := WindowHistory{Kind: WindowWeekly, Cycles: []Cycle{
		{ResetsAt: midnight.Add(6 * time.Hour), Samples: []Sample{at(-30, 0.1), at(-1, 0.30), at(3, 0.35), at(5.9, 0.42)}},
		{ResetsAt: midnight.Add(6*time.Hour + WeeklyDuration), Samples: []Sample{at(6.5, 0.05), at(9, math.NaN()), at(10, -math.MaxFloat64), at(12, 0.20)}},
	}}
	if got := h.Rise(midnight); math.Abs(got-0.32) > 1e-9 {
		t.Errorf("rise since midnight = %v, want 0.12 before the reset and 0.20 after", got)
	}
	if got := h.Rise(midnight.Add(13 * time.Hour)); got != 0 {
		t.Errorf("rise since after the newest sample = %v, want 0", got)
	}
	// A cycle with no sample by since counts from its first.
	late := WindowHistory{Cycles: []Cycle{{ResetsAt: midnight.Add(48 * time.Hour), Samples: []Sample{at(4, 0.5), at(8, 0.6)}}}}
	if got := late.Rise(midnight); math.Abs(got-0.1) > 1e-9 {
		t.Errorf("rise of a cycle first seen after since = %v, want 0.1", got)
	}
}

func TestCeilingReachedSkipsAWindowPastItsReset(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	c := Ceiling{Levels: levelsAt(map[string]float64{"seven_day": 0.9})}
	held := Window{Kind: WindowWeekly, Utilization: 0.95, ResetsAt: now.Add(time.Hour)}
	rolled := Window{Kind: WindowWeekly, Utilization: 0.95, ResetsAt: now.Add(-time.Minute)}
	undated := Window{Kind: WindowWeekly, Utilization: 0.95}
	for _, tc := range []struct {
		name string
		w    Window
		want bool
	}{{"open", held, true}, {"past its reset", rolled, false}, {"no reset named", undated, true}} {
		if got := c.Reached([]Window{tc.w}, "", now); got != tc.want {
			t.Errorf("%s: Reached = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCeilingKey(t *testing.T) {
	for _, tc := range []struct {
		w    Window
		want string
	}{
		{Window{Kind: WindowSession}, "five_hour"},
		{Window{Kind: WindowWeekly}, "seven_day"},
		{Window{Kind: WindowWeeklyScoped, Scope: FamilyFable}, "weekly_scoped:Fable"},
		{Window{Kind: WindowWeeklyScoped, Scope: "Claude Opus 4.5"}, "weekly_scoped:Opus"},
		{Window{Kind: WindowWeeklyScoped, Scope: "Mythos"}, ""},
		{Window{Kind: WindowWeeklyScoped}, ""},
		{Window{Kind: "monthly"}, ""},
	} {
		if got := CeilingKey(tc.w); got != tc.want {
			t.Errorf("CeilingKey(%s %q) = %q, want %q", tc.w.Kind, tc.w.Scope, got, tc.want)
		}
	}
}

func TestValidCeilingKey(t *testing.T) {
	for _, key := range []string{"five_hour", "seven_day", "weekly_scoped:Opus", "weekly_scoped:Sonnet", "weekly_scoped:Fable", "weekly_scoped:Haiku"} {
		if !ValidCeilingKey(key) {
			t.Errorf("ValidCeilingKey(%q) = false, want true", key)
		}
	}
	for _, key := range []string{"", "weekly_scoped", "weekly_scoped:", "weekly_scoped:fable", "weekly_scoped:Mythos", "weekly_scoped:Fable ", "seven_day_opus", "Five_Hour", "five_hour:Fable"} {
		if ValidCeilingKey(key) {
			t.Errorf("ValidCeilingKey(%q) = true, want false", key)
		}
	}
}

// A boost on no family covers every request, one with no family among them,
// and a boost on one family covers that family's requests alone. Ending a
// boost keeps its family.
func TestBoostCovers(t *testing.T) {
	all, fable := Boost{}, Boost{Family: FamilyFable}
	for _, family := range []string{"", FamilyOpus, FamilyFable} {
		if !all.Covers(family) {
			t.Errorf("an all-models boost does not cover %q", family)
		}
	}
	if !fable.Covers(FamilyFable) {
		t.Error("a Fable boost does not cover Fable")
	}
	for _, family := range []string{"", FamilyOpus, FamilySonnet, "fable"} {
		if fable.Covers(family) {
			t.Errorf("a Fable boost covers %q", family)
		}
	}
	if got := fable.Ended(time.Unix(1, 0), BoostEndCleared); got.Family != FamilyFable {
		t.Errorf("ended Fable boost = %+v, want its family kept", got)
	}
}

// A level holds only through its own window, and a family's level only for
// that family.
func TestCeilingReachedReadsEachWindowsOwnLevel(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	resets := now.Add(time.Hour)
	windows := []Window{
		{Kind: WindowSession, Utilization: 0.5, ResetsAt: resets},
		{Kind: WindowWeekly, Utilization: 0.7, ResetsAt: resets},
		{Kind: WindowWeeklyScoped, Scope: FamilyFable, Utilization: 0.95, ResetsAt: resets},
	}
	for _, tc := range []struct {
		name   string
		levels map[string]float64
		family string
		want   bool
	}{
		{"no levels", nil, FamilyFable, false},
		{"5-hour under its level although another window is past it", map[string]float64{"five_hour": 0.6}, FamilyFable, false},
		{"5-hour at its level", map[string]float64{"five_hour": 0.5}, FamilyOpus, true},
		{"weekly past its level", map[string]float64{"five_hour": 0.9, "seven_day": 0.7}, FamilyOpus, true},
		{"Fable level for Fable", map[string]float64{"weekly_scoped:Fable": 0.9}, FamilyFable, true},
		{"Fable level for Opus", map[string]float64{"weekly_scoped:Fable": 0.9}, FamilyOpus, false},
		{"Fable level for no family", map[string]float64{"weekly_scoped:Fable": 0.9}, "", false},
		{"Opus level for Fable", map[string]float64{"weekly_scoped:Opus": 0.1}, FamilyFable, false},
	} {
		if got := (Ceiling{Levels: levelsAt(tc.levels)}).Reached(windows, tc.family, now); got != tc.want {
			t.Errorf("%s: Reached = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// levelsAt is the levels that last until cleared at each fraction in m.
func levelsAt(m map[string]float64) map[string]CeilingLevel {
	out := make(map[string]CeilingLevel, len(m))
	for key, level := range m {
		out[key] = CeilingLevel{Level: level}
	}
	return out
}

// WithLevel and WithoutLevel leave the ceiling they start from as it was.
func TestCeilingLevelChangesCopyTheLevels(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	base := Ceiling{AuthID: "a"}.WithLevel("seven_day", CeilingLevel{Level: 0.8}, now)
	set := base.WithLevel("five_hour", CeilingLevel{Level: 0.6}, now.Add(time.Minute))
	cleared, ok := set.WithoutLevel("seven_day", now.Add(2*time.Minute))
	if !ok || len(cleared.Levels) != 1 || cleared.Levels["five_hour"].Level != 0.6 || !cleared.SetAt.Equal(now.Add(2*time.Minute)) {
		t.Errorf("cleared = %+v, %v", cleared, ok)
	}
	if len(base.Levels) != 1 || base.Levels["seven_day"].Level != 0.8 || len(set.Levels) != 2 {
		t.Errorf("base %v and set %v changed under a later change", base.Levels, set.Levels)
	}
	if same, ok := cleared.WithoutLevel("seven_day", now.Add(time.Hour)); ok || !same.SetAt.Equal(cleared.SetAt) {
		t.Errorf("clearing a window with no level = %+v, %v; want it unchanged", same, ok)
	}
}

// Each level ends at its own Until: an ended level holds nothing, drops out
// of At and of the next change, and the ceiling ends with its last level.
func TestCeilingLevelsEndOneByOne(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	c := Ceiling{AuthID: "a", Levels: map[string]CeilingLevel{
		"five_hour": {Level: 0.5, Span: BoostHour, Until: now.Add(time.Hour)},
		"seven_day": {Level: 0.5, Span: BoostFourHours, Until: now.Add(4 * time.Hour)},
	}}
	windows := []Window{{Kind: WindowSession, Utilization: 0.6}}
	if !c.Reached(windows, FamilyOpus, now) || c.Reached(windows, FamilyOpus, now.Add(time.Hour)) {
		t.Error("the 5-hour level should hold within its hour and not at its end")
	}
	later, ok := c.At(now.Add(2 * time.Hour))
	if !ok || len(later.Levels) != 1 || later.Levels["seven_day"].Level != 0.5 || len(c.Levels) != 2 {
		t.Errorf("At two hours on = %+v, %v; want the weekly level alone, the original untouched", later, ok)
	}
	if set := c.WithLevel("weekly_scoped:Fable", CeilingLevel{Level: 0.9}, now.Add(2*time.Hour)); len(set.Levels) != 2 {
		t.Errorf("WithLevel after the 5-hour level ended = %v, want the ended level dropped", set.Levels)
	}
	if _, ok := c.WithoutLevel("five_hour", now.Add(2*time.Hour)); ok {
		t.Error("clearing an ended level reported a level to clear")
	}
	if _, ok := c.At(now.Add(4 * time.Hour)); ok {
		t.Error("the ceiling should end with its last level")
	}
}

// A level ends at an expected end within CeilingEndTolerance either way, and
// a level with no end only at none.
func TestCeilingLevelEndsAt(t *testing.T) {
	end := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	timed := CeilingLevel{Level: 0.9, Until: end}
	for _, tc := range []struct {
		name string
		l    CeilingLevel
		want time.Time
		ok   bool
	}{
		{"exact", timed, end, true},
		{"59s early", timed, end.Add(59 * time.Second), true},
		{"59s late", timed, end.Add(-59 * time.Second), true},
		{"61s early", timed, end.Add(61 * time.Second), false},
		{"61s late", timed, end.Add(-61 * time.Second), false},
		{"timed against none", timed, time.Time{}, false},
		{"none against an end", CeilingLevel{Level: 0.9}, end, false},
		{"none against none", CeilingLevel{Level: 0.9}, time.Time{}, true},
	} {
		if got := tc.l.EndsAt(tc.want); got != tc.ok {
			t.Errorf("%s: EndsAt = %v, want %v", tc.name, got, tc.ok)
		}
	}
}
