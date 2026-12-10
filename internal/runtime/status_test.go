package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

func TestStatusFillsEveryField(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.registerManagement(t)
	pollFixture(t, tp)
	if err := tp.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	tp.pick(t, pickRequest(fableModel, "k1", "claude-a.json", "claude-b.json"))
	tp.pick(t, pickRequest(fableModel, "k2", "claude-a.json", "claude-b.json"))
	tp.callOK(t, MethodUsageHandle, mustJSON(t, UsageRecord{
		AuthID: "claude-a.json", Model: fableModel,
		Detail: UsageDetail{InputTokens: 10, CacheReadTokens: 900, CacheCreationTokens: 90},
	}), nil)

	later := testNow.Add(time.Minute)
	status := tp.Status(later, "")

	if !status.Now.Equal(later) {
		t.Errorf("Now = %v", status.Now)
	}
	if status.Plugin.Name != "claude-seat-pacer" || status.Plugin.Version == "" || status.Plugin.HostSchemaVersion != 4 || !status.Plugin.StartedAt.Equal(testNow) {
		t.Errorf("Plugin = %+v", status.Plugin)
	}
	if !status.Config.Enabled || status.Config.Pace.LandingTarget != 1.10 {
		t.Errorf("Config = %+v, want the live config", status.Config)
	}
	if status.Model != fableModel {
		t.Errorf("Model = %q, want the most recently routed model", status.Model)
	}
	if len(status.Auths) != 4 {
		t.Fatalf("Auths = %d rows", len(status.Auths))
	}
	rows := make(map[string]model.AuthStatus)
	for _, row := range status.Auths {
		rows[row.AuthID] = row
	}
	a := rows["claude-a.json"]
	if a.Label != "a@example.com" || a.Provider != "claude" || a.Priority != 3 || a.HostStatus != "active" {
		t.Errorf("row a = label %q provider %q priority %d status %q", a.Label, a.Provider, a.Priority, a.HostStatus)
	}
	if a.Name != "claude-a.json" || a.Email != "a@example.com" {
		t.Errorf("row a = name %q email %q, want the host's file name and address", a.Name, a.Email)
	}
	if len(a.Snapshot.Windows) == 0 || a.Snapshot.Source != model.SourceUsageEndpoint {
		t.Errorf("row a snapshot = %+v", a.Snapshot)
	}
	if !a.Score.Eligible || len(a.Score.Windows) == 0 {
		t.Errorf("row a score = %+v, want an eligible pace evaluation", a.Score)
	}
	if a.Cache.Requests != 1 || a.Cache.CacheReadTokens != 900 {
		t.Errorf("row a cache = %+v", a.Cache)
	}
	if rows["claude-a.json"].Bindings+rows["claude-b.json"].Bindings != 2 {
		t.Errorf("bindings per row = a %d b %d, want two in total", rows["claude-a.json"].Bindings, rows["claude-b.json"].Bindings)
	}
	if off := rows["claude-off.json"]; off.HostStatus != "disabled" || off.Score.Eligible || off.Score.Reason != model.ReasonNotCandidate {
		t.Errorf("disabled row = %+v", off)
	}
	if len(status.Bindings) != 2 {
		t.Errorf("Bindings = %+v", status.Bindings)
	}
	if len(status.Decisions) != 2 || !status.Decisions[0].At.Equal(testNow) || status.Decisions[0].SessionKey != "k2" {
		t.Errorf("Decisions = %+v, want two, newest first", status.Decisions)
	}
	if len(status.Warnings) != 1 || !strings.Contains(status.Warnings[0], "claude-key") {
		t.Errorf("Warnings = %v", status.Warnings)
	}

	// An explicit model overrides the default, and the whole thing encodes.
	if got := tp.Status(later, "claude-opus-5").Model; got != "claude-opus-5" {
		t.Errorf("Model override = %q", got)
	}
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"SECRET", "refresh_token", "rt-a", "sk-ant"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("status JSON leaks %q", secret)
		}
	}
	for _, key := range []string{`"warnings":[`, `"bindings":[`, `"decisions":[`, `"auths":[`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("status JSON lacks %s as an array", key)
		}
	}
}

func TestStatusBeforeAnyTrafficIsComplete(t *testing.T) {
	tp := newTestPlugin(t, "enabled: false\n")
	status := tp.Status(testNow, "")
	if status.Model != defaultStatusModel {
		t.Errorf("Model = %q, want %q", status.Model, defaultStatusModel)
	}
	if status.Auths == nil || status.Bindings == nil || status.Decisions == nil || status.Warnings == nil {
		t.Errorf("nil slices in %+v", status)
	}
	if len(status.Warnings) != 1 || !strings.Contains(status.Warnings[0], "disabled") {
		t.Errorf("Warnings = %v, want the disabled notice", status.Warnings)
	}
}

func TestStatusMarksStaleSnapshots(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	a := seatA(t)
	a.ObservedAt = testNow.Add(-time.Hour)
	tp.quota.Put(a)
	status := tp.Status(testNow, fableModel)
	if len(status.Auths) != 1 || status.Auths[0].Score.Reason != model.ReasonStale {
		t.Errorf("Auths = %+v, want seat-a scored stale", status.Auths)
	}
}

func TestDecisionLogRingAndResize(t *testing.T) {
	l := newDecisionLog(3)
	for i := 1; i <= 5; i++ {
		l.add(model.Decision{Note: string(rune('0' + i))})
	}
	got := l.newestFirst()
	if len(got) != 3 || got[0].Note != "5" || got[2].Note != "3" {
		t.Errorf("newestFirst = %+v", got)
	}
	l.resize(2)
	if got := l.newestFirst(); len(got) != 2 || got[0].Note != "5" || got[1].Note != "4" {
		t.Errorf("after shrink = %+v", got)
	}
	l.resize(4)
	l.add(model.Decision{Note: "6"})
	if got := l.newestFirst(); len(got) != 3 || got[0].Note != "6" || got[2].Note != "4" {
		t.Errorf("after grow = %+v", got)
	}
}

func TestStatusPublishesUtilizationHistory(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	pollFixture(t, tp)
	if err := tp.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	tp.now = func() time.Time { return testNow.Add(2 * time.Minute) }
	tp.callOK(t, MethodUsageHandle, mustJSON(t, UsageRecord{
		AuthID: "claude-a.json", Model: fableModel, RequestedAt: testNow.Add(2 * time.Minute),
		ResponseHeaders: map[string][]string{
			// The fixture's poll read this window at 0.80; the header reads
			// higher, as a reading inside a cycle does.
			"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.84"},
			"Anthropic-Ratelimit-Unified-5h-Reset":       {strconv.FormatInt(testNow.Add(3*time.Hour).Unix(), 10)},
		},
	}), nil)

	status := tp.Status(testNow.Add(3*time.Minute), "")
	for _, row := range status.Auths {
		if row.History == nil {
			t.Errorf("row %s has nil history; the page expects an array", row.AuthID)
		}
		if row.AuthID != "claude-a.json" {
			continue
		}
		var session *model.WindowHistory
		for i := range row.History {
			if row.History[i].Kind == model.WindowSession {
				session = &row.History[i]
			}
		}
		if session == nil || session.Samples() != 2 {
			t.Fatalf("session history = %+v, want the poll and the header reading", row.History)
		}
		if got := session.Cycles[len(session.Cycles)-1].Samples[1].Utilization; got != 0.84 {
			t.Errorf("newest sample = %v, want the header's 0.84", got)
		}
	}
}

func TestHistoryFileIsWrittenAfterAPollAndReadAtStart(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	pollFixture(t, tp)
	if err := tp.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(tp.opts.HistoryFile)
	if err != nil {
		t.Fatalf("history file after a poll: %v", err)
	}
	if !strings.Contains(string(body), `"claude-a.json"`) || strings.Contains(string(body), secretToken) {
		t.Errorf("history file = %s", body)
	}

	// A second plugin on the same file sees the first run's samples once its
	// own poll lands, behind the new reading.
	again := &testPlugin{host: tp.host}
	again.Plugin = New(Options{
		Name: "claude-seat-pacer", Version: "0.0.0-test", Author: "a", Repository: "https://example.invalid/repo",
		Host: tp.host.call, HistoryFile: tp.opts.HistoryFile, APISocket: shortSocketPath(t),
		Now: func() time.Time { return testNow.Add(2 * time.Minute) },
	})
	again.startDelay = time.Hour
	again.fetchStagger = 0
	t.Cleanup(again.Shutdown)
	again.register(t, MethodPluginRegister, testConfigYAML)
	if err := again.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	row := again.Status(testNow.Add(3*time.Minute), "").Auths[0]
	if row.AuthID != "claude-a.json" || len(row.History) == 0 || row.History[0].Samples() != 2 {
		t.Errorf("history after reload = %+v, want the saved sample and the new one", row.History)
	}

	// Persistence off writes nothing.
	off := newTestPlugin(t, testConfigYAML+"quota:\n  persist-history: false\n")
	pollFixture(t, off)
	if err := off.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(off.opts.HistoryFile); !os.IsNotExist(err) {
		t.Errorf("history file exists with persistence off: %v", err)
	}
}

// seededPlugin registers a plugin whose history file already holds path's
// contents, so the load the poller runs at registration sees them.
func seededPlugin(t *testing.T, path, configYAML string) *testPlugin {
	t.Helper()
	tp := &testPlugin{host: newFakeHost()}
	tp.Plugin = New(Options{
		Name: "claude-seat-pacer", Version: "0.0.0-test", Author: "yuya-iwabuchi",
		Repository: "https://example.invalid/repo",
		Host:       tp.host.call, HistoryFile: path, APISocket: shortSocketPath(t),
		Now: func() time.Time { return testNow },
	})
	tp.startDelay = time.Hour
	tp.fetchStagger = 0
	t.Cleanup(tp.Shutdown)
	pollFixture(t, tp)
	tp.register(t, MethodPluginRegister, configYAML)
	return tp
}

// TestHistoryFileSurvivesAPollThatNeverLoadedIt covers the two runs that must
// not write the file: one with persistence off, which never reads it, and one
// whose read failed. Either would otherwise replace a previous run's samples
// with only what it recorded itself.
func TestHistoryFileSurvivesAPollThatNeverLoadedIt(t *testing.T) {
	const saved = `{"version":1,"seats":{"claude-a.json":[{"kind":"five_hour","cycles":[{"resets_at":"2026-09-04T21:00:00Z","samples":[[1757001600,0.5]]}]}]}}`

	// Persistence off leaves the file exactly as it was, and persistence
	// turned on by a reload loads it before the next poll saves.
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(path, []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	off := seededPlugin(t, path, testConfigYAML+"quota:\n  persist-history: false\n")
	if err := off.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != saved {
		t.Fatalf("history file with persistence off = %s (%v), want it untouched", body, err)
	}

	off.register(t, MethodPluginReconfigure, testConfigYAML)
	if err := off.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	row := off.Status(testNow, "").Auths[0]
	if row.AuthID != "claude-a.json" || len(row.History) == 0 || row.History[0].Samples() != 2 {
		t.Errorf("history after persistence was turned on = %+v, want the saved sample and the new one", row.History)
	}

	// A read that failed leaves the file for the next run rather than
	// replacing it with this run's samples.
	const unreadable = `{"version":99,"seats":{}}`
	badPath := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(badPath, []byte(unreadable), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := seededPlugin(t, badPath, testConfigYAML)
	if err := bad.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(badPath); err != nil || string(body) != unreadable {
		t.Fatalf("history file after a failed read = %s (%v), want it untouched", body, err)
	}
}

// TestAnUnreadableHistoryFileIsSetAsideOnce covers a history file that does not
// parse: one warning, the file kept aside, and saves resuming on a fresh file.
func TestAnUnreadableHistoryFileIsSetAsideOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"seats":`), 0o600); err != nil {
		t.Fatal(err)
	}
	tp := seededPlugin(t, path, testConfigYAML)
	for i := 0; i < 2; i++ {
		if err := tp.refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := countWarnings(tp, "history"); n != 1 {
		t.Errorf("history warnings = %d, want one", n)
	}
	if aside, _ := filepath.Glob(path + ".corrupt-*"); len(aside) != 1 {
		t.Errorf("files set aside = %v, want the unreadable one", aside)
	}
	if body, err := os.ReadFile(path); err != nil || !strings.Contains(string(body), `"claude-a.json"`) {
		t.Errorf("history file after the polls = %s (%v), want a fresh save", body, err)
	}
}

// TestANewerHistoryFileWarnsOnceAndStaysUntouched covers a history file a
// newer build wrote: one warning, and the file left for that build.
func TestANewerHistoryFileWarnsOnceAndStaysUntouched(t *testing.T) {
	const newer = `{"version":99,"seats":{}}`
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(path, []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	tp := seededPlugin(t, path, testConfigYAML)
	for i := 0; i < 2; i++ {
		if err := tp.refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	tp.Shutdown()
	if n := countWarnings(tp, "history"); n != 1 {
		t.Errorf("history warnings = %d, want one", n)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != newer {
		t.Errorf("newer history file = %s (%v), want it untouched", body, err)
	}
}

// TestTierWarningNamesTheSeatsAndTheChoice covers the one single-candidate
// cause that is a layout choice: the warning names the seat the host offers,
// its tier, the seats beneath it, and what a shared priority would change. A
// top tier of several seats is not that layout, and its warning names none.
func TestTierWarningNamesTheSeatsAndTheChoice(t *testing.T) {
	rows := []model.AuthStatus{
		{AuthID: "claude-b.json", Provider: "claude", Priority: 10},
		{AuthID: "claude-top.json", Provider: "claude", Priority: 11},
		{AuthID: "claude-a.json", Provider: "claude", Priority: 10},
		{AuthID: "gemini.json", Provider: "gemini", Priority: 99},
	}
	got := singleCandidateWarning("claude", rows)
	want := "provider claude: the host offers only claude-top.json (priority 11); the fallback tier (claude-a.json, claude-b.json) takes no new conversation until the top tier runs out. " +
		"Give the seats you want paced together the same priority to spread new conversations across them by pace"
	if got != want {
		t.Errorf("tier warning =\n  %q\nwant\n  %q", got, want)
	}
	one := singleCandidateWarning("claude", rows[1:3])
	if !strings.Contains(one, "the fallback tier (claude-a.json) takes") {
		t.Errorf("a single lower seat is not named as the fallback tier: %q", one)
	}
	shared := singleCandidateWarning("claude", append(rows[:3:3], model.AuthStatus{AuthID: "claude-top2.json", Provider: "claude", Priority: 11}))
	if strings.Contains(shared, "fallback tier") || !strings.Contains(shared, "top priority tier are unavailable") {
		t.Errorf("a top tier of several seats is misread as a lone top seat: %q", shared)
	}
}

// A throttle the poll took for the caller's raises one warning however many
// seats it reached; a seat's own failure, its own 429, or a throttle on a seat
// with no reading to keep, still warns by name.
func TestAThrottleRaisesOneWarning(t *testing.T) {
	throttle := "quota: rate-limited (http 429): usage endpoint throttled"
	rows := []model.AuthStatus{{AuthID: "a"}, {AuthID: "b"}, {AuthID: "c"}, {AuthID: "d"}}
	seats := map[string]SeatWarningState{
		"a": {Listed: true, HasSnapshot: true, HasReading: true, PollErr: throttle, PollCategory: "rate-limited", Throttled: true},
		"b": {Listed: true, HasSnapshot: true, HasReading: true, PollErr: throttle, PollCategory: "rate-limited", Throttled: true},
		"c": {Listed: true, HasSnapshot: true, HasReading: true, PollErr: "quota: auth (http 401): credential rejected", PollCategory: "auth"},
		// Throttled before its first reading, so it has none to keep.
		"d": {Listed: true, HasSnapshot: true, PollErr: throttle, PollCategory: "rate-limited", Throttled: true},
	}
	got := Warnings(true, nil, "", nil, rows, seats)
	want := []string{
		ThrottleWarning,
		"quota poll failing for c (auth): quota: auth (http 401): credential rejected",
		"quota poll failing for d (rate-limited): " + throttle,
	}
	if !slices.Equal(got, want) {
		t.Errorf("warnings = %q, want %q", got, want)
	}

	// With no seat keeping a reading there is nothing for ThrottleWarning to
	// describe, and the throttled seat warns by name alone.
	got = Warnings(true, nil, "", nil, rows[3:], seats)
	if want := []string{"quota poll failing for d (rate-limited): " + throttle}; !slices.Equal(got, want) {
		t.Errorf("warnings with no reading kept = %q, want %q", got, want)
	}

	// A throttle on a seat with no reading still holds back the seats that
	// keep one, so the pool's warning stands beside the seat's own.
	seats["e"] = SeatWarningState{Listed: true, HasSnapshot: true, HasReading: true}
	got = Warnings(true, nil, "", nil, []model.AuthStatus{{AuthID: "d"}, {AuthID: "e"}}, seats)
	if want := []string{ThrottleWarning, "quota poll failing for d (rate-limited): " + throttle}; !slices.Equal(got, want) {
		t.Errorf("warnings with another seat keeping a reading = %q, want %q", got, want)
	}

	// 429s the poll took for single seats' own, even two of them on either
	// side of a seat that read, warn by name and raise no pool warning.
	own := SeatWarningState{Listed: true, HasSnapshot: true, HasReading: true, PollErr: throttle, PollCategory: "rate-limited"}
	seats["f"], seats["g"] = own, own
	got = Warnings(true, nil, "", nil, []model.AuthStatus{{AuthID: "e"}, {AuthID: "f"}, {AuthID: "g"}}, seats)
	if want := []string{"quota poll failing for f (rate-limited): " + throttle, "quota poll failing for g (rate-limited): " + throttle}; !slices.Equal(got, want) {
		t.Errorf("warnings with seats' own 429s = %q, want %q", got, want)
	}

	// A seat whose login expired says nothing about the endpoint, so it
	// neither raises the pool's warning nor warns by name.
	expired := seats["a"]
	expired.LoginExpired = true
	seats["x"] = expired
	got = Warnings(true, nil, "", nil, []model.AuthStatus{{AuthID: "e"}, {AuthID: "x"}}, seats)
	if len(got) != 0 {
		t.Errorf("warnings beside an expired seat's 429 = %q, want none", got)
	}
}

// A seat not read yet takes a conversation only while no seat is eligible,
// and none while it is paused, which the pick holds it out for.
func TestAnUnreadSeatsWarningNamesItsPause(t *testing.T) {
	seats := map[string]SeatWarningState{"a": {Listed: true}, "b": {Listed: true}}
	rows := []model.AuthStatus{{AuthID: "a"}, {AuthID: "b", Pause: &model.Pause{AuthID: "b"}}}
	got := Warnings(true, nil, "", nil, rows, seats)
	want := []string{
		"a has not been read yet; it takes a new conversation only while no seat is eligible",
		"b has not been read yet; it takes no conversation while paused",
	}
	if !slices.Equal(got, want) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
}

// TestStatusRanksOnlySeatsTheHostOffers covers the host's credential state
// against the reading: a seat the host holds in a credential-wide cooldown is
// ineligible and names when the host lets it back, whatever its reading
// says; one the host flags unavailable for its served models alone, or whose
// cooldown has passed, keeps its score.
func TestStatusRanksOnlySeatsTheHostOffers(t *testing.T) {
	refusedAt := testNow.Add(-3 * time.Hour)
	until := testNow.Add(65 * time.Hour)
	later := until.Add(30 * time.Minute)
	recorded := map[string][]model.WindowHistory{"claude-b.json": {{
		Kind:   model.WindowWeekly,
		Cycles: []model.Cycle{{ResetsAt: until, Samples: []model.Sample{{At: refusedAt.Add(-time.Hour), Utilization: 1}}}},
		Locks:  []model.Lock{{From: refusedAt.Unix(), To: testNow.Add(-time.Hour).Unix(), End: model.LockEndCleared, Expected: until.Unix()}},
	}}}
	cases := []struct {
		name     string
		retry    time.Time
		history  map[string][]model.WindowHistory
		held     bool
		heldTill *time.Time
	}{
		{"a cooldown a recorded refusal expected", until, recorded, true, &until},
		{"a cooldown that names no end", time.Time{}, nil, true, nil},
		{"a cooldown no recorded refusal expected", until, nil, false, &until},
		{"a cooldown past the reset a recorded refusal expected", until.Add(30 * time.Minute), recorded, false, &later},
		{"a cooldown that has passed", testNow.Add(-time.Minute), recorded, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tp := newTestPlugin(t, testConfigYAML)
			pollFixture(t, tp)
			tp.quota.ImportHistory(tc.history, testNow.Add(-5*time.Hour))
			tp.host.mu.Lock()
			tp.host.files[1].Unavailable = true
			tp.host.files[1].NextRetryAfter = tc.retry
			tp.host.mu.Unlock()
			if err := tp.refresh(context.Background()); err != nil {
				t.Fatalf("refresh: %v", err)
			}
			rows := make(map[string]model.AuthStatus)
			for _, row := range tp.Status(testNow, "").Auths {
				rows[row.AuthID] = row
			}
			if a := rows["claude-a.json"]; !a.Score.Eligible || a.HostHeldUntil != nil {
				t.Errorf("offered row = eligible %v held until %v, want eligible and not held", a.Score.Eligible, a.HostHeldUntil)
			}
			b, ok := rows["claude-b.json"]
			if !ok {
				t.Fatal("no row for claude-b.json")
			}
			if held := !b.Score.Eligible && b.Score.Reason == model.ReasonNotCandidate; held != tc.held {
				t.Errorf("row = eligible %v reason %q, want held %v", b.Score.Eligible, b.Score.Reason, tc.held)
			}
			switch {
			case tc.heldTill == nil && b.HostHeldUntil != nil, tc.heldTill != nil && (b.HostHeldUntil == nil || !b.HostHeldUntil.Equal(*tc.heldTill)):
				t.Errorf("held until %v, want %v", b.HostHeldUntil, tc.heldTill)
			}
			if len(b.Score.Windows) == 0 {
				t.Error("row lost its pace evaluation; the page still draws its gaps")
			}
		})
	}
}

// A preview scores every seat against the draft and leaves the running config,
// and so the pick, alone.
func TestPreviewScoresTheDraftAndRoutesNothingByIt(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	draft := tp.config().Pace
	draft.LandingTarget = 0.5

	st := tp.Preview(testNow, fableModel, draft)
	if st.Config.Pace.LandingTarget != 0.5 {
		t.Fatalf("preview pace = %+v, want the draft", st.Config.Pace)
	}
	live := tp.Status(testNow, fableModel)
	for i, row := range st.Auths {
		if row.Score.Cost == live.Auths[i].Score.Cost {
			t.Errorf("%s: preview cost %v equals the running one", row.AuthID, row.Score.Cost)
		}
	}
	if tp.config().Pace.LandingTarget == 0.5 {
		t.Error("the preview changed the running config")
	}
}

// SeatIDs names exactly the seats Status gives a row: a listed seat with no
// reading, and seats with readings the host does not list.
func TestSeatIDsNamesEveryStatusRow(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	tp.mu.Lock()
	tp.auths = []HostAuthFileEntry{{ID: "seat-listed", Name: "seat-listed.json", Provider: "claude"}, {Name: "seat-a"}}
	tp.mu.Unlock()

	var rows []string
	for _, a := range tp.Status(testNow, fableModel).Auths {
		rows = append(rows, a.AuthID)
	}
	ids := tp.SeatIDs()
	slices.Sort(rows)
	slices.Sort(ids)
	if !slices.Equal(ids, rows) || len(ids) != 3 {
		t.Errorf("SeatIDs = %v, status rows = %v; want the same three seats", ids, rows)
	}
}
