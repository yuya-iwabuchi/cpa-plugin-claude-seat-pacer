package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// ceil sets a ceiling on a test seat.
func (tp *testPlugin) ceil(t *testing.T, authID string, level float64) {
	t.Helper()
	if _, err := tp.SetCeiling(authID, level, testNow); err != nil {
		t.Fatal(err)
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
	if d.Kind != model.DecisionFailover || d.PreviousAuthID != "seat-b" || !strings.Contains(d.Note, "reached its ceiling") {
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
	if d.Kind != model.DecisionColdPick || !strings.Contains(d.Note, "fewest live conversations") || !strings.Contains(d.Note, "at its ceiling excluded") {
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
	if b.Ceiling == nil || b.Ceiling.Level != 0.6 || b.Score.Eligible || b.Score.Reason != model.ReasonCeiling {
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
	tp.ClearCeiling("seat-b", testNow)
	if b := statusRow(t, tp.Status(testNow, fableModel), "seat-b"); b.Ceiling != nil || !b.Score.Eligible {
		t.Errorf("seat-b after clearing: ceiling %+v, score %+v", b.Ceiling, b.Score)
	}
}

func TestSetCeilingRefusesALevelOutOfRange(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	for _, level := range []float64{0, 0.05, 0.095, 1, 0.905} {
		if _, err := tp.SetCeiling("seat-a", level, testNow); !errors.Is(err, ErrCeilingLevel) {
			t.Errorf("level %v: err %v, want ErrCeilingLevel", level, err)
		}
	}
	c, err := tp.SetCeiling("seat-a", 0.1, testNow)
	if err != nil || c != (model.Ceiling{AuthID: "seat-a", Level: 0.1, SetAt: testNow}) {
		t.Errorf("SetCeiling = %+v, %v", c, err)
	}
	if !tp.ClearCeiling("seat-a", testNow) || tp.ClearCeiling("seat-a", testNow) {
		t.Error("ClearCeiling did not report the ceiling it cleared exactly once")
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
	if got := next.boosts.ceilingList(); !slices.Equal(got, []model.Ceiling{
		{AuthID: "seat-a", Level: 0.8, SetAt: testNow}, {AuthID: "seat-b", Level: 0.7, SetAt: testNow}}) {
		t.Errorf("the next build's ceilings = %+v", got)
	}

	next.ClearCeiling("seat-a", testNow)
	next.ClearCeiling("seat-b", testNow)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("boosts file with no boost or ceiling: %v, want it removed", err)
	}
}

// A file an older build wrote, with no ceilings key, restores its boosts and
// no ceiling; a ceiling at a level no operator can set is skipped.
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
	if got := tp.boosts.ceilingList(); len(got) != 0 {
		t.Errorf("ceilings from a file without the key = %+v", got)
	}

	withBad := `{"version":1,"boosts":[],"ceilings":[{"auth_id":"seat-a","level":0.9,"set_at":"2026-09-04T19:00:00Z"},` +
		`{"auth_id":"seat-b","level":1.5,"set_at":"2026-09-04T19:00:00Z"},{"auth_id":"","level":0.5,"set_at":"2026-09-04T19:00:00Z"}]}`
	if err := os.WriteFile(path, []byte(withBad), 0o600); err != nil {
		t.Fatal(err)
	}
	again := seededPlugin(t, history, testConfigYAML)
	if got := again.boosts.ceilingList(); len(got) != 1 || got[0].AuthID != "seat-a" || got[0].Level != 0.9 {
		t.Errorf("ceilings = %+v, want seat-a's alone", got)
	}
}

// A ceiling outlasts one listing that leaves its seat out, as a boost does,
// and goes at the second in a row.
func TestCeilingOutlastsOneMissedListing(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.ceil(t, "seat-a", 0.8)
	only := map[string]struct{}{"seat-b": {}}
	tp.pruneBoosts(only, testNow)
	if _, ok := tp.boosts.ceiling("seat-a"); !ok {
		t.Fatal("a single missed listing dropped seat-a's ceiling")
	}
	tp.pruneBoosts(only, testNow)
	if _, ok := tp.boosts.ceiling("seat-a"); ok {
		t.Error("seat-a kept its ceiling through two listings in a row without it")
	}
	if next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML); len(next.boosts.ceilingList()) != 0 {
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
