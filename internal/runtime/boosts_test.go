package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// A boost sends a new conversation to its seat ahead of the pace winner and
// says so in the decision, and leaves a conversation bound elsewhere where it
// is.
func TestColdPickPrefersABoostedSeat(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	if _, err := tp.Boost("seat-a", model.BoostHour, "", testNow); err != nil {
		t.Fatal(err)
	}

	resp := tp.pick(t, pickRequest(fableModel, "k-new", "seat-a", "seat-b"))
	if !resp.Handled || resp.AuthID != "seat-a" {
		t.Fatalf("response = %+v, want the boosted seat-a over the pace winner seat-b", resp)
	}
	d := tp.lastDecision(t)
	if !strings.Contains(d.Note, "boosted seat") || len(d.Scores) != 2 || !d.Scores[0].Boosted || d.Scores[0].AuthID != "seat-a" {
		t.Errorf("decision = %+v, want seat-a ranked first, boosted, and the note saying so", d)
	}

	tp.bindings.Bind("claude", fableModel, "k-bound", "seat-b", testNow)
	if resp := tp.pick(t, pickRequest(fableModel, "k-bound", "seat-a", "seat-b")); resp.AuthID != "seat-b" {
		t.Fatalf("bound response = %+v, want the conversation kept on seat-b", resp)
	}
}

// A boost on a full seat routes nothing to it: the gate comes first.
func TestBoostNeverMakesAFullSeatEligible(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	full := seatA(t)
	full.Windows[1].Utilization = 1
	tp.quota.Put(full)
	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	if resp := tp.pick(t, pickRequest(fableModel, "k", "seat-a", "seat-b")); resp.AuthID != "seat-b" {
		t.Fatalf("response = %+v, want seat-b: the boosted seat-a is full", resp)
	}
}

func TestBoostSpans(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.quota.Put(seat("seat-session-only", testNow,
		model.Window{Kind: model.WindowSession, Utilization: 0.6, ResetsAt: at(t, "2026-09-05T01:00:00Z"), Duration: model.SessionDuration}))
	tp.quota.Put(seat("seat-family-weekly", testNow,
		model.Window{Kind: model.WindowSession, Utilization: 0.6, ResetsAt: at(t, "2026-09-05T01:00:00Z"), Duration: model.SessionDuration},
		model.Window{Kind: model.WindowWeeklyScoped, Scope: model.FamilyFable, Utilization: 0.2, ResetsAt: at(t, "2026-09-08T06:00:00Z"), Duration: model.WeeklyDuration},
		model.Window{Kind: model.WindowWeeklyScoped, Scope: model.FamilyOpus, Utilization: 0.2, ResetsAt: at(t, "2026-09-07T06:00:00Z"), Duration: model.WeeklyDuration}))
	tp.quota.Put(seat("seat-weekly-rolled", testNow,
		model.Window{Kind: model.WindowSession, Utilization: 0.6, ResetsAt: at(t, "2026-09-05T01:00:00Z"), Duration: model.SessionDuration},
		model.Window{Kind: model.WindowWeekly, Utilization: 0.9, ResetsAt: at(t, "2026-09-04T21:30:00Z"), Duration: model.WeeklyDuration}))
	tp.quota.Put(seat("seat-weekly-unopened", testNow,
		model.Window{Kind: model.WindowSession, Utilization: 0.6, ResetsAt: at(t, "2026-09-05T01:00:00Z"), Duration: model.SessionDuration},
		model.Window{Kind: model.WindowWeekly, Duration: model.WeeklyDuration}))
	for _, tc := range []struct {
		auth, span string
		want       time.Time
		err        error
	}{
		{"seat-a", model.BoostHour, testNow.Add(time.Hour), nil},
		{"seat-a", model.BoostFourHours, testNow.Add(4 * time.Hour), nil},
		{"seat-a", model.BoostUntilCleared, time.Time{}, nil},
		{"seat-b", model.BoostReset, at(t, "2026-09-05T06:00:00Z"), nil},
		// No weekly window: the 5-hour reset.
		{"seat-session-only", model.BoostReset, at(t, "2026-09-05T01:00:00Z"), nil},
		// Family weekly windows only: the soonest of their resets.
		{"seat-family-weekly", model.BoostReset, at(t, "2026-09-07T06:00:00Z"), nil},
		// A weekly reset the reading names as passed: the one a week on.
		{"seat-weekly-rolled", model.BoostReset, at(t, "2026-09-11T21:30:00Z"), nil},
		// A weekly window that names no reset: the 5-hour reset.
		{"seat-weekly-unopened", model.BoostReset, at(t, "2026-09-05T01:00:00Z"), nil},
		{"seat-unread", model.BoostReset, time.Time{}, ErrNoReset},
		{"seat-a", "2d", time.Time{}, ErrUnknownSpan},
	} {
		b, err := tp.Boost(tc.auth, tc.span, "", testNow)
		if !errors.Is(err, tc.err) || !b.Until.Equal(tc.want) {
			t.Errorf("Boost(%s, %s) = until %v err %v, want until %v err %v", tc.auth, tc.span, b.Until, err, tc.want, tc.err)
		}
	}
}

// A boost lasts its span and no longer, and clearing one ends it. Each ended
// boost stays on the seat's status row with when and how it ended.
func TestBoostEnds(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	if _, err := tp.Boost("seat-a", model.BoostHour, "", testNow); err != nil {
		t.Fatal(err)
	}
	if row := statusRow(t, tp.Status(testNow, fableModel), "seat-a"); row.Boost == nil || !row.Score.Boosted || len(row.BoostsEnded) != 0 {
		t.Fatalf("status row = %+v, want seat-a boosted with no boost ended", row)
	}
	ranOut := model.BoostSpan{Span: model.BoostHour, SetAt: testNow, Ended: testNow.Add(time.Hour), End: model.BoostEndRanOut}
	row := statusRow(t, tp.Status(testNow.Add(2*time.Hour), fableModel), "seat-a")
	if row.Boost != nil || row.Score.Boosted || !slices.Equal(row.BoostsEnded, []model.BoostSpan{ranOut}) {
		t.Fatalf("status row two hours on = %+v, want the boost ended at its hour", row)
	}

	set := testNow.Add(3 * time.Hour)
	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, "", set); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.Boost("seat-a", model.BoostFourHours, "", set.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !didClear(tp.Unboost("seat-a", nil, set.Add(2*time.Hour))) {
		t.Fatal("Unboost reported no boost on seat-a")
	}
	if didClear(tp.Unboost("seat-a", nil, set.Add(2*time.Hour))) {
		t.Error("Unboost reported a boost on seat-a after clearing it")
	}
	want := []model.BoostSpan{ranOut,
		{Span: model.BoostUntilCleared, SetAt: set, Ended: set.Add(time.Hour), End: model.BoostEndReplaced},
		{Span: model.BoostFourHours, SetAt: set.Add(time.Hour), Ended: set.Add(2 * time.Hour), End: model.BoostEndCleared}}
	if row := statusRow(t, tp.Status(set.Add(2*time.Hour), fableModel), "seat-a"); row.Boost != nil || !slices.Equal(row.BoostsEnded, want) {
		t.Fatalf("status row = %+v, want the boost cleared and ended boosts %+v", row, want)
	}
	if row := statusRow(t, tp.Status(set, fableModel), "seat-b"); len(row.BoostsEnded) != 0 {
		t.Errorf("seat-b ended boosts = %+v, want none", row.BoostsEnded)
	}
}

// A boost replaced or cleared where it was set leaves nothing ended, and a
// seat keeps only its newest model.BoostsEndedMax ended boosts.
func TestEndedBoostsAreBounded(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	if _, err := tp.Boost("seat-a", model.BoostHour, "", testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.Boost("seat-a", model.BoostFourHours, "", testNow); err != nil {
		t.Fatal(err)
	}
	tp.Unboost("seat-a", nil, testNow)
	if _, ended := tp.boosts.seat("seat-a", testNow); len(ended) != 0 {
		t.Fatalf("ended boosts = %+v, want none: every boost ended where it was set", ended)
	}

	at := testNow
	for range model.BoostsEndedMax + 3 {
		if _, err := tp.Boost("seat-a", model.BoostHour, "", at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(2 * time.Hour)
	}
	_, ended := tp.boosts.seat("seat-a", at)
	if len(ended) != model.BoostsEndedMax || !ended[0].SetAt.Equal(testNow.Add(6*time.Hour)) || !ended[len(ended)-1].SetAt.Equal(at.Add(-2*time.Hour)) {
		t.Fatalf("ended boosts: %d from %v to %v, want the newest %d", len(ended), ended[0].SetAt, ended[len(ended)-1].SetAt, model.BoostsEndedMax)
	}
}

// The boosts file carries every live boost to the next build, and goes once
// none is live.
func TestBoostsSurviveAReload(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.Boost("seat-b", model.BoostHour, "", testNow.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(tp.opts.HistoryFile), boostsFileName)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("boosts file: %v", err)
	}

	next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML)
	if _, ok := next.boosts.active("seat-a", testNow); !ok {
		t.Error("the next build lost seat-a's boost")
	}
	if _, ok := next.boosts.active("seat-b", testNow); ok {
		t.Error("the next build restored seat-b's ended boost")
	}

	if _, ended := next.boosts.seat("seat-b", testNow); !slices.Equal(ended, []model.BoostSpan{
		{Span: model.BoostHour, SetAt: testNow.Add(-2 * time.Hour), Ended: testNow.Add(-time.Hour), End: model.BoostEndRanOut}}) {
		t.Errorf("the next build's ended boosts on seat-b = %+v, want the hour that ran out", ended)
	}

	next.Unboost("seat-a", nil, testNow.Add(time.Hour))
	again := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML)
	if live := again.boosts.live(testNow); len(live) != 0 {
		t.Errorf("live boosts after clearing seat-a = %+v, want none", live)
	}
	if _, ended := again.boosts.seat("seat-a", testNow); len(ended) != 1 || ended[0].End != model.BoostEndCleared {
		t.Errorf("ended boosts on seat-a = %+v, want the cleared one", ended)
	}

	none := map[string]struct{}{}
	again.pruneBoosts(none, testNow)
	again.pruneBoosts(none, testNow)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("boosts file with no boost live or ended: %v, want it removed", err)
	}
}

// A boost change whose save failed outlasts a reconfigure, which keeps the
// table rather than taking the older file's back, and the next change saves
// it.
func TestConfigureKeepsAnUnsavedBoostTable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through the directory's mode")
	}
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	for _, id := range []string{"seat-a", "seat-b"} {
		if _, err := tp.Boost(id, model.BoostUntilCleared, "", testNow); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Dir(tp.opts.HistoryFile)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	tp.Unboost("seat-a", nil, testNow)
	if _, err := tp.Boost("seat-session-only", model.BoostHour, "", testNow); err != nil {
		t.Fatal(err)
	}
	tp.register(t, MethodPluginReconfigure, testConfigYAML)
	if _, ok := tp.boosts.active("seat-a", testNow); ok {
		t.Error("a configure brought back the cleared boost on seat-a")
	}
	if _, ok := tp.boosts.active("seat-session-only", testNow); !ok {
		t.Error("a configure dropped the boost on seat-session-only")
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.Boost("seat-b", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML)
	for id, want := range map[string]bool{"seat-a": false, "seat-b": true, "seat-session-only": true} {
		if _, ok := next.boosts.active(id, testNow); ok != want {
			t.Errorf("boosts file after the next change: %s boosted %v, want %v", id, ok, want)
		}
	}
}

// A build the host loads again, reusing its memory, takes at its register the
// boosts file another build wrote since, over a change of its own whose save
// failed.
func TestReusedBuildTakesANewerBoostsFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through the directory's mode")
	}
	a := newTestPlugin(t, testConfigYAML)
	a.seats(t)
	for _, id := range []string{"seat-a", "seat-b"} {
		if _, err := a.Boost(id, model.BoostUntilCleared, "", testNow); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Dir(a.opts.HistoryFile)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	a.Unboost("seat-a", nil, testNow)
	a.Call(MethodPluginQuiesce, nil)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	b := seededPlugin(t, a.opts.HistoryFile, testConfigYAML)
	if _, err := b.Boost("seat-session-only", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	b.Unboost("seat-b", nil, testNow)
	b.Call(MethodPluginQuiesce, nil)

	a.register(t, MethodPluginRegister, testConfigYAML)
	want := map[string]bool{"seat-a": true, "seat-b": false, "seat-session-only": true}
	for id, on := range want {
		if _, ok := a.boosts.active(id, testNow); ok != on {
			t.Errorf("reused build: %s boosted %v, want %v as the other build left it", id, ok, on)
		}
	}
	next := seededPlugin(t, a.opts.HistoryFile, testConfigYAML)
	for id, on := range want {
		if _, ok := next.boosts.active(id, testNow); ok != on {
			t.Errorf("boosts file: %s boosted %v, want %v as the other build left it", id, ok, on)
		}
	}
}

// A boost change whose save failed is written once the directory allows it
// by the next configure, poll tick, quiesce or shutdown, so the next build
// restores the change.
func TestAFailedBoostSaveIsRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through the directory's mode")
	}
	for _, tc := range []struct {
		name  string
		retry func(t *testing.T, tp *testPlugin)
	}{
		{"reconfigure", func(t *testing.T, tp *testPlugin) {
			tp.register(t, MethodPluginReconfigure, testConfigYAML)
		}},
		{"poll", func(t *testing.T, tp *testPlugin) { tp.guardedPoll(context.Background()) }},
		{"quiesce", func(t *testing.T, tp *testPlugin) { tp.callOK(t, MethodPluginQuiesce, nil, nil) }},
		{"shutdown", func(t *testing.T, tp *testPlugin) { tp.Shutdown() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp := newTestPlugin(t, testConfigYAML)
			tp.seats(t)
			for _, id := range []string{"seat-a", "seat-b"} {
				if _, err := tp.Boost(id, model.BoostUntilCleared, "", testNow); err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Dir(tp.opts.HistoryFile)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			tp.Unboost("seat-a", nil, testNow)
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}

			tc.retry(t, tp)
			next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML)
			for id, want := range map[string]bool{"seat-a": false, "seat-b": true} {
				if _, ok := next.boosts.active(id, testNow); ok != want {
					t.Errorf("build after the %s: %s boosted %v, want %v", tc.name, id, ok, want)
				}
			}
		})
	}
}

// The status view warns, quoting the write's error, while the boosts file
// does not hold the boosts, pauses and ceilings in force, and stops once a retry
// saves them.
func TestStatusWarnsWhileTheBoostsAreUnsaved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through the directory's mode")
	}
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	unsaved := func() []string {
		var out []string
		for _, w := range tp.Status(testNow, fableModel).Warnings {
			if strings.HasPrefix(w, UnsavedBoostsWarning+": ") {
				out = append(out, w)
			}
		}
		return out
	}
	dir := filepath.Dir(tp.opts.HistoryFile)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := tp.SetCeiling("seat-a", "seven_day", 0.9, "", nil, testNow); err != nil {
		t.Fatal(err)
	}
	if got := unsaved(); len(got) != 1 || !strings.Contains(got[0], filepath.Base(tp.boostsPath())) {
		t.Errorf("warnings after a failed save: %q, want one naming the boosts file", got)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tp.guardedPoll(context.Background())
	if got := unsaved(); len(got) != 0 {
		t.Errorf("warnings after the save succeeded: %q, want none", got)
	}
}

// A boost outlasts one listing that leaves its seat out, as the seat's
// history does, and goes at the second in a row.
func TestBoostOutlastsOneMissedListing(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	only := func(ids ...string) map[string]struct{} {
		m := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			m[id] = struct{}{}
		}
		return m
	}
	for i, keep := range []map[string]struct{}{only("seat-b"), only("seat-a", "seat-b"), only("seat-b")} {
		tp.pruneBoosts(keep, testNow)
		if _, ok := tp.boosts.active("seat-a", testNow); !ok {
			t.Fatalf("listing %d dropped seat-a's boost after a single miss", i)
		}
	}
	tp.pruneBoosts(only("seat-b"), testNow)
	if _, ok := tp.boosts.active("seat-a", testNow); ok {
		t.Error("seat-a kept its boost through two listings in a row without it")
	}
	if next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML); len(next.boosts.live(testNow)) != 0 {
		t.Error("the boosts file still holds the dropped boost")
	}
}

// A boosted seat with a weekly cap takes a new conversation ahead of an
// eligible seat with none.
func TestBoostedCappedSeatBeatsASessionOnlySeat(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.quota.Put(seat("seat-session-only", testNow,
		model.Window{Kind: model.WindowSession, Utilization: 0.1, ResetsAt: at(t, "2026-09-05T01:00:00Z"), Duration: model.SessionDuration}))
	if resp := tp.pick(t, pickRequest("claude-opus-5", "k1", "seat-a", "seat-session-only")); resp.AuthID != "seat-session-only" {
		t.Fatalf("unboosted response = %+v, want seat-session-only", resp)
	}
	if _, err := tp.Boost("seat-a", model.BoostHour, "", testNow); err != nil {
		t.Fatal(err)
	}
	if resp := tp.pick(t, pickRequest("claude-opus-5", "k2", "seat-a", "seat-session-only")); resp.AuthID != "seat-a" {
		t.Fatalf("boosted response = %+v, want the boosted seat-a", resp)
	}
}

func statusRow(t *testing.T, st model.Status, id string) model.AuthStatus {
	t.Helper()
	for _, row := range st.Auths {
		if row.AuthID == id {
			return row
		}
	}
	t.Fatalf("status has no row %s", id)
	return model.AuthStatus{}
}

// A reset span follows one window and ends at that window's next reset,
// early ones included: a pause and a boost on the seat's weekly window end
// once readings confirm the weekly window cleared, and a ceiling level on the
// 5-hour window holds through a give-back that leaves the window above
// quota.ResetLevel, and ends when the window clears.
func TestResetSpansEndAtAnEarlyReset(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	sessionReset, weeklyReset := at(t, "2026-09-05T01:00:00Z"), at(t, "2026-09-08T06:00:00Z")
	read := func(after time.Duration, session, weekly float64) {
		tp.quota.Put(seat("seat-x", testNow.Add(after),
			model.Window{Kind: model.WindowSession, Utilization: session, ResetsAt: sessionReset, Duration: model.SessionDuration},
			model.Window{Kind: model.WindowWeekly, Utilization: weekly, ResetsAt: weeklyReset, Duration: model.WeeklyDuration}))
	}
	read(0, 0.6, 0.6)
	pause, err := tp.Pause("seat-x", model.BoostReset, nil, testNow)
	if err != nil || pause.ResetWindow != "seven_day" || !pause.Until.Equal(weeklyReset) {
		t.Fatalf("Pause = %+v, %v, want a reset span on seven_day until %v", pause, err, weeklyReset)
	}
	if b, err := tp.Boost("seat-x", model.BoostReset, "", testNow); err != nil || b.ResetWindow != "seven_day" {
		t.Fatalf("Boost = %+v, %v, want a reset span on seven_day", b, err)
	}
	if _, err := tp.SetCeiling("seat-x", "five_hour", 0.9, model.BoostReset, nil, testNow); err != nil {
		t.Fatal(err)
	}
	ceilingHolds := func(now time.Time) bool {
		c, ok := tp.boosts.ceiling("seat-x", now)
		_, held := c.Levels["five_hour"]
		return ok && held
	}

	read(2*time.Minute, 0.6, 0)
	tp.endBoostsAtResets(testNow.Add(2 * time.Minute))
	if _, ok := tp.boosts.paused("seat-x", testNow.Add(2*time.Minute)); !ok {
		t.Fatal("the pause ended on one low reading, before a second confirmed the clearing")
	}

	read(4*time.Minute, 0.6, 0.01)
	now := testNow.Add(4 * time.Minute)
	tp.endBoostsAtResets(now)
	if p, ok := tp.boosts.paused("seat-x", now); ok {
		t.Errorf("pause %+v still holds after the weekly window cleared", p)
	}
	row := statusRow(t, tp.Status(now, fableModel), "seat-x")
	cleared := testNow.Add(2 * time.Minute)
	if row.Boost != nil || len(row.BoostsEnded) != 1 || !row.BoostsEnded[0].Ended.Equal(cleared) || row.BoostsEnded[0].End != model.BoostEndRanOut {
		t.Errorf("boost %+v, ended %+v, want the boost ended at the clearing, %v", row.Boost, row.BoostsEnded, cleared)
	}
	if !ceilingHolds(now) {
		t.Fatal("the 5-hour ceiling level ended when only the weekly window cleared")
	}

	read(6*time.Minute, 0.3, 0.01)
	read(8*time.Minute, 0.3, 0.01)
	tp.endBoostsAtResets(testNow.Add(8 * time.Minute))
	if !ceilingHolds(testNow.Add(8 * time.Minute)) {
		t.Fatal("the 5-hour ceiling level ended on a give-back to 30%")
	}
	read(10*time.Minute, 0, 0.01)
	read(12*time.Minute, 0, 0.01)
	tp.endBoostsAtResets(testNow.Add(12 * time.Minute))
	if ceilingHolds(testNow.Add(12 * time.Minute)) {
		t.Error("the 5-hour ceiling level still holds after its window cleared")
	}
}

// A boost on Fable ranks its seat first for Fable requests alone and says so
// in the decision; an Opus request, and one naming no model, go to the pace
// winner as if no boost were set.
func TestAFamilyBoostWinsOnlyThatFamilysRequests(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	b, err := tp.Boost("seat-a", model.BoostHour, "fable", testNow)
	if err != nil || b.Family != model.FamilyFable {
		t.Fatalf("Boost = %+v, %v, want a boost on Fable", b, err)
	}

	if resp := tp.pick(t, pickRequest(fableModel, "k-fable", "seat-a", "seat-b")); resp.AuthID != "seat-a" {
		t.Fatalf("Fable response = %+v, want the boosted seat-a", resp)
	}
	if d := tp.lastDecision(t); !strings.Contains(d.Note, "boosted seat for Fable") || !d.Scores[0].Boosted || d.Scores[0].AuthID != "seat-a" {
		t.Errorf("Fable decision = %+v, want seat-a ranked first, boosted, and the note naming Fable", d)
	}
	for _, modelID := range []string{"claude-opus-5", ""} {
		if resp := tp.pick(t, pickRequest(modelID, "k-"+modelID, "seat-a", "seat-b")); resp.AuthID != "seat-b" {
			t.Fatalf("%q response = %+v, want the pace winner seat-b", modelID, resp)
		}
		d := tp.lastDecision(t)
		if strings.Contains(d.Note, "boosted") || slices.ContainsFunc(d.Scores, func(s model.Score) bool { return s.Boosted }) {
			t.Errorf("%q decision = %+v, want no seat boosted", modelID, d)
		}
	}

	if _, err := tp.Boost("seat-a", model.BoostHour, "", testNow); err != nil {
		t.Fatal(err)
	}
	tp.pick(t, pickRequest("claude-opus-5", "k-all", "seat-a", "seat-b"))
	if d := tp.lastDecision(t); d.ChosenAuthID != "seat-a" || !strings.HasSuffix(d.Note, "boosted seat") {
		t.Errorf("all-models decision = %+v, want seat-a and the note %q", d, "boosted seat")
	}
}

// The status view publishes a seat's boost whatever the model asked about,
// and marks the seat boosted only for a model the boost covers.
func TestStatusMarksAFamilyBoostOnlyForItsFamily(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, model.FamilyFable, testNow); err != nil {
		t.Fatal(err)
	}
	for modelID, want := range map[string]bool{fableModel: true, "claude-opus-5": false, "": false} {
		row := statusRow(t, tp.Status(testNow, modelID), "seat-a")
		if row.Boost == nil || row.Boost.Family != model.FamilyFable || row.Score.Boosted != want {
			t.Errorf("status for %q: boost %+v, boosted %v; want the Fable boost published and boosted %v", modelID, row.Boost, row.Score.Boosted, want)
		}
	}
}

// Boost takes a family as model.Families spells it, in any case, or none for
// every request, and refuses any other.
func TestBoostFamilies(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	for _, tc := range []struct {
		family, want string
		err          error
	}{
		{"", "", nil},
		{"Fable", model.FamilyFable, nil},
		{"fable", model.FamilyFable, nil},
		{"OPUS", model.FamilyOpus, nil},
		{"Fab", "", ErrUnknownFamily},
		{"Fable ", "", ErrUnknownFamily},
		{"Gpt", "", ErrUnknownFamily},
	} {
		b, err := tp.Boost("seat-a", model.BoostHour, tc.family, testNow)
		if !errors.Is(err, tc.err) || b.Family != tc.want {
			t.Errorf("Boost(family %q) = family %q err %v, want family %q err %v", tc.family, b.Family, err, tc.want, tc.err)
		}
	}
}

// A boost on another family replaces the boost live on the seat, which ends
// replaced with its own family, as a boost on a new span does.
func TestAFamilyBoostReplacesTheLiveOne(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	set := testNow
	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, "", set); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, model.FamilyFable, set.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, "", set.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	want := []model.BoostSpan{
		{Span: model.BoostUntilCleared, SetAt: set, Ended: set.Add(time.Hour), End: model.BoostEndReplaced},
		{Span: model.BoostUntilCleared, SetAt: set.Add(time.Hour), Ended: set.Add(2 * time.Hour), End: model.BoostEndReplaced, Family: model.FamilyFable},
	}
	live, ended := tp.boosts.seat("seat-a", set.Add(2*time.Hour))
	if live == nil || live.Family != "" || !slices.Equal(ended, want) {
		t.Fatalf("live %+v, ended %+v; want an all-models boost live and ended %+v", live, ended, want)
	}
}

// The boosts file carries a boost's family, live or ended, to the next build,
// and leaves the key out of an all-models boost.
func TestBoostFamiliesSurviveAReload(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, model.FamilyFable, testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.Boost("seat-b", model.BoostHour, model.FamilyFable, testNow.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.Boost("seat-session-only", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(tp.boostsPath())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(body), `"family":"Fable"`); n != 2 || strings.Contains(string(body), `"family":""`) {
		t.Errorf("boosts file %s: %d Fable families, want 2 and no empty one", body, n)
	}

	next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML)
	if b, ok := next.boosts.active("seat-a", testNow); !ok || b.Family != model.FamilyFable {
		t.Errorf("the next build's boost on seat-a = %+v (%v), want the Fable boost", b, ok)
	}
	if b, ok := next.boosts.active("seat-session-only", testNow); !ok || b.Family != "" {
		t.Errorf("the next build's boost on seat-session-only = %+v (%v), want the all-models boost", b, ok)
	}
	if _, ended := next.boosts.seat("seat-b", testNow); len(ended) != 1 || ended[0].Family != model.FamilyFable {
		t.Errorf("the next build's ended boosts on seat-b = %+v, want the Fable hour", ended)
	}
}

// A reset span on a Fable boost follows the seat's Fable window when the
// reading names its reset, sooner or later than the all-models weekly one,
// and otherwise the window an all-models boost follows; it ends when the
// Fable window resets early, as a Fable-only limit reset leaves it.
func TestAFamilyBoostFollowsItsFamilysReset(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	session := model.Window{Kind: model.WindowSession, Utilization: 0.3, ResetsAt: at(t, "2026-09-05T01:00:00Z"), Duration: model.SessionDuration}
	weekly := model.Window{Kind: model.WindowWeekly, Utilization: 0.4, ResetsAt: at(t, "2026-09-07T06:00:00Z"), Duration: model.WeeklyDuration}
	fable := func(reset string, util float64) model.Window {
		return model.Window{Kind: model.WindowWeeklyScoped, Scope: model.FamilyFable, Utilization: util, ResetsAt: at(t, reset), Duration: model.WeeklyDuration}
	}
	opus := model.Window{Kind: model.WindowWeeklyScoped, Scope: model.FamilyOpus, Utilization: 0.4, ResetsAt: at(t, "2026-09-06T06:00:00Z"), Duration: model.WeeklyDuration}
	tp.quota.Put(seat("seat-fable-later", testNow, session, weekly, fable("2026-09-09T06:00:00Z", 0.5)))
	tp.quota.Put(seat("seat-fable-sooner", testNow, session, weekly, fable("2026-09-05T12:00:00Z", 0.5)))
	tp.quota.Put(seat("seat-no-fable", testNow, session, weekly, opus))
	tp.quota.Put(seat("seat-no-fable-no-weekly", testNow, session, opus))
	for _, tc := range []struct {
		auth, family string
		want         time.Time
		window       string
	}{
		{"seat-fable-later", model.FamilyFable, at(t, "2026-09-09T06:00:00Z"), "weekly_scoped:Fable"},
		{"seat-fable-later", "", at(t, "2026-09-07T06:00:00Z"), "seven_day"},
		{"seat-fable-sooner", model.FamilyFable, at(t, "2026-09-05T12:00:00Z"), "weekly_scoped:Fable"},
		{"seat-no-fable", model.FamilyFable, at(t, "2026-09-07T06:00:00Z"), "seven_day"},
		{"seat-no-fable-no-weekly", model.FamilyFable, at(t, "2026-09-06T06:00:00Z"), "weekly_scoped:Opus"},
	} {
		b, err := tp.Boost(tc.auth, model.BoostReset, tc.family, testNow)
		if err != nil || !b.Until.Equal(tc.want) || b.ResetWindow != tc.window {
			t.Errorf("Boost(%s, reset, %q) = until %v window %q err %v, want until %v window %q", tc.auth, tc.family, b.Until, b.ResetWindow, err, tc.want, tc.window)
		}
		snap, _ := tp.quota.Get(tc.auth)
		if got := BoostResetAt(snap, tc.family, testNow); !got.Equal(tc.want) {
			t.Errorf("BoostResetAt(%s, %q) = %v, want %v", tc.auth, tc.family, got, tc.want)
		}
	}

	if _, err := tp.Boost("seat-fable-later", model.BoostReset, model.FamilyFable, testNow); err != nil {
		t.Fatal(err)
	}
	for i, util := range []float64{0, 0.01} {
		after := time.Duration(i+1) * 2 * time.Minute
		tp.quota.Put(seat("seat-fable-later", testNow.Add(after), session, weekly, fable("2026-09-09T06:00:00Z", util)))
		tp.endBoostsAtResets(testNow.Add(after))
	}
	live, ended := tp.boosts.seat("seat-fable-later", testNow.Add(4*time.Minute))
	cleared := testNow.Add(2 * time.Minute)
	if live != nil || len(ended) == 0 || !ended[len(ended)-1].Ended.Equal(cleared) || ended[len(ended)-1].Family != model.FamilyFable {
		t.Errorf("live %+v, ended %+v; want the Fable boost ended at the clearing, %v", live, ended, cleared)
	}
}

// A boost the file names with a family in another case loads spelled as
// model.Families spells it; one on a family the plugin does not name is
// dropped with a warning.
func TestBoostsFileFamiliesLoadAsTheRouteTakesThem(t *testing.T) {
	dir := t.TempDir()
	history := filepath.Join(dir, "history.json")
	file := `{"version":1,"boosts":[` +
		`{"auth_id":"seat-a","span":"cleared","family":"fable","set_at":"2026-09-04T19:00:00Z"},` +
		`{"auth_id":"seat-b","span":"cleared","family":"Wombat","set_at":"2026-09-04T19:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(dir, boostsFileName), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	tp := seededPlugin(t, history, testConfigYAML)
	if b, ok := tp.boosts.active("seat-a", testNow); !ok || b.Family != model.FamilyFable {
		t.Errorf("seat-a's boost = %+v (live %v), want a live %s boost", b, ok, model.FamilyFable)
	}
	if b, ok := tp.boosts.active("seat-b", testNow); ok {
		t.Errorf("seat-b's boost on an unknown family loaded: %+v", b)
	}
	var dropped []any
	for _, l := range tp.host.logs() {
		if l.Level == "warn" && strings.Contains(l.Message, "unknown model family") {
			dropped = append(dropped, l.Fields["dropped"])
		}
	}
	if !slices.Equal(dropped, []any{1.0}) {
		t.Errorf("dropped-boost warnings = %v, want one counting 1", dropped)
	}
}
