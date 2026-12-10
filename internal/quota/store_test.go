package quota

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

func sessionWindow(utilization float64) model.Window {
	return model.Window{
		Kind:        model.WindowSession,
		Utilization: utilization,
		ResetsAt:    at(21, 0),
		Duration:    model.SessionDuration,
	}
}

func weeklyWindow(utilization float64) model.Window {
	return model.Window{
		Kind:        model.WindowWeekly,
		Utilization: utilization,
		ResetsAt:    day(10, 14),
		Duration:    model.WeeklyDuration,
	}
}

func fableWindow(utilization float64) model.Window {
	return model.Window{
		Kind:        model.WindowWeeklyScoped,
		Scope:       "Fable",
		Utilization: utilization,
		ResetsAt:    day(10, 14),
		Duration:    model.WeeklyDuration,
	}
}

func endpointSnapshot(authID string, observedAt time.Time, windows ...model.Window) model.AuthSnapshot {
	return model.AuthSnapshot{
		AuthID:     authID,
		AuthIndex:  "0",
		Label:      authID + " label",
		Windows:    windows,
		ObservedAt: observedAt,
		Source:     model.SourceUsageEndpoint,
	}
}

func mustGet(t *testing.T, s *Store, authID string) model.AuthSnapshot {
	t.Helper()
	snap, ok := s.Get(authID)
	if !ok {
		t.Fatalf("no snapshot for %q", authID)
	}
	return snap
}

func utilizationOf(t *testing.T, snap model.AuthSnapshot, kind model.WindowKind, scope string) float64 {
	t.Helper()
	w, ok := snap.Window(kind, scope)
	if !ok {
		t.Fatalf("no %s/%q window in %+v", kind, scope, snap.Windows)
	}
	return w.Utilization
}

func TestStorePutAndGet(t *testing.T) {
	s := NewStore()
	if _, ok := s.Get("missing"); ok {
		t.Error("Get reported a snapshot for an unknown credential")
	}

	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5), weeklyWindow(0.1)))
	snap := mustGet(t, s, "auth-1")
	if len(snap.Windows) != 2 {
		t.Fatalf("windows = %+v, want 2", snap.Windows)
	}
	if snap.Source != model.SourceUsageEndpoint || !snap.ObservedAt.Equal(testNow) {
		t.Errorf("snapshot = %+v", snap)
	}

	s.Put(model.AuthSnapshot{ObservedAt: testNow, Windows: []model.Window{sessionWindow(0.9)}})
	if len(s.All()) != 1 {
		t.Errorf("a snapshot with no auth id was stored: %+v", s.All())
	}
}

func TestStorePutReplacesTheWindowSetWholesale(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5), weeklyWindow(0.1), fableWindow(0.2)))

	later := testNow.Add(2 * time.Minute)
	s.Put(endpointSnapshot("auth-1", later, sessionWindow(0.6)))

	snap := mustGet(t, s, "auth-1")
	if len(snap.Windows) != 1 {
		t.Fatalf("windows = %+v, want only the session window", snap.Windows)
	}
	if got := utilizationOf(t, snap, model.WindowSession, ""); got != 0.6 {
		t.Errorf("session utilization = %v, want 0.6", got)
	}
	if !snap.ObservedAt.Equal(later) {
		t.Errorf("observed_at = %v, want %v", snap.ObservedAt, later)
	}
}

// TestStorePutEndsTheRefusalOfAWindowItDrops covers a plan dropping its
// 5-hour limit while the provider refuses that window: the read with no
// 5-hour window ends the refusal as cleared, a header reading older than the
// latest such read cannot bring the window back, and a newer one can.
func TestStorePutEndsTheRefusalOfAWindowItDrops(t *testing.T) {
	s := NewStore()
	full := sessionWindow(1)
	full.Status = model.StatusRejected
	s.Put(endpointSnapshot("auth-1", testNow, full, weeklyWindow(0.3)))
	s.RecordRefusals("auth-1", []model.Window{full}, testNow, testNow)

	read := testNow.Add(time.Hour)
	s.Put(endpointSnapshot("auth-1", read, weeklyWindow(0.31)))
	s.Put(endpointSnapshot("auth-1", read.Add(2*time.Minute), weeklyWindow(0.31)))
	s.MergeHeaders("auth-1", []model.Window{full}, read.Add(time.Minute))

	if snap := mustGet(t, s, "auth-1"); len(snap.Windows) != 1 {
		t.Fatalf("windows = %+v, want only the weekly window", snap.Windows)
	}
	var locks []model.Lock
	for _, h := range s.History("auth-1", 1, read) {
		if h.Kind == model.WindowSession {
			locks = h.Locks
		}
	}
	if len(locks) != 1 || locks[0].End != model.LockEndCleared || locks[0].To != read.Unix() || locks[0].Expected != at(21, 0).Unix() {
		t.Fatalf("session locks = %+v, want the refusal ended as cleared at the read", locks)
	}

	s.MergeHeaders("auth-1", []model.Window{sessionWindow(0.1)}, read.Add(3*time.Minute))
	if got := utilizationOf(t, mustGet(t, s, "auth-1"), model.WindowSession, ""); got != 0.1 {
		t.Errorf("session utilization = %v, want the newer header's 0.1", got)
	}
}

// TestStorePutEndsADroppedWindowsRefusalAfterAFamilyReadOrARestart covers a
// read carrying only a family cap between the read that reported the 5-hour
// window and the one that drops it, and a restart there, the history file's
// reading made live by Restore or taken over by the next read.
func TestStorePutEndsADroppedWindowsRefusalAfterAFamilyReadOrARestart(t *testing.T) {
	full := sessionWindow(1)
	full.Status = model.StatusRejected
	refused := func() *Store {
		s := NewStore()
		s.Put(endpointSnapshot("auth-1", testNow, full, weeklyWindow(0.3)))
		s.RecordRefusals("auth-1", []model.Window{full}, testNow, testNow)
		return s
	}
	reload := func(t *testing.T, s *Store) *Store {
		path := filepath.Join(t.TempDir(), "history.json")
		if err := s.SaveHistory(path, testNow.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		out := NewStore()
		if err := out.LoadHistory(path, testNow.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		return out
	}
	read := testNow.Add(time.Hour)

	for _, tc := range []struct {
		name   string
		before func(t *testing.T) *Store
	}{
		{"family read", func(*testing.T) *Store {
			s := refused()
			s.Put(endpointSnapshot("auth-1", testNow.Add(time.Minute), fableWindow(0.2)))
			return s
		}},
		{"restored", func(t *testing.T) *Store {
			s := reload(t, refused())
			s.Restore(map[string]struct{}{"auth-1": {}})
			return s
		}},
		{"not restored", func(t *testing.T) *Store { return reload(t, refused()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.before(t)
			s.Put(endpointSnapshot("auth-1", read, weeklyWindow(0.31)))
			var locks []model.Lock
			for _, h := range s.History("auth-1", 1, read) {
				if h.Kind == model.WindowSession {
					locks = h.Locks
				}
			}
			if len(locks) != 1 || locks[0].End != model.LockEndCleared || locks[0].To != read.Unix() {
				t.Errorf("session locks = %+v, want the refusal ended as cleared at the read", locks)
			}
		})
	}
}

// TestStorePutKeepsARefusalAReadDoesNotSettle covers reads that do not settle
// a refusal: one carrying only a family cap leaves a refusal of the 5-hour
// window running, and one omitting a weekly window only the headers reported,
// as on a seat whose usage read has no weekly window, leaves that window's.
func TestStorePutKeepsARefusalAReadDoesNotSettle(t *testing.T) {
	s := NewStore()
	full := sessionWindow(1)
	full.Status = model.StatusRejected
	s.Put(endpointSnapshot("auth-1", testNow, full, weeklyWindow(0.3)))
	s.RecordRefusals("auth-1", []model.Window{full}, testNow, testNow)
	s.Put(endpointSnapshot("auth-1", testNow.Add(time.Minute), fableWindow(0.2)))

	s.Put(endpointSnapshot("auth-2", testNow, sessionWindow(0.4), fableWindow(0.2)))
	refuse(s, "auth-2", weeklyRefusal(day(10, 14)), testNow.Add(time.Minute), testNow.Add(time.Minute))
	s.Put(endpointSnapshot("auth-2", testNow.Add(2*time.Minute), sessionWindow(0.4), fableWindow(0.2)))

	for _, tc := range []struct {
		id   string
		kind model.WindowKind
	}{{"auth-1", model.WindowSession}, {"auth-2", model.WindowWeekly}} {
		var locks []model.Lock
		for _, h := range s.History(tc.id, 1, testNow.Add(2*time.Minute)) {
			if h.Kind == tc.kind {
				locks = h.Locks
			}
		}
		if len(locks) != 1 || locks[0].End != "" {
			t.Errorf("%s %s locks = %+v, want the refusal still running", tc.id, tc.kind, locks)
		}
	}
}

// TestStorePutKeepsADroppedWindowFromAnOlderHeader covers a header reading
// that lands after the read dropping its window but was taken before a
// newer header the store already holds: it cannot bring the window back.
func TestStorePutKeepsADroppedWindowFromAnOlderHeader(t *testing.T) {
	s := NewStore()
	read := testNow.Add(time.Hour)
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.4), weeklyWindow(0.3)))
	s.MergeHeaders("auth-1", []model.Window{sessionWindow(0.5)}, read.Add(time.Minute))
	s.Put(endpointSnapshot("auth-1", read, weeklyWindow(0.31)))
	s.MergeHeaders("auth-1", []model.Window{sessionWindow(0.45)}, read.Add(30*time.Second))

	if snap := mustGet(t, s, "auth-1"); len(snap.Windows) != 1 || snap.Windows[0].Kind != model.WindowWeekly {
		t.Fatalf("windows = %+v, want only the weekly window", snap.Windows)
	}
}

func TestStorePutWithAnErrorRetainsPriorReadings(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5), weeklyWindow(0.1)))

	failed := model.AuthSnapshot{
		AuthID:     "auth-1",
		ObservedAt: testNow.Add(2 * time.Minute),
		Source:     model.SourceUsageEndpoint,
		Err:        "quota: transport: request failed",
	}
	s.Put(failed)

	snap := mustGet(t, s, "auth-1")
	if snap.Err != failed.Err {
		t.Errorf("err = %q, want %q", snap.Err, failed.Err)
	}
	if len(snap.Windows) != 2 {
		t.Fatalf("windows = %+v, want the prior two", snap.Windows)
	}
	if got := utilizationOf(t, snap, model.WindowSession, ""); got != 0.5 {
		t.Errorf("session utilization = %v, want the prior 0.5", got)
	}
	if !snap.ObservedAt.Equal(testNow) {
		t.Errorf("observed_at = %v, want the prior %v: a failure observes nothing", snap.ObservedAt, testNow)
	}
	if snap.Label != "auth-1 label" {
		t.Errorf("label = %q, want the prior label", snap.Label)
	}

	// A later success clears the error and re-establishes the window set.
	s.Put(endpointSnapshot("auth-1", testNow.Add(4*time.Minute), sessionWindow(0.7)))
	if snap := mustGet(t, s, "auth-1"); snap.Err != "" {
		t.Errorf("err = %q, want cleared by a successful read", snap.Err)
	}
}

// TestStorePutKeepsResetGrantsUntilTheNextRead covers the grants a usage
// read reports: a failed read and a header merge keep them, and the next
// successful read replaces them, with nil when it reports none.
func TestStorePutKeepsResetGrantsUntilTheNextRead(t *testing.T) {
	s := NewStore()
	read := endpointSnapshot("auth-1", testNow, sessionWindow(0.5), weeklyWindow(0.1))
	read.Resets = &model.ResetGrants{Grants: []model.ResetGrant{{ID: "g1", Type: model.ResetTypeFull, Left: 1}}}
	s.Put(read)

	s.Put(model.AuthSnapshot{AuthID: "auth-1", ObservedAt: testNow.Add(time.Minute), Source: model.SourceUsageEndpoint, Err: "quota: transport: request failed"})
	s.MergeHeaders("auth-1", []model.Window{sessionWindow(0.6)}, testNow.Add(2*time.Minute))
	if got := mustGet(t, s, "auth-1").Resets; got == nil || len(got.Grants) != 1 || got.Grants[0].ID != "g1" {
		t.Errorf("resets after a failed read and a header merge = %+v, want the prior grant g1", got)
	}

	s.Put(endpointSnapshot("auth-1", testNow.Add(3*time.Minute), sessionWindow(0.7), weeklyWindow(0.2)))
	if got := mustGet(t, s, "auth-1").Resets; got != nil {
		t.Errorf("resets after a read reporting none = %+v, want nil", got)
	}
}

// TestStorePutKeepsAWindowTheStoreSawMoreRecently covers the fetch that
// overlaps a merge: the endpoint read observes the credential before the header
// reading does, so the window the merge already advanced stays put and a merge
// older than it is still refused afterwards.
func TestStorePutKeepsAWindowTheStoreSawMoreRecently(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5), weeklyWindow(0.1)))

	merged := testNow.Add(30 * time.Second)
	s.MergeHeaders("auth-1", []model.Window{sessionWindow(0.9)}, merged)

	// The fetch went out before the merge landed and reports what it saw then.
	s.Put(endpointSnapshot("auth-1", testNow.Add(10*time.Second), sessionWindow(0.4), weeklyWindow(0.2)))

	snap := mustGet(t, s, "auth-1")
	if got := utilizationOf(t, snap, model.WindowSession, ""); got != 0.9 {
		t.Errorf("session utilization = %v, want the newer merged 0.9", got)
	}
	if got := utilizationOf(t, snap, model.WindowWeekly, ""); got != 0.2 {
		t.Errorf("weekly utilization = %v, want the endpoint's 0.2", got)
	}
	if !snap.ObservedAt.Equal(merged) {
		t.Errorf("observed_at = %v, want the newest window's %v", snap.ObservedAt, merged)
	}

	s.MergeHeaders("auth-1", []model.Window{sessionWindow(0.2)}, testNow.Add(20*time.Second))
	if got := utilizationOf(t, mustGet(t, s, "auth-1"), model.WindowSession, ""); got != 0.9 {
		t.Errorf("session utilization = %v, want the merge older than the reading to be refused", got)
	}
}

func TestStorePutCarriesTheErrorCategory(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5)))
	s.Put(model.AuthSnapshot{
		AuthID:      "auth-1",
		ObservedAt:  testNow.Add(time.Minute),
		Source:      model.SourceUsageEndpoint,
		Err:         "quota: auth (http 401): credential rejected",
		ErrCategory: string(CategoryAuth),
	})

	snap := mustGet(t, s, "auth-1")
	if snap.ErrCategory != string(CategoryAuth) {
		t.Errorf("err_category = %q, want %q", snap.ErrCategory, CategoryAuth)
	}
	if len(snap.Windows) != 1 {
		t.Errorf("windows = %+v, want the prior reading retained", snap.Windows)
	}

	s.Put(endpointSnapshot("auth-1", testNow.Add(2*time.Minute), sessionWindow(0.6)))
	if snap := mustGet(t, s, "auth-1"); snap.ErrCategory != "" {
		t.Errorf("err_category = %q, want cleared by a successful read", snap.ErrCategory)
	}
}

func TestStorePutWithAnErrorForAnUnknownCredential(t *testing.T) {
	s := NewStore()
	s.Put(model.AuthSnapshot{
		AuthID:     "auth-1",
		ObservedAt: testNow,
		Source:     model.SourceUsageEndpoint,
		Err:        "quota: auth (http 401): credential rejected",
	})

	snap := mustGet(t, s, "auth-1")
	if snap.Err == "" {
		t.Error("err was dropped, so a credential that never read would look absent")
	}
	if len(snap.Windows) != 0 {
		t.Errorf("windows = %+v, want none", snap.Windows)
	}
}

func TestStorePutInheritsIdentityFromThePriorEntry(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5)))
	s.Put(model.AuthSnapshot{
		AuthID:     "auth-1",
		ObservedAt: testNow.Add(time.Minute),
		Source:     model.SourceUsageEndpoint,
		Windows:    []model.Window{sessionWindow(0.6)},
	})

	snap := mustGet(t, s, "auth-1")
	if snap.AuthIndex != "0" || snap.Label != "auth-1 label" {
		t.Errorf("identity = (%q,%q), want it carried over", snap.AuthIndex, snap.Label)
	}
}

func TestStoreMergeHeadersLeavesUntouchedWindowsIntact(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5), weeklyWindow(0.1), fableWindow(0.2)))

	observed := testNow.Add(90 * time.Second)
	s.MergeHeaders("auth-1", []model.Window{{
		Kind:        model.WindowSession,
		Utilization: 0.72,
		ResetsAt:    at(21, 0),
		Duration:    model.SessionDuration,
		Status:      model.StatusAllowedWarning,
	}}, observed)

	snap := mustGet(t, s, "auth-1")
	if len(snap.Windows) != 3 {
		t.Fatalf("windows = %+v, want all three retained", snap.Windows)
	}
	if got := utilizationOf(t, snap, model.WindowSession, ""); got != 0.72 {
		t.Errorf("session utilization = %v, want the merged 0.72", got)
	}
	if got := utilizationOf(t, snap, model.WindowWeekly, ""); got != 0.1 {
		t.Errorf("weekly utilization = %v, want the endpoint's 0.1", got)
	}
	if got := utilizationOf(t, snap, model.WindowWeeklyScoped, "Fable"); got != 0.2 {
		t.Errorf("fable utilization = %v, want the endpoint's 0.2", got)
	}
	if session, _ := snap.Window(model.WindowSession, ""); session.Status != model.StatusAllowedWarning {
		t.Errorf("session status = %q, want the merged one", session.Status)
	}
	if !snap.ObservedAt.Equal(observed) {
		t.Errorf("observed_at = %v, want it advanced to %v", snap.ObservedAt, observed)
	}
	if snap.Source != model.SourceUsageEndpoint {
		t.Errorf("source = %q, want the endpoint read that still covers the other windows", snap.Source)
	}
}

// TestStoreMergeHeadersKeepsWhatTheHeadersDoNotReport covers the merge that
// decides eligibility: the response headers carry no severity and need not
// carry a status, and a reading that lacks them must not clear a provider
// verdict the usage endpoint established.
func TestStoreMergeHeadersKeepsWhatTheHeadersDoNotReport(t *testing.T) {
	blocked := sessionWindow(1.0)
	blocked.Severity = model.SeverityCritical
	blocked.Status = model.StatusRejected

	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, blocked))
	s.MergeHeaders("auth-1", []model.Window{sessionWindow(0.99)}, testNow.Add(time.Minute))

	session, ok := mustGet(t, s, "auth-1").Window(model.WindowSession, "")
	if !ok {
		t.Fatal("no session window")
	}
	if session.Utilization != 0.99 {
		t.Errorf("utilization = %v, want the merged 0.99", session.Utilization)
	}
	if session.Severity != model.SeverityCritical {
		t.Errorf("severity = %q, want the endpoint's %q", session.Severity, model.SeverityCritical)
	}
	if session.Status != model.StatusRejected {
		t.Errorf("status = %q, want the endpoint's %q", session.Status, model.StatusRejected)
	}
	if !session.Blocking() {
		t.Error("a merge erased the provider's refusal")
	}
}

// TestStoreMergeHeadersKeepsTheResetAReadingLacks covers a header reading whose
// reset was missing or out of range: the window keeps its place on the pace
// curve rather than losing it.
func TestStoreMergeHeadersKeepsTheResetAReadingLacks(t *testing.T) {
	stored := sessionWindow(0.5)
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, stored))

	noReset := sessionWindow(0.6)
	noReset.ResetsAt = time.Time{}
	s.MergeHeaders("auth-1", []model.Window{noReset}, testNow.Add(time.Minute))
	session, _ := mustGet(t, s, "auth-1").Window(model.WindowSession, "")
	if session.Utilization != 0.6 {
		t.Errorf("utilization = %v, want the merged 0.6", session.Utilization)
	}
	if !session.ResetsAt.Equal(stored.ResetsAt) {
		t.Errorf("resets at %v, want the stored %v", session.ResetsAt, stored.ResetsAt)
	}

	moved := sessionWindow(0.1)
	moved.ResetsAt = stored.ResetsAt.Add(5 * time.Hour)
	s.MergeHeaders("auth-1", []model.Window{moved}, testNow.Add(2*time.Minute))
	if session, _ := mustGet(t, s, "auth-1").Window(model.WindowSession, ""); !session.ResetsAt.Equal(moved.ResetsAt) {
		t.Errorf("resets at %v, want the reading's %v", session.ResetsAt, moved.ResetsAt)
	}
}

func TestStoreMergeHeadersLeavesOneActiveWindow(t *testing.T) {
	active := sessionWindow(0.5)
	active.Active = true

	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, active, weeklyWindow(0.1), fableWindow(0.2)))

	promoted := weeklyWindow(0.3)
	promoted.Active = true
	s.MergeHeaders("auth-1", []model.Window{promoted}, testNow.Add(time.Minute))

	snap := mustGet(t, s, "auth-1")
	var activeKinds []model.WindowKind
	for _, w := range snap.Windows {
		if w.Active {
			activeKinds = append(activeKinds, w.Kind)
		}
	}
	if len(activeKinds) != 1 || activeKinds[0] != model.WindowWeekly {
		t.Errorf("active windows = %v, want only %s", activeKinds, model.WindowWeekly)
	}
}

func TestStoreMergeHeadersAppendsAnUnseenWindow(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5), weeklyWindow(0.1)))
	s.MergeHeaders("auth-1", []model.Window{fableWindow(0.44)}, testNow.Add(time.Minute))

	snap := mustGet(t, s, "auth-1")
	if len(snap.Windows) != 3 {
		t.Fatalf("windows = %+v, want the merged one appended", snap.Windows)
	}
	if got := utilizationOf(t, snap, model.WindowWeeklyScoped, "Fable"); got != 0.44 {
		t.Errorf("fable utilization = %v, want 0.44", got)
	}
}

func TestStoreMergeHeadersCreatesAnEntryForAnUnknownCredential(t *testing.T) {
	s := NewStore()
	s.MergeHeaders("auth-9", []model.Window{sessionWindow(0.3)}, testNow)

	snap := mustGet(t, s, "auth-9")
	if snap.Source != model.SourceResponseHeaders {
		t.Errorf("source = %q, want %q", snap.Source, model.SourceResponseHeaders)
	}
	if !snap.ObservedAt.Equal(testNow) {
		t.Errorf("observed_at = %v, want %v", snap.ObservedAt, testNow)
	}
	if got := utilizationOf(t, snap, model.WindowSession, ""); got != 0.3 {
		t.Errorf("session utilization = %v, want 0.3", got)
	}
}

func TestStoreMergeHeadersDropsAStaleObservation(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5)))

	fresh := testNow.Add(2 * time.Minute)
	s.MergeHeaders("auth-1", []model.Window{sessionWindow(0.8)}, fresh)
	s.MergeHeaders("auth-1", []model.Window{sessionWindow(0.1)}, testNow.Add(time.Minute))

	snap := mustGet(t, s, "auth-1")
	if got := utilizationOf(t, snap, model.WindowSession, ""); got != 0.8 {
		t.Errorf("session utilization = %v, want the newer 0.8", got)
	}
	if !snap.ObservedAt.Equal(fresh) {
		t.Errorf("observed_at = %v, want %v", snap.ObservedAt, fresh)
	}
}

func TestStoreMergeHeadersIgnoresEmptyInput(t *testing.T) {
	s := NewStore()
	s.MergeHeaders("", []model.Window{sessionWindow(0.3)}, testNow)
	s.MergeHeaders("auth-1", nil, testNow)
	if got := s.All(); len(got) != 0 {
		t.Errorf("All = %+v, want empty", got)
	}
}

// TestEndpointThenHeaderReadingUpdatesTheFableWindow runs both parsers into one
// store. The endpoint spells the family off scope.model.display_name and the
// headers spell it off the 7d_oi suffix; the two must land on one identity, so
// the second reading updates the Fable window instead of adding a second one.
func TestEndpointThenHeaderReadingUpdatesTheFableWindow(t *testing.T) {
	windows, err := ParseUsagePayload(fixture(t, "usage_late_week.json"), testNow)
	if err != nil {
		t.Fatalf("ParseUsagePayload: %v", err)
	}

	s := NewStore()
	s.Put(model.AuthSnapshot{
		AuthID:     "auth-1",
		Windows:    windows,
		ObservedAt: testNow,
		Source:     model.SourceUsageEndpoint,
	})

	later := testNow.Add(time.Minute)
	s.MergeHeaders("auth-1", ParseResponseHeaders(map[string][]string{
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization": {"0.71"},
		"Anthropic-Ratelimit-Unified-7d_oi-Reset":       {epochDay(8, 9)},
	}, later), later)

	snap := mustGet(t, s, "auth-1")
	scoped := 0
	for _, w := range snap.Windows {
		if w.Kind == model.WindowWeeklyScoped {
			scoped++
		}
	}
	if scoped != 1 {
		t.Fatalf("scoped windows = %d in %+v, want the endpoint's one updated", scoped, snap.Windows)
	}

	fable, _ := snap.Window(model.WindowWeeklyScoped, model.FamilyFable)
	if fable.Utilization != 0.71 {
		t.Errorf("fable utilization = %v, want the merged 0.71", fable.Utilization)
	}
	if fable.Severity != model.SeverityWarning {
		t.Errorf("fable severity = %q, want the endpoint's %q", fable.Severity, model.SeverityWarning)
	}
}

func TestStoreHandsBackCopies(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5)))

	snap := mustGet(t, s, "auth-1")
	snap.Windows[0].Utilization = 99
	if got := utilizationOf(t, mustGet(t, s, "auth-1"), model.WindowSession, ""); got != 0.5 {
		t.Errorf("session utilization = %v, want the stored 0.5", got)
	}

	merged := []model.Window{fableWindow(0.2)}
	s.MergeHeaders("auth-1", merged, testNow.Add(time.Minute))
	merged[0].Utilization = 99
	if got := utilizationOf(t, mustGet(t, s, "auth-1"), model.WindowWeeklyScoped, "Fable"); got != 0.2 {
		t.Errorf("fable utilization = %v, want the stored 0.2", got)
	}
}

func TestStoreAllIsOrderedByAuthID(t *testing.T) {
	s := NewStore()
	for _, id := range []string{"delta", "alpha", "charlie", "bravo"} {
		s.Put(endpointSnapshot(id, testNow, sessionWindow(0.1)))
	}

	want := []string{"alpha", "bravo", "charlie", "delta"}
	for attempt := 0; attempt < 5; attempt++ {
		got := s.All()
		if len(got) != len(want) {
			t.Fatalf("All returned %d snapshots, want %d", len(got), len(want))
		}
		for i := range want {
			if got[i].AuthID != want[i] {
				t.Fatalf("All()[%d] = %q, want %q", i, got[i].AuthID, want[i])
			}
		}
	}
}

func TestStorePrune(t *testing.T) {
	s := NewStore()
	for _, id := range []string{"auth-1", "auth-2", "auth-3"} {
		s.Put(endpointSnapshot(id, testNow, sessionWindow(0.1)))
	}

	s.Prune(map[string]struct{}{"auth-1": {}, "auth-3": {}})
	got := s.All()
	if len(got) != 2 || got[0].AuthID != "auth-1" || got[1].AuthID != "auth-3" {
		t.Fatalf("All = %+v, want auth-1 and auth-3", got)
	}

	s.Prune(nil)
	if got := s.All(); len(got) != 0 {
		t.Errorf("All = %+v, want empty after pruning to nothing", got)
	}
}

// TestStoreConcurrentAccess is the -race target: the pick path reads while the
// poll loop writes and the host's credential list changes underneath both.
func TestStoreConcurrentAccess(t *testing.T) {
	s := NewStore()
	ids := []string{"auth-1", "auth-2", "auth-3", "auth-4"}
	keep := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		keep[id] = struct{}{}
	}

	const rounds = 200
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(4)

		go func(id string) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				observed := testNow.Add(time.Duration(i) * time.Second)
				s.Put(endpointSnapshot(id, observed, sessionWindow(float64(i%100)/100), weeklyWindow(0.1)))
				if i%7 == 0 {
					s.Put(model.AuthSnapshot{
						AuthID:     id,
						ObservedAt: observed,
						Source:     model.SourceUsageEndpoint,
						Err:        fmt.Sprintf("quota: transport: round %d", i),
					})
				}
			}
		}(id)

		go func(id string) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				s.MergeHeaders(id, []model.Window{
					sessionWindow(float64(i%50) / 100),
					fableWindow(float64(i%25) / 100),
				}, testNow.Add(time.Duration(i)*time.Second))
			}
		}(id)

		go func(id string) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				if snap, ok := s.Get(id); ok {
					for _, w := range snap.Windows {
						_ = w.Elapsed(testNow)
					}
				}
			}
		}(id)

		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				for _, snap := range s.All() {
					_ = snap.Stale(testNow, time.Minute)
				}
				if i%13 == 0 {
					s.Prune(keep)
				}
			}
		}()
	}
	wg.Wait()

	if got := s.All(); len(got) != len(ids) {
		t.Fatalf("All returned %d snapshots, want %d", len(got), len(ids))
	}
}

// A failed first fetch leaves an entry with no window. Headers merged into it
// are the only reading the seat has, so the snapshot names them as its source:
// a header reading holds only the windows a request touched.
func TestHeadersMergedAfterAFailedFirstFetchAreAHeaderReading(t *testing.T) {
	s := NewStore()
	s.Put(model.AuthSnapshot{AuthID: "auth-1", ObservedAt: testNow, Source: model.SourceUsageEndpoint, Err: "timeout"})
	s.MergeHeaders("auth-1", []model.Window{sessionWindow(0.4)}, testNow.Add(time.Minute))

	snap := mustGet(t, s, "auth-1")
	if snap.Source != model.SourceResponseHeaders {
		t.Fatalf("source = %q, want %q for windows only headers reported", snap.Source, model.SourceResponseHeaders)
	}

	s.Put(endpointSnapshot("auth-1", testNow.Add(2*time.Minute), sessionWindow(0.5), weeklyWindow(0.1)))
	if snap := mustGet(t, s, "auth-1"); snap.Source != model.SourceUsageEndpoint {
		t.Fatalf("source after a successful fetch = %q, want %q", snap.Source, model.SourceUsageEndpoint)
	}
}

// A window's reset is the first cycle opening at or under ResetLevel after
// since: an early clearing once a second reading confirms it, or the window
// rolling onto its next reset. A fall that leaves the window above
// ResetLevel is a give-back, not a reset.
func TestResetSince(t *testing.T) {
	s := NewStore()
	put := func(at time.Time, util float64, resets time.Time) {
		s.Put(endpointSnapshot("auth-1", at, model.Window{Kind: model.WindowWeekly, Utilization: util, ResetsAt: resets, Duration: model.WeeklyDuration}))
	}
	resets, next := day(10, 14), day(17, 14)
	put(testNow, 0.6, resets)
	put(testNow.Add(2*time.Minute), 0.4, resets)
	put(testNow.Add(4*time.Minute), 0.41, resets)
	if at, ok := s.ResetSince("auth-1", "seven_day", testNow.Add(-time.Hour)); ok {
		t.Errorf("give-back to 40%% read as a reset at %v", at)
	}

	put(testNow.Add(6*time.Minute), 0.01, resets)
	if at, ok := s.ResetSince("auth-1", "seven_day", testNow.Add(-time.Hour)); ok {
		t.Errorf("one low reading read as a reset at %v before a second confirmed it", at)
	}
	put(testNow.Add(8*time.Minute), 0.02, resets)
	cleared := testNow.Add(6 * time.Minute)
	if at, ok := s.ResetSince("auth-1", "seven_day", testNow.Add(-time.Hour)); !ok || !at.Equal(cleared) {
		t.Errorf("ResetSince after an early clearing = %v, %v, want %v", at, ok, cleared)
	}
	if at, ok := s.ResetSince("auth-1", "five_hour", testNow.Add(-time.Hour)); ok {
		t.Errorf("a window the seat never read reset at %v", at)
	}

	put(resets.Add(time.Minute), 0.0, next)
	if at, ok := s.ResetSince("auth-1", "seven_day", cleared); !ok || !at.Equal(resets.Add(time.Minute)) {
		t.Errorf("ResetSince after the clearing = %v, %v, want the roll at %v", at, ok, resets.Add(time.Minute))
	}
	if at, ok := s.ResetSince("auth-1", "seven_day", resets.Add(time.Minute)); ok {
		t.Errorf("ResetSince after the roll = %v, want none", at)
	}
}

// A cycle opening on a reset that had passed when the span began is no reset
// after it: a weekly reset the reading still named as passed, whether the
// next reading rolls onto the next week at once or the provider stamps the
// expired reset for a few minutes first. A clearing whose first fallen
// reading came before since started before it, even when a later, lower
// reading opens its cycle.
func TestResetSinceSkipsAResetBeforeSince(t *testing.T) {
	weekly := func(util float64, resets time.Time) model.Window {
		return model.Window{Kind: model.WindowWeekly, Utilization: util, ResetsAt: resets, Duration: model.WeeklyDuration}
	}
	reset := day(10, 14)
	next := reset.Add(model.WeeklyDuration)

	rolled := NewStore()
	rolled.Put(endpointSnapshot("auth-1", reset.Add(-time.Hour), weekly(0.6, reset)))
	rolled.Put(endpointSnapshot("auth-1", reset.Add(3*time.Minute), weekly(0, next)))
	if at, ok := rolled.ResetSince("auth-1", "seven_day", reset.Add(time.Minute)); ok {
		t.Errorf("a roll onto the week after a reset passed before since read as a reset at %v", at)
	}

	stamped := NewStore()
	stamped.Put(endpointSnapshot("auth-1", reset.Add(-time.Hour), weekly(0.6, reset)))
	stamped.Put(endpointSnapshot("auth-1", reset.Add(3*time.Minute), weekly(0, reset)))
	stamped.Put(endpointSnapshot("auth-1", reset.Add(6*time.Minute), weekly(0.01, next)))
	if at, ok := stamped.ResetSince("auth-1", "seven_day", reset.Add(4*time.Minute)); ok {
		t.Errorf("the real reset stamped after an expired one read as a reset at %v", at)
	}

	fell := NewStore()
	fell.Put(endpointSnapshot("auth-1", testNow, weekly(0.6, reset)))
	fell.Put(endpointSnapshot("auth-1", testNow.Add(2*time.Minute), weekly(0.12, reset)))
	fell.Put(endpointSnapshot("auth-1", testNow.Add(4*time.Minute), weekly(0.03, reset)))
	if at, ok := fell.ResetSince("auth-1", "seven_day", testNow.Add(3*time.Minute)); ok {
		t.Errorf("a clearing first seen before since read as a reset after it, at %v", at)
	}
	if at, ok := fell.ResetSince("auth-1", "seven_day", testNow.Add(time.Minute)); !ok || !at.Equal(testNow.Add(2*time.Minute)) {
		t.Errorf("ResetSince = %v, %v, want the first fallen reading at %v", at, ok, testNow.Add(2*time.Minute))
	}
}

// A clearing's first fallen reading outlives a restart, so a clearing first
// seen before since stays no reset after it once the history is written to
// its file and read back.
func TestResetSinceKeepsAClearingsFallAcrossARestart(t *testing.T) {
	weekly := func(util float64) model.Window {
		return model.Window{Kind: model.WindowWeekly, Utilization: util, ResetsAt: day(10, 14), Duration: model.WeeklyDuration}
	}
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, weekly(0.6)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(2*time.Minute), weekly(0.12)))
	since := testNow.Add(3 * time.Minute)
	s.Put(endpointSnapshot("auth-1", testNow.Add(4*time.Minute), weekly(0.03)))

	loaded := testNow.Add(10 * time.Minute)
	file, err := json.Marshal(s.ExportHistory(loaded))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string][]model.WindowHistory
	if err := json.Unmarshal(file, &saved); err != nil {
		t.Fatal(err)
	}
	r := NewStore()
	r.ImportHistory(saved, loaded)
	r.Put(endpointSnapshot("auth-1", loaded, weekly(0.03)))
	if at, ok := r.ResetSince("auth-1", "seven_day", since); ok {
		t.Errorf("after a restart, a clearing first seen before since read as a reset after it, at %v", at)
	}
	if at, ok := r.ResetSince("auth-1", "seven_day", testNow.Add(time.Minute)); !ok || !at.Equal(testNow.Add(2*time.Minute)) {
		t.Errorf("after a restart, ResetSince = %v, %v, want the first fallen reading at %v", at, ok, testNow.Add(2*time.Minute))
	}
}
