package runtime

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// everyCeilingKey is every window key a level can be set on.
var everyCeilingKey = []string{"five_hour", "seven_day", "weekly_scoped:Opus", "weekly_scoped:Sonnet", "weekly_scoped:Fable", "weekly_scoped:Haiku"}

// ceil sets level on every window of a test seat's ceiling.
func (tp *testPlugin) ceil(t *testing.T, authID string, level float64) {
	t.Helper()
	for _, key := range everyCeilingKey {
		tp.ceilWindow(t, authID, key, level)
	}
}

// ceilWindow sets level on one window of a test seat's ceiling.
func (tp *testPlugin) ceilWindow(t *testing.T, authID, key string, level float64) {
	t.Helper()
	if _, err := tp.SetCeiling(authID, key, level, "", nil, testNow); err != nil {
		t.Fatal(err)
	}
}

// didClear is a clear's report of whether it cleared a setting, for a clear
// that names no expected end and so cannot be refused.
func didClear(ok bool, err error) bool {
	if err != nil {
		panic(err)
	}
	return ok
}

// clearEvery clears every window's level on a test seat's ceiling.
func (tp *testPlugin) clearEvery(authID string) {
	for _, key := range everyCeilingKey {
		tp.ClearCeiling(authID, key, nil, testNow)
	}
}

// levelFracs is a ceiling's levels as fractions by window key.
func levelFracs(m map[string]model.CeilingLevel) map[string]float64 {
	out := make(map[string]float64, len(m))
	for key, l := range m {
		out[key] = l.Level
	}
	return out
}

// levels is a ceiling's levels with value on every window.
func levels(value float64) map[string]float64 {
	out := make(map[string]float64, len(everyCeilingKey))
	for _, key := range everyCeilingKey {
		out[key] = value
	}
	return out
}

// A level holds a seat only through its own window: a seat whose all-models
// weekly window is under the level set on it stays open although its Fable
// window, which has no level, reads past it.
func TestALevelHoldsOnlyItsOwnWindow(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	// seat-b's Fable window reads 0.67 and its all-models weekly one 0.54.
	tp.ceilWindow(t, "seat-b", "seven_day", 0.6)
	tp.ceilWindow(t, "seat-b", "five_hour", 0.6)

	if resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b")); resp.AuthID != "seat-b" {
		t.Fatalf("response = %+v, want the pace winner seat-b: no window with a level has reached it", resp)
	}
	if d := tp.lastDecision(t); strings.Contains(d.Note, "ceiling") {
		t.Errorf("decision note %q names a ceiling that does not hold", d.Note)
	}

	tp.ceilWindow(t, "seat-b", "seven_day", 0.5)
	if resp := tp.pick(t, pickRequest(fableModel, "k2", "seat-a", "seat-b")); resp.AuthID != "seat-a" {
		t.Errorf("response = %+v, want seat-a once seat-b's weekly window is past its level", resp)
	}
}

// A level on a family's weekly window holds the seat for that family's
// models alone.
func TestAScopedLevelHoldsOnlyItsFamily(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.ceilWindow(t, "seat-b", "weekly_scoped:Fable", 0.6)

	if resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b")); resp.AuthID != "seat-a" {
		t.Errorf("fable response = %+v, want seat-a: seat-b's Fable window is past its level", resp)
	}
	if resp := tp.pick(t, pickRequest("claude-opus-5", "k-opus", "seat-a", "seat-b")); resp.AuthID != "seat-b" {
		t.Errorf("opus response = %+v, want seat-b: no level bears on Opus", resp)
	}

	other := newTestPlugin(t, testConfigYAML)
	other.seats(t)
	other.ceilWindow(t, "seat-b", "weekly_scoped:Opus", 0.1)
	if resp := other.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b")); resp.AuthID != "seat-b" {
		t.Errorf("fable response = %+v, want seat-b: an Opus level does not bear on Fable", resp)
	}
}

// A seat at its ceiling takes no new conversation, the pace winner included,
// and the decision says a seat was passed over. A ceiling reached only on
// another family's scoped window leaves the seat open.
func TestColdPickSkipsASeatAtItsCeiling(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	// seat-b's Fable window reads 0.67 and its all-models weekly one 0.54.
	tp.ceil(t, "seat-b", 0.6)

	resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b"))
	if !resp.Handled || resp.AuthID != "seat-a" {
		t.Fatalf("response = %+v, want seat-a: the pace winner seat-b is at its ceiling", resp)
	}
	d := tp.lastDecision(t)
	if !strings.Contains(d.Note, "1 seat at its ceiling excluded") {
		t.Errorf("decision note %q, want it to name the seat at its ceiling", d.Note)
	}
	if s := scoreIn(d.Scores, "seat-b"); s.Eligible || s.Reason != model.ReasonCeiling {
		t.Errorf("seat-b scored %+v, want %s", s, model.ReasonCeiling)
	}

	if resp := tp.pick(t, pickRequest("claude-opus-5", "k-opus", "seat-a", "seat-b")); resp.AuthID != "seat-b" {
		t.Errorf("opus response = %+v, want seat-b: no window bearing on Opus has reached 60%%", resp)
	}
	if d := tp.lastDecision(t); strings.Contains(d.Note, "ceiling") {
		t.Errorf("opus decision note %q names a ceiling that does not hold", d.Note)
	}
}

// A binding on a seat at its ceiling moves, whatever the cache miss costs.
func TestABindingAtItsCeilingFailsOver(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.bindings.Bind("claude", fableModel, "k", "seat-b", testNow)
	tp.ceil(t, "seat-b", 0.6)

	resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b"))
	if resp.AuthID != "seat-a" {
		t.Fatalf("response = %+v, want the conversation moved to seat-a", resp)
	}
	d := tp.lastDecision(t)
	if d.Kind != model.DecisionFailover || d.PreviousAuthID != "seat-b" || !strings.Contains(d.Note, "at the ceiling you set") {
		t.Errorf("decision = %+v, want a failover away from seat-b naming its ceiling", d)
	}
	if b, _ := tp.bindings.Lookup("claude", fableModel, "k", testNow); b.AuthID != "seat-a" {
		t.Errorf("binding = %+v, want seat-a", b)
	}
}

// A binding the provider reports full is kept, but not once the seat is also
// at its ceiling: the ceiling has no keep-it exception.
func TestASpentBindingAtItsCeilingMoves(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	spent := seatA(t)
	spent.Windows[2].Utilization = 1.02
	tp.quota.Put(spent)
	tp.quota.Put(seatB(t))
	tp.bindings.Bind("claude", fableModel, "k", "seat-a", testNow)
	tp.ceil(t, "seat-a", 0.9)

	if resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b")); resp.AuthID != "seat-b" {
		t.Fatalf("response = %+v, want the conversation moved off the capped seat-a", resp)
	}
}

// A refused binding stays put when the only other seat is at its ceiling,
// since that seat is no home either.
func TestARefusedBindingDoesNotMoveToASeatAtItsCeiling(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	refused := seatA(t)
	refused.Windows[2].Status = model.StatusRejected
	tp.quota.Put(refused)
	tp.quota.Put(seatB(t))
	tp.bindings.Bind("claude", fableModel, "k", "seat-a", testNow)
	tp.ceil(t, "seat-b", 0.6)

	resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b"))
	if resp.AuthID != "seat-a" {
		t.Fatalf("response = %+v, want the binding kept on seat-a", resp)
	}
	if d := tp.lastDecision(t); d.Kind != model.DecisionAffinityHit || !strings.Contains(d.Note, "no other seat") {
		t.Errorf("decision = %+v, want the binding kept for want of another seat", d)
	}
}

// A subagent does not follow its parent onto a seat at its ceiling.
func TestSubagentDoesNotFollowAParentAtItsCeiling(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	// The parent lives on seat-b, the pace winner, which is at its ceiling.
	tp.bindings.Bind("claude", fableModel, "parent", "seat-b", testNow)
	tp.ceil(t, "seat-b", 0.6)

	resp := tp.pick(t, subagentRequest("child", "parent", "seat-a", "seat-b"))
	if resp.AuthID != "seat-a" {
		t.Fatalf("response = %+v, want the child kept off its parent's capped seat-b", resp)
	}
	if d := tp.lastDecision(t); strings.Contains(d.Note, "parent") {
		t.Errorf("decision = %+v, want a cold pick rather than following the parent", d)
	}
}

// With no seat eligible, the fewest-conversations fallback chooses among the
// seats below their ceiling, a refused one included, and never the seat at
// its ceiling.
func TestFallbackSkipsASeatAtItsCeiling(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	refused := seatA(t)
	refused.Windows[2].Status = model.StatusRejected
	tp.quota.Put(refused)
	tp.quota.Put(seatB(t))
	tp.bindings.Bind("claude", fableModel, "other", "seat-a", testNow)
	tp.ceil(t, "seat-b", 0.6)

	resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b"))
	if resp.AuthID != "seat-a" {
		t.Fatalf("response = %+v, want the refused seat-a over the capped seat-b", resp)
	}
	d := tp.lastDecision(t)
	if d.Kind != model.DecisionColdPick || !strings.Contains(d.Note, "fewest conversations") || !strings.Contains(d.Note, "at its ceiling excluded") {
		t.Errorf("decision = %+v", d)
	}
}

// With every candidate at its ceiling the pick declines and names them all,
// so the host passes over them rather than choosing one itself. A binding, a
// pinned request and a keyless request all end the same way.
func TestEveryCandidateAtItsCeilingDeclinesWithThemExcluded(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.ceil(t, "seat-a", 0.1)
	tp.ceil(t, "seat-b", 0.6)
	// seat-a's readings are all under 10%; its 5-hour window is what reaches
	// the ceiling.
	a := seatA(t)
	a.Windows[0].Utilization = 0.1
	tp.quota.Put(a)
	tp.bindings.Bind("claude", fableModel, "bound", "seat-b", testNow)

	pinned := pickRequest(fableModel, "pinned", "seat-a")
	pinned.Options.Metadata[MetadataPinnedAuthID] = "seat-a"
	for _, tc := range []struct {
		name string
		req  SchedulerPickRequest
		want []string
	}{
		{"new conversation", pickRequest(fableModel, "k", "seat-b", "seat-a"), []string{"seat-b", "seat-a"}},
		{"bound conversation", pickRequest(fableModel, "bound", "seat-a", "seat-b"), []string{"seat-a", "seat-b"}},
		{"pinned request", pinned, []string{"seat-a"}},
		{"no session key", pickRequest(fableModel, "", "seat-a", "seat-b"), []string{"seat-a", "seat-b"}},
	} {
		resp := tp.pick(t, tc.req)
		if resp.Handled || !slices.Equal(resp.ExcludeCandidates, tc.want) {
			t.Errorf("%s: response = %+v, want a decline excluding %v", tc.name, resp, tc.want)
		}
		if d := tp.lastDecision(t); d.Kind != model.DecisionDeclined || !strings.Contains(d.Note, "ceiling") {
			t.Errorf("%s: decision = %+v, want a decline naming the ceiling", tc.name, d)
		}
	}
	if b, _ := tp.bindings.Lookup("claude", fableModel, "bound", testNow); b.AuthID != "seat-b" {
		t.Errorf("binding = %+v, want it left on seat-b by a decline", b)
	}
	if _, ok := tp.bindings.Lookup("claude", fableModel, "k", testNow); ok {
		t.Error("a decline bound the new conversation")
	}
}

// A decline also names the seats at their ceiling that the host did not
// offer, such as one an earlier scheduler plugin left out, since the host may
// offer those to its own selector once this plugin declines; a seat below its ceiling stays open
// to it.
func TestADeclineExcludesCappedSeatsBeyondTheCandidates(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	c := seatB(t)
	c.AuthID = "seat-c"
	tp.quota.Put(c)
	tp.ceil(t, "seat-a", 0.1)
	a := seatA(t)
	a.Windows[0].Utilization = 0.1
	tp.quota.Put(a)
	tp.ceil(t, "seat-b", 0.6)
	tp.ceil(t, "seat-c", 0.9)

	resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a"))
	if resp.Handled || !slices.Equal(resp.ExcludeCandidates, []string{"seat-a", "seat-b"}) {
		t.Fatalf("response = %+v, want a decline excluding seat-a, then the unoffered seat-b and not seat-c", resp)
	}
	if d := tp.lastDecision(t); !strings.Contains(d.Note, "2 seats at their ceiling excluded") {
		t.Errorf("decision note %q", d.Note)
	}
}

// Every decline made once the candidates are known names the seats at their
// ceiling, so the host's own selector cannot choose one; a reading too old to
// score still holds a seat at its ceiling.
func TestDeclinesExcludeSeatsAtTheirCeiling(t *testing.T) {
	t.Run("no usable reading", func(t *testing.T) {
		tp := newTestPlugin(t, testConfigYAML)
		a, b := seatA(t), seatB(t)
		a.ObservedAt, b.ObservedAt = testNow.Add(-time.Hour), testNow.Add(-time.Hour)
		tp.quota.Put(a)
		tp.quota.Put(b)
		tp.ceil(t, "seat-b", 0.6)

		resp := tp.pick(t, pickRequest(fableModel, "", "seat-a", "seat-b"))
		if resp.Handled || !slices.Equal(resp.ExcludeCandidates, []string{"seat-b"}) {
			t.Fatalf("response = %+v, want a decline excluding seat-b", resp)
		}
		d := tp.lastDecision(t)
		if !strings.Contains(d.Note, "no usable quota reading") || !strings.Contains(d.Note, "1 seat at its ceiling excluded") {
			t.Errorf("decision note %q", d.Note)
		}
	})
	t.Run("no eligible candidate", func(t *testing.T) {
		tp := newTestPlugin(t, testConfigYAML)
		spent := seatA(t)
		spent.Windows[1].Utilization = 1
		tp.quota.Put(spent)
		tp.quota.Put(seatB(t))
		tp.ceil(t, "seat-b", 0.6)

		resp := tp.pick(t, pickRequest(fableModel, "", "seat-a", "seat-b"))
		if resp.Handled || !slices.Equal(resp.ExcludeCandidates, []string{"seat-b"}) {
			t.Fatalf("response = %+v, want a decline excluding seat-b", resp)
		}
	})
	t.Run("before the candidates are known", func(t *testing.T) {
		tp := newTestPlugin(t, testConfigYAML+"models: [claude-opus-5]\n")
		tp.seats(t)
		tp.ceil(t, "seat-b", 0.1)
		if resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b")); resp.Handled || resp.ExcludeCandidates != nil {
			t.Fatalf("response = %+v, want a plain decline", resp)
		}
	})
}

// The status view marks a seat at its ceiling and carries the ceiling, and
// the host's own state still comes first.
func TestStatusShowsTheCeiling(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.ceil(t, "seat-b", 0.6)
	tp.ceil(t, "seat-a", 0.9)

	st := tp.Status(testNow, fableModel)
	b := statusRow(t, st, "seat-b")
	if b.Ceiling == nil || b.Ceiling.Levels["seven_day"].Level != 0.6 || b.Score.Eligible || b.Score.Reason != model.ReasonCeiling {
		t.Errorf("seat-b row: ceiling %+v, score %+v; want its ceiling and %s", b.Ceiling, b.Score, model.ReasonCeiling)
	}
	if a := statusRow(t, st, "seat-a"); a.Ceiling == nil || !a.Score.Eligible {
		t.Errorf("seat-a row: ceiling %+v, score %+v; want its ceiling and eligible", a.Ceiling, a.Score)
	}
	if b := statusRow(t, tp.Status(testNow, "claude-opus-5"), "seat-b"); !b.Score.Eligible {
		t.Errorf("seat-b for Opus scored %+v, want eligible", b.Score)
	}
	if b := statusRow(t, tp.Preview(testNow, fableModel, tp.config().Pace), "seat-b"); b.Score.Reason != model.ReasonCeiling {
		t.Errorf("seat-b preview scored %+v, want %s", b.Score, model.ReasonCeiling)
	}
	tp.clearEvery("seat-b")
	if b := statusRow(t, tp.Status(testNow, fableModel), "seat-b"); b.Ceiling != nil || !b.Score.Eligible {
		t.Errorf("seat-b after clearing: ceiling %+v, score %+v", b.Ceiling, b.Score)
	}
}

func TestSetCeilingRefusesALevelOutOfRange(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	for _, level := range []float64{0, 0.005, 0.095, 1, 0.905} {
		if _, err := tp.SetCeiling("seat-a", "seven_day", level, "", nil, testNow); !errors.Is(err, ErrCeilingLevel) {
			t.Errorf("level %v: err %v, want ErrCeilingLevel", level, err)
		}
	}
	c, err := tp.SetCeiling("seat-a", "seven_day", 0.01, "", nil, testNow)
	if err != nil || c.AuthID != "seat-a" || !maps.Equal(levelFracs(c.Levels), map[string]float64{"seven_day": 0.01}) || !c.SetAt.Equal(testNow) {
		t.Errorf("SetCeiling = %+v, %v", c, err)
	}
	if !didClear(tp.ClearCeiling("seat-a", "seven_day", nil, testNow)) || didClear(tp.ClearCeiling("seat-a", "seven_day", nil, testNow)) {
		t.Error("ClearCeiling did not report the level it cleared exactly once")
	}
}

func TestSetCeilingRefusesAnUnknownWindow(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	for _, key := range []string{"", "seven_day_opus", "weekly_scoped", "weekly_scoped:", "weekly_scoped:fable", "weekly_scoped:Mythos", "Five_Hour"} {
		if _, err := tp.SetCeiling("seat-a", key, 0.9, "", nil, testNow); !errors.Is(err, ErrCeilingWindow) {
			t.Errorf("window %q: err %v, want ErrCeilingWindow", key, err)
		}
	}
	if got := tp.boosts.ceilingList(testNow); len(got) != 0 {
		t.Errorf("a refused window left ceilings %+v", got)
	}
}

// Setting or clearing one window's level keeps the levels on the others, and
// clearing the last level removes the seat's ceiling.
func TestCeilingLevelsChangeOneWindowAtATime(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.ceilWindow(t, "seat-a", "five_hour", 0.8)
	later := testNow.Add(time.Minute)
	c, err := tp.SetCeiling("seat-a", "weekly_scoped:Fable", 0.7, "", nil, later)
	if err != nil || !maps.Equal(levelFracs(c.Levels), map[string]float64{"five_hour": 0.8, "weekly_scoped:Fable": 0.7}) || !c.SetAt.Equal(later) {
		t.Fatalf("SetCeiling = %+v, %v; want both levels, set at the later change", c, err)
	}
	if _, err := tp.SetCeiling("seat-a", "five_hour", 0.6, "", nil, later); err != nil {
		t.Fatal(err)
	}
	if got, _ := tp.boosts.ceiling("seat-a", testNow); !maps.Equal(levelFracs(got.Levels), map[string]float64{"five_hour": 0.6, "weekly_scoped:Fable": 0.7}) {
		t.Errorf("levels after replacing the 5-hour one = %v", got.Levels)
	}

	if didClear(tp.ClearCeiling("seat-a", "seven_day", nil, later)) {
		t.Error("ClearCeiling reported a level on a window that had none")
	}
	cleared := later.Add(time.Minute)
	if !didClear(tp.ClearCeiling("seat-a", "five_hour", nil, cleared)) {
		t.Fatal("ClearCeiling did not report the 5-hour level")
	}
	got, ok := tp.boosts.ceiling("seat-a", testNow)
	if !ok || !maps.Equal(levelFracs(got.Levels), map[string]float64{"weekly_scoped:Fable": 0.7}) || !got.SetAt.Equal(cleared) {
		t.Errorf("ceiling after clearing one window = %+v, %v; want the Fable level kept", got, ok)
	}
	if next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML); !maps.Equal(next.boosts.ceilingList(testNow)[0].Levels, got.Levels) {
		t.Errorf("the boosts file holds %+v, want %v", next.boosts.ceilingList(testNow), got.Levels)
	}

	if !didClear(tp.ClearCeiling("seat-a", "weekly_scoped:Fable", nil, cleared)) {
		t.Fatal("ClearCeiling did not report the Fable level")
	}
	if c, ok := tp.boosts.ceiling("seat-a", testNow); ok {
		t.Errorf("seat-a kept ceiling %+v with no level left", c)
	}
	if st := statusRow(t, tp.Status(testNow, fableModel), "seat-a"); st.Ceiling != nil {
		t.Errorf("status ceiling %+v, want none", st.Ceiling)
	}
	path := filepath.Join(filepath.Dir(tp.opts.HistoryFile), boostsFileName)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("boosts file with no boost or ceiling: %v, want it removed", err)
	}
}

// A ceiling read out of the store keeps its levels when a later change
// replaces them.
func TestACeilingReadOutIsNotWrittenAgain(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.ceilWindow(t, "seat-a", "seven_day", 0.8)
	table := tp.boosts.ceilingTable(testNow)
	tp.ceilWindow(t, "seat-a", "seven_day", 0.5)
	tp.ClearCeiling("seat-a", "seven_day", nil, testNow)
	if got := levelFracs(table["seat-a"].Levels); !maps.Equal(got, map[string]float64{"seven_day": 0.8}) {
		t.Errorf("levels read before the changes = %v, want them as read", got)
	}
}

// Ceilings ride in the boosts file beside the boosts, and the file goes once
// it holds neither.
func TestCeilingsSurviveAReload(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.ceil(t, "seat-a", 0.8)
	tp.ceil(t, "seat-b", 0.6)
	tp.ceil(t, "seat-b", 0.7)
	path := filepath.Join(filepath.Dir(tp.opts.HistoryFile), boostsFileName)

	next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML)
	if got := next.boosts.ceilingList(testNow); !slices.EqualFunc(got, []model.Ceiling{
		{AuthID: "seat-a", Levels: untilCleared(levels(0.8)), SetAt: testNow}, {AuthID: "seat-b", Levels: untilCleared(levels(0.7)), SetAt: testNow}}, sameCeiling) {
		t.Errorf("the next build's ceilings = %+v", got)
	}

	next.clearEvery("seat-a")
	next.clearEvery("seat-b")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("boosts file with no boost or ceiling: %v, want it removed", err)
	}
}

func sameCeiling(a, b model.Ceiling) bool {
	return a.AuthID == b.AuthID && maps.Equal(a.Levels, b.Levels) && a.SetAt.Equal(b.SetAt)
}

// untilCleared is levels that last until cleared at each fraction in m.
func untilCleared(m map[string]float64) map[string]model.CeilingLevel {
	out := make(map[string]model.CeilingLevel, len(m))
	for key, level := range m {
		out[key] = model.CeilingLevel{Level: level}
	}
	return out
}

// A file an older build wrote, with no ceilings key, restores its boosts and
// no ceiling. A level no operator can set, on a window no key names, or
// ended, is dropped, and a ceiling left with no level, one with a single
// level for the whole seat among them, is skipped.
func TestBoostsFileWithoutCeilingsRestores(t *testing.T) {
	dir := t.TempDir()
	history := filepath.Join(dir, "history.json")
	path := filepath.Join(dir, boostsFileName)
	old := `{"version":1,"boosts":[{"auth_id":"seat-a","span":"cleared","set_at":"2026-09-04T19:00:00Z"}]}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	tp := seededPlugin(t, history, testConfigYAML)
	if _, ok := tp.boosts.active("seat-a", testNow); !ok {
		t.Error("the old file's boost was not restored")
	}
	if got := tp.boosts.ceilingList(testNow); len(got) != 0 {
		t.Errorf("ceilings from a file without the key = %+v", got)
	}

	withBad := `{"version":1,"boosts":[],"ceilings":[` +
		`{"auth_id":"seat-a","levels":{"seven_day":{"level":0.9},"five_hour":{"level":1.5},"weekly_scoped:Mythos":{"level":0.5},` +
		`"weekly_scoped:Fable":{"level":0.5,"span":"1h","until":"2026-09-04T20:00:00Z"}},"set_at":"2026-09-04T19:00:00Z"},` +
		`{"auth_id":"seat-b","levels":{"five_hour":{"level":1.5}},"set_at":"2026-09-04T19:00:00Z"},` +
		`{"auth_id":"seat-c","level":0.9,"set_at":"2026-09-04T19:00:00Z"},` +
		`{"auth_id":"","levels":{"seven_day":{"level":0.5}},"set_at":"2026-09-04T19:00:00Z"}]}`
	if err := os.WriteFile(path, []byte(withBad), 0o600); err != nil {
		t.Fatal(err)
	}
	again := seededPlugin(t, history, testConfigYAML)
	if got := again.boosts.ceilingList(testNow); len(got) != 1 || got[0].AuthID != "seat-a" || !maps.Equal(levelFracs(got[0].Levels), map[string]float64{"seven_day": 0.9}) {
		t.Errorf("ceilings = %+v, want seat-a's weekly level alone", got)
	}
	dropped := func(p *testPlugin) []any {
		var out []any
		for _, l := range p.host.logs() {
			if l.Level == "warn" && strings.Contains(l.Message, "ceiling levels") {
				out = append(out, l.Fields["dropped"])
			}
		}
		return out
	}
	if got := dropped(tp); len(got) != 0 {
		t.Errorf("dropped-level warnings for a file with no ceilings = %v, want none", got)
	}
	// Two levels out of range and one on an unknown window; an ended level
	// is dropped without a count.
	if got := dropped(again); !slices.Equal(got, []any{3.0}) {
		t.Errorf("dropped-level warnings = %v, want one counting 3", got)
	}
}

// A ceiling outlasts one listing that leaves its seat out, as a boost does,
// and goes at the second in a row.
func TestCeilingOutlastsOneMissedListing(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.ceil(t, "seat-a", 0.8)
	only := map[string]struct{}{"seat-b": {}}
	tp.pruneBoosts(only, testNow)
	if _, ok := tp.boosts.ceiling("seat-a", testNow); !ok {
		t.Fatal("a single missed listing dropped seat-a's ceiling")
	}
	tp.pruneBoosts(only, testNow)
	if _, ok := tp.boosts.ceiling("seat-a", testNow); ok {
		t.Error("seat-a kept its ceiling through two listings in a row without it")
	}
	if next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML); len(next.boosts.ceilingList(testNow)) != 0 {
		t.Error("the boosts file still holds the dropped ceiling")
	}
}

func scoreIn(scores []model.Score, id string) model.Score {
	for _, s := range scores {
		if s.AuthID == id {
			return s
		}
	}
	return model.Score{}
}

// Each level lasts for the span set with it, counted from when it is set,
// whose reset is its own window's; a level set with no span keeps its
// window's end, and every end survives a reload.
func TestACeilingLevelLastsForItsSpan(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	if _, err := tp.SetCeiling("seat-b", "five_hour", 0.9, "2h", nil, testNow); !errors.Is(err, ErrUnknownSpan) {
		t.Errorf("SetCeiling with an unknown span: %v, want ErrUnknownSpan", err)
	}
	if _, ok := tp.boosts.ceiling("seat-b", testNow); ok {
		t.Error("a refused span set a level")
	}
	for _, tc := range []struct {
		window, span string
		until        time.Time
	}{
		{"five_hour", model.BoostFourHours, testNow.Add(4 * time.Hour)},
		// seat-b's 5-hour window resets at 03:20, and its weekly windows at 06:00.
		{"five_hour", model.BoostReset, at(t, "2026-09-05T03:20:00Z")},
		{"seven_day", model.BoostReset, at(t, "2026-09-05T06:00:00Z")},
		{"seven_day", model.BoostUntilCleared, time.Time{}},
	} {
		c, err := tp.SetCeiling("seat-b", tc.window, 0.9, tc.span, nil, testNow)
		want := model.CeilingLevel{Level: 0.9, Span: tc.span, Until: tc.until, Since: testNow}
		if tc.span == model.BoostUntilCleared {
			want.Span, want.Since = "", time.Time{}
		}
		if err != nil || c.Levels[tc.window] != want {
			t.Errorf("SetCeiling(%s, %s) = %+v, %v; want %+v", tc.window, tc.span, c, err, want)
		}
	}
	tp.SetCeiling("seat-b", "five_hour", 0.9, model.BoostFourHours, nil, testNow)
	c, err := tp.SetCeiling("seat-b", "five_hour", 0.8, "", nil, testNow.Add(time.Hour))
	if want := (model.CeilingLevel{Level: 0.8, Span: model.BoostFourHours, Until: testNow.Add(4 * time.Hour), Since: testNow}); err != nil || c.Levels["five_hour"] != want {
		t.Errorf("a new level with no span = %+v, %v; want %+v", c.Levels["five_hour"], err, want)
	}
	if got := c.Levels["seven_day"]; got != (model.CeilingLevel{Level: 0.9}) {
		t.Errorf("the weekly level = %+v, want it to last until cleared", got)
	}
	next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML)
	if got, ok := next.boosts.ceiling("seat-b", testNow); !ok || !maps.EqualFunc(got.Levels, c.Levels, sameLevel) {
		t.Errorf("reloaded ceiling = %+v, %v; want %+v", got, ok, c.Levels)
	}
}

func sameLevel(a, b model.CeilingLevel) bool {
	return a.Level == b.Level && a.Span == b.Span && a.Until.Equal(b.Until)
}

// Once its end passes, a level holds nothing: the seat is picked again, its
// status shows no ceiling when no other level holds, the boosts file drops
// it, and a level set afterwards with no span lasts until cleared.
func TestATimedCeilingEnds(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	// seat-b's Fable window reads 0.67, past the 0.6 level.
	for _, key := range everyCeilingKey {
		if _, err := tp.SetCeiling("seat-b", key, 0.6, model.BoostHour, nil, testNow.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if b := statusRow(t, tp.Status(testNow.Add(-90*time.Minute), fableModel), "seat-b"); b.Ceiling == nil || b.Score.Reason != model.ReasonCeiling {
		t.Errorf("seat-b within its hour: ceiling %+v, score %+v; want it held", b.Ceiling, b.Score)
	}
	if b := statusRow(t, tp.Status(testNow, fableModel), "seat-b"); b.Ceiling != nil || !b.Score.Eligible {
		t.Errorf("seat-b past its hour: ceiling %+v, score %+v; want no ceiling", b.Ceiling, b.Score)
	}
	if resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b")); resp.AuthID != "seat-b" {
		t.Errorf("response = %+v, want the pace winner seat-b once its ceiling ended", resp)
	}
	if didClear(tp.ClearCeiling("seat-b", "five_hour", nil, testNow)) {
		t.Error("clearing an ended level reported a level to clear")
	}

	tp.ceilWindow(t, "seat-b", "five_hour", 0.95)
	c, ok := tp.boosts.ceiling("seat-b", testNow)
	if !ok || !maps.Equal(c.Levels, map[string]model.CeilingLevel{"five_hour": {Level: 0.95}}) {
		t.Errorf("ceiling set after the end = %+v, %v; want only the new level, until cleared", c, ok)
	}
	tp.ClearCeiling("seat-b", "five_hour", nil, testNow)
	if next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML); len(next.boosts.ceilingList(testNow)) != 0 {
		t.Errorf("the boosts file kept %+v", next.boosts.ceilingList(testNow))
	}
}

// A write that names the end it expects changes nothing when the level would
// end elsewhere: the level it keeps the end of has ended, or the window's
// reset has moved or gone since the caller read it.
func TestASetCeilingThatExpectsAnEndChecksIt(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	end := testNow.Add(4 * time.Hour)
	if _, err := tp.SetCeiling("seat-b", "five_hour", 0.9, model.BoostFourHours, nil, testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.SetCeiling("seat-b", "five_hour", 0.8, "", &end, testNow.Add(time.Hour)); err != nil {
		t.Errorf("keeping the end it expects: %v", err)
	}
	if _, err := tp.SetCeiling("seat-b", "five_hour", 0.7, "", &end, testNow.Add(5*time.Hour)); !errors.Is(err, model.ErrCeilingEndChanged) {
		t.Errorf("keeping an end that passed: %v, want ErrCeilingEndChanged", err)
	}
	if c, _ := tp.boosts.ceiling("seat-b", testNow.Add(5*time.Hour)); len(c.Levels) != 0 {
		t.Errorf("a refused write set %+v", c.Levels)
	}
	none := time.Time{}
	if _, err := tp.SetCeiling("seat-b", "five_hour", 0.7, "", &none, testNow.Add(5*time.Hour)); err != nil {
		t.Errorf("a level with no end where none is expected: %v", err)
	}
	reset := at(t, "2026-09-05T03:20:00Z")
	if _, err := tp.SetCeiling("seat-b", "five_hour", 0.9, model.BoostReset, &reset, testNow); err != nil {
		t.Errorf("a reset span ending where expected: %v", err)
	}
	gone := seatB(t)
	gone.Windows[0].ResetsAt = time.Time{}
	tp.quota.Put(gone)
	if _, err := tp.SetCeiling("seat-b", "five_hour", 0.9, model.BoostReset, &reset, testNow); !errors.Is(err, model.ErrCeilingEndChanged) {
		t.Errorf("a reset span whose reset is gone: %v, want ErrCeilingEndChanged", err)
	}
	tp.quota.Put(seatB(t))
	moved := reset.Add(time.Hour)
	if _, err := tp.SetCeiling("seat-b", "five_hour", 0.9, model.BoostReset, &moved, testNow); !errors.Is(err, model.ErrCeilingEndChanged) {
		t.Errorf("a reset span that moved: %v, want ErrCeilingEndChanged", err)
	}
}
