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

// pause pauses a test seat until cleared.
func (tp *testPlugin) pause(t *testing.T, authID string) {
	t.Helper()
	if _, err := tp.Pause(authID, model.BoostUntilCleared, nil, testNow); err != nil {
		t.Fatal(err)
	}
}

// A paused seat takes no new conversation, the pace winner included, whatever
// its windows read, and the decision says a paused seat was passed over.
func TestColdPickSkipsAPausedSeat(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.pause(t, "seat-b")

	for _, modelID := range []string{fableModel, "claude-opus-5"} {
		resp := tp.pick(t, pickRequest(modelID, "k-"+modelID, "seat-a", "seat-b"))
		if !resp.Handled || resp.AuthID != "seat-a" {
			t.Fatalf("%s response = %+v, want seat-a: seat-b is paused", modelID, resp)
		}
		d := tp.lastDecision(t)
		if !strings.Contains(d.Note, "1 paused seat excluded") {
			t.Errorf("%s decision note %q, want it to name the paused seat", modelID, d.Note)
		}
		if s := scoreIn(d.Scores, "seat-b"); s.Eligible || s.Reason != model.ReasonPaused {
			t.Errorf("%s: seat-b scored %+v, want %s", modelID, s, model.ReasonPaused)
		}
	}

	tp.Unpause("seat-b", nil, testNow)
	if resp := tp.pick(t, pickRequest(fableModel, "k-after", "seat-a", "seat-b")); resp.AuthID != "seat-b" {
		t.Errorf("response after unpausing = %+v, want the pace winner seat-b", resp)
	}
}

// A binding on a paused seat moves, and a subagent does not follow its parent
// onto one.
func TestAPausedSeatsConversationsMove(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.bindings.Bind("claude", fableModel, "k", "seat-b", testNow)
	tp.bindings.Bind("claude", fableModel, "parent", "seat-b", testNow)
	tp.pause(t, "seat-b")

	resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b"))
	if resp.AuthID != "seat-a" {
		t.Fatalf("response = %+v, want the binding moved off the paused seat-b", resp)
	}
	d := tp.lastDecision(t)
	if d.Kind != model.DecisionFailover || d.PreviousAuthID != "seat-b" || !strings.Contains(d.Note, "its seat is paused") {
		t.Errorf("decision = %+v, want a failover from the paused seat", d)
	}

	if resp := tp.pick(t, subagentRequest("child", "parent", "seat-a", "seat-b")); resp.AuthID != "seat-a" {
		t.Fatalf("subagent response = %+v, want the child kept off its parent's paused seat-b", resp)
	}
	if d := tp.lastDecision(t); strings.Contains(d.Note, "parent") {
		t.Errorf("subagent decision = %+v, want a cold pick rather than following the parent", d)
	}
}

// With no seat eligible, the fewest-conversations fallback never chooses a
// paused seat; with every candidate paused or at its ceiling the pick
// declines and names them, and the paused seats the host did not offer.
func TestAPausedSeatIsExcludedFromEveryFallback(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	refused := seatA(t)
	refused.Windows[2].Status = model.StatusRejected
	refused.Windows[0].Utilization = 0.1
	tp.quota.Put(refused)
	tp.quota.Put(seatB(t))
	tp.pause(t, "seat-b")

	if resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b")); resp.AuthID != "seat-a" {
		t.Fatalf("response = %+v, want the refused seat-a over the paused seat-b", resp)
	}

	tp.ceil(t, "seat-a", 0.1)
	tp.pause(t, "seat-c")
	resp := tp.pick(t, pickRequest(fableModel, "k2", "seat-a", "seat-b"))
	if resp.Handled || !slices.Equal(resp.ExcludeCandidates, []string{"seat-a", "seat-b", "seat-c"}) {
		t.Fatalf("response = %+v, want a decline excluding seat-a and seat-b, then the unoffered paused seat-c", resp)
	}
	d := tp.lastDecision(t)
	for _, want := range []string{"every seat the host offered is paused or at its ceiling", "2 paused seats excluded", "1 seat at its ceiling excluded"} {
		if !strings.Contains(d.Note, want) {
			t.Errorf("decision note %q, want %q", d.Note, want)
		}
	}

	pinned := pickRequest(fableModel, "k3", "seat-b")
	pinned.Options.Metadata[MetadataPinnedAuthID] = "seat-b"
	if resp := tp.pick(t, pinned); resp.Handled || !slices.Equal(resp.ExcludeCandidates, []string{"seat-b"}) {
		t.Errorf("pinned response = %+v, want a decline excluding the paused seat-b alone", resp)
	}
}

// The status view carries a seat's pause and scores it paused, over a
// ceiling it has reached; a boost stays on the seat, set but held.
func TestStatusShowsThePause(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	if _, err := tp.Boost("seat-b", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	tp.ceil(t, "seat-b", 0.6)
	pause, err := tp.Pause("seat-b", model.BoostHour, nil, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if !pause.Until.Equal(testNow.Add(time.Hour)) {
		t.Errorf("pause until %v, want an hour on", pause.Until)
	}

	b := statusRow(t, tp.Status(testNow, fableModel), "seat-b")
	if b.Pause == nil || b.Pause.Span != model.BoostHour || b.Score.Eligible || b.Score.Reason != model.ReasonPaused {
		t.Errorf("seat-b row: pause %+v, score %+v; want its pause and %s", b.Pause, b.Score, model.ReasonPaused)
	}
	if b.Boost == nil || !b.Score.Boosted {
		t.Errorf("seat-b row: boost %+v, boosted %v; want the boost kept", b.Boost, b.Score.Boosted)
	}
	if b := statusRow(t, tp.Preview(testNow, fableModel, tp.config().Pace), "seat-b"); b.Score.Reason != model.ReasonPaused {
		t.Errorf("seat-b preview scored %+v, want %s", b.Score, model.ReasonPaused)
	}

	later := testNow.Add(time.Hour)
	if b := statusRow(t, tp.Status(later, fableModel), "seat-b"); b.Pause != nil || b.Score.Reason == model.ReasonPaused {
		t.Errorf("seat-b once the pause ran out: pause %+v, score %+v; want no pause", b.Pause, b.Score)
	}
}

// A pause to the reset ends at the reset a boost's would, and needs a reading
// that names one.
func TestAPauseToTheResetEndsAtTheBoostsReset(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	pause, err := tp.Pause("seat-a", model.BoostReset, nil, testNow)
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := tp.quota.Get("seat-a")
	if want := BoostResetAt(snap, "", testNow); want.IsZero() || !pause.Until.Equal(want) {
		t.Errorf("pause until %v, want the boost's reset %v", pause.Until, want)
	}
	if _, err := tp.Pause("seat-unread", model.BoostReset, nil, testNow); !errors.Is(err, ErrNoReset) {
		t.Errorf("pause to the reset of an unread seat: %v, want ErrNoReset", err)
	}
	if _, err := tp.Pause("seat-a", "2h", nil, testNow); !errors.Is(err, ErrUnknownSpan) {
		t.Errorf("pause for 2h: %v, want ErrUnknownSpan", err)
	}
}

// Pauses ride in the boosts file to the next build, which drops one that has
// ended, and the file goes once nothing is left in it.
func TestPausesSurviveAReload(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.pause(t, "seat-a")
	if _, err := tp.Pause("seat-b", model.BoostHour, nil, testNow); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(tp.opts.HistoryFile), boostsFileName)

	next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML)
	got := next.boosts.pauseList(testNow)
	if len(got) != 2 || got[0].AuthID != "seat-a" || !got[0].Until.IsZero() || got[1].AuthID != "seat-b" || !got[1].Until.Equal(testNow.Add(time.Hour)) {
		t.Errorf("the next build's pauses = %+v", got)
	}
	if got := next.boosts.pauseList(testNow.Add(time.Hour)); len(got) != 1 || got[0].AuthID != "seat-a" {
		t.Errorf("pauses after seat-b's ran out = %+v, want seat-a's alone", got)
	}

	next.Unpause("seat-a", nil, testNow)
	next.Unpause("seat-b", nil, testNow)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("boosts file with no boost, ceiling or pause: %v, want it removed", err)
	}
}

// A pause outlasts one listing that leaves its seat out, and goes at the
// second in a row.
func TestPauseOutlastsOneMissedListing(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.pause(t, "seat-a")
	only := map[string]struct{}{"seat-b": {}}
	tp.pruneBoosts(only, testNow)
	if _, ok := tp.boosts.paused("seat-a", testNow); !ok {
		t.Fatal("a single missed listing dropped seat-a's pause")
	}
	tp.pruneBoosts(only, testNow)
	if _, ok := tp.boosts.paused("seat-a", testNow); ok {
		t.Error("seat-a kept its pause through two listings in a row without it")
	}
	if next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML); len(next.boosts.pauseList(testNow)) != 0 {
		t.Error("the boosts file still holds the dropped pause")
	}
}

// A pause that names the end it expects is saved only when it would end
// there, within a minute, and a reset span whose reading names no reset is
// refused the same way.
func TestAPauseThatExpectsAnEndChecksIt(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	snap, _ := tp.quota.Get("seat-a")
	reset := BoostResetAt(snap, "", testNow)
	for _, tc := range []struct {
		name string
		span string
		want time.Time
		ok   bool
	}{
		{"the reset shown", model.BoostReset, reset, true},
		{"within the tolerance", model.BoostReset, reset.Add(59 * time.Second), true},
		{"a moved reset", model.BoostReset, reset.Add(-time.Hour), false},
		{"no end, as shown", model.BoostUntilCleared, time.Time{}, true},
		{"an end where none is set", model.BoostUntilCleared, reset, false},
	} {
		want := tc.want
		_, err := tp.Pause("seat-a", tc.span, &want, testNow)
		if ok := err == nil; ok != tc.ok {
			t.Errorf("%s: err %v, want ok %v", tc.name, err, tc.ok)
		}
		if !tc.ok && !errors.Is(err, model.ErrPauseEndChanged) {
			t.Errorf("%s: err %v, want ErrPauseEndChanged", tc.name, err)
		}
	}
	tp.Unpause("seat-a", nil, testNow)
	moved := testNow
	if _, err := tp.Pause("seat-a", model.BoostReset, &moved, testNow); !errors.Is(err, model.ErrPauseEndChanged) {
		t.Errorf("a refused pause: %v", err)
	}
	if _, ok := tp.boosts.paused("seat-a", testNow); ok {
		t.Error("a refused pause changed the seat")
	}
	if _, err := tp.Pause("seat-unread", model.BoostReset, &moved, testNow); !errors.Is(err, model.ErrPauseEndChanged) || !errors.Is(err, ErrNoReset) {
		t.Errorf("a reset pause on a seat that names none, with an end: %v, want both errors", err)
	}
}

// A clear that names the end its writer saw clears the pause, boost or
// ceiling level in force only when it ends there, so a menu read before a
// newer setting cannot end that one, and clears one that has since ended
// without complaint.
func TestAClearThatExpectsAnEndChecksIt(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	hour, none, earlier := testNow.Add(time.Hour), time.Time{}, testNow.Add(-time.Hour)

	if _, err := tp.Pause("seat-a", model.BoostHour, nil, testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.Unpause("seat-a", &none, testNow); !errors.Is(err, model.ErrPauseEndChanged) {
		t.Errorf("a stale Off on a pause: %v, want ErrPauseEndChanged", err)
	}
	if _, ok := tp.boosts.paused("seat-a", testNow); !ok {
		t.Error("a refused Off ended the pause")
	}
	if ok, err := tp.Unpause("seat-a", &hour, testNow); !ok || err != nil {
		t.Errorf("an Off on the pause as read = %v, %v", ok, err)
	}

	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.Unboost("seat-a", &hour, testNow); !errors.Is(err, model.ErrBoostEndChanged) {
		t.Errorf("a stale Off on a boost: %v, want ErrBoostEndChanged", err)
	}
	if ok, err := tp.Unboost("seat-a", &none, testNow); !ok || err != nil {
		t.Errorf("an Off on the boost as read = %v, %v", ok, err)
	}

	if _, err := tp.SetCeiling("seat-a", "seven_day", 0.8, model.BoostFourHours, nil, testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.ClearCeiling("seat-a", "seven_day", &hour, testNow); !errors.Is(err, model.ErrCeilingEndChanged) {
		t.Errorf("a stale Off on a level: %v, want ErrCeilingEndChanged", err)
	}
	if _, ok := tp.boosts.ceiling("seat-a", testNow); !ok {
		t.Error("a refused Off cleared the level")
	}
	if ok, err := tp.ClearCeiling("seat-a", "seven_day", &none, testNow.Add(5*time.Hour)); ok || err != nil {
		t.Errorf("an Off on a level that has ended = %v, %v; want nothing cleared and no error", ok, err)
	}
	if ok, err := tp.Unpause("seat-a", &earlier, testNow); ok || err != nil {
		t.Errorf("an Off on a seat with no pause = %v, %v; want nothing cleared and no error", ok, err)
	}
}
