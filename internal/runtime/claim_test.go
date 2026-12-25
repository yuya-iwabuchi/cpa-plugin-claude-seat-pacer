package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

const testOrg = "0f8fad5b-d9cb-469f-a165-70867728950e"

// claimFixture is pollFixture with an organization on claude-a.json and an
// endpoint that answers a claim with answer. It records every request the
// plugin sends upstream, in order.
type claimFixture struct {
	mu   sync.Mutex
	sent []HostHTTPRequest
}

func (c *claimFixture) requests() []HostHTTPRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.sent)
}

func newClaimFixture(t *testing.T, tp *testPlugin, status int, answer string) *claimFixture {
	t.Helper()
	pollFixture(t, tp)
	tp.host.auths["idx-a"] = json.RawMessage(`{"type":"claude","email":"a@example.com","access_token":"` + secretToken + `","refresh_token":"rt-a","organization_uuid":"` + testOrg + `"}`)
	usage := tp.host.http
	c := &claimFixture{}
	tp.host.http = func(req HostHTTPRequest) (HostHTTPResponse, error) {
		c.mu.Lock()
		c.sent = append(c.sent, req)
		c.mu.Unlock()
		if req.Method != http.MethodPost {
			return usage(req)
		}
		if req.URL != "https://api.anthropic.com/api/organizations/"+testOrg+"/reset_rate_limits" || req.Headers.Get("Authorization") != "Bearer "+secretToken {
			return HostHTTPResponse{StatusCode: 404}, nil
		}
		return HostHTTPResponse{StatusCode: status, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(answer)}, nil
	}
	if err := tp.refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	return c
}

func TestClaimResetSendsTheSeatsClaimAlone(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	c := newClaimFixture(t, tp, 200, `{"result":"reset","resets_left":0,"cleared":["five_hour","seven_day"]}`)
	before := len(c.requests())

	res, err := tp.ClaimReset(context.Background(), "claude-a.json", "full-reset-2611", "req-1")
	if err != nil {
		t.Fatalf("ClaimReset: %v", err)
	}
	if res.Result != model.ClaimReset || res.ResetsLeft == nil || *res.ResetsLeft != 0 || len(res.Cleared) != 2 {
		t.Errorf("claim = %+v, want the endpoint's answer", res)
	}
	sent := c.requests()[before:]
	if len(sent) != 1 || sent[0].Method != http.MethodPost {
		t.Fatalf("requests after the poll = %+v, want the claim alone", sent)
	}
	var body map[string]string
	if err := json.Unmarshal(sent[0].Body, &body); err != nil || body["program"] != "cedar_ember" || body["grant_id"] != "full-reset-2611" || body["request_id"] != "req-1" {
		t.Errorf("claim body = %s (%v), want the program, grant and request id", sent[0].Body, err)
	}
	if got := tp.host.methodsContaining(secretToken); !slices.Equal(got, []string{MethodHostHTTPDo}) {
		t.Errorf("the token travelled through %v, want host.http.do alone", got)
	}
	var logged *HostLogRequest
	for _, l := range tp.host.logs() {
		if strings.Contains(l.Message, "limit reset") {
			logged = &l
		}
	}
	if logged == nil || logged.Level != "info" || logged.Fields["result"] != "reset" || logged.Fields["grant_id"] != "full-reset-2611" || logged.Fields["auth_id"] != "claude-a.json" {
		t.Errorf("claim log = %+v, want an info line naming the seat, grant and result", logged)
	}
}

// spentSeatFixture is newClaimFixture with claude-a.json refused on its 7-day
// window a minute before a claim could be sent, and cooled by the host for it.
func spentSeatFixture(t *testing.T, tp *testPlugin, answer string) *claimFixture {
	t.Helper()
	c := newClaimFixture(t, tp, 200, answer)
	refused := testNow.Add(time.Minute)
	spent := model.Window{Kind: model.WindowWeekly, Utilization: 1, ResetsAt: weeklyReset, Duration: model.WeeklyDuration, Status: model.StatusRejected}
	tp.quota.MergeHeaders("claude-a.json", []model.Window{spent}, refused)
	tp.quota.RecordRefusals("claude-a.json", []model.Window{spent}, refused, refused)
	tp.host.files[0].Unavailable, tp.host.files[0].NextRetryAfter = true, weeklyReset.Add(20*time.Second)
	tp.now = func() time.Time { return refused.Add(time.Minute + time.Millisecond) }
	return c
}

// weeklyLevel is claude-a.json's 7-day reading and whether the host offers it.
func weeklyLevel(t *testing.T, tp *testPlugin) (level float64, offered bool) {
	t.Helper()
	snap, _ := tp.quota.Get("claude-a.json")
	w, ok := snap.Window(model.WindowWeekly, "")
	if !ok {
		t.Fatal("claude-a.json has no 7-day window")
	}
	for _, row := range tp.Status(tp.now(), "").Auths {
		if row.AuthID == "claude-a.json" {
			return w.Utilization, row.HostStatus != "unavailable"
		}
	}
	t.Fatal("claude-a.json has no status row")
	return 0, false
}

const fullResetAnswer = `{"result":"reset","resets_left":0,"cleared":["five_hour","seven_day"]}`

func TestAUsedResetFreesTheSeatAtOnce(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	c := spentSeatFixture(t, tp, fullResetAnswer)
	before := len(c.requests())
	// A cooldown to the same deadline that the plugin cleared shortly before
	// does not stop the reset from clearing this one.
	tp.holdResets["claude-a.json"] = staleHold{until: weeklyReset, asked: testNow}

	if _, err := tp.ClaimReset(context.Background(), "claude-a.json", "full-reset-2611", "req-1"); err != nil {
		t.Fatalf("ClaimReset: %v", err)
	}
	if level, offered := weeklyLevel(t, tp); level != 0 || !offered {
		t.Errorf("claude-a.json at %v, offered %v; want it empty and offered", level, offered)
	}
	if n := tp.host.count(MethodHostRoutingResetCooldown); n != 1 || !tp.host.sent(`{"auth_index":"idx-a"}`) {
		t.Errorf("reset_cooldown called %d times, want once for idx-a", n)
	}
	if sent := c.requests()[before:]; len(sent) != 1 {
		t.Errorf("sent %d requests, want the claim and no usage read", len(sent))
	}

	// The confirming read is not held back by the claim, and its reading wins.
	if read, err := tp.RecheckSeat(context.Background(), "claude-a.json"); err != nil || !read {
		t.Fatalf("RecheckSeat = %v, %v; want a read", read, err)
	}
	if level, _ := weeklyLevel(t, tp); level == 0 {
		t.Error("the usage read after the claim did not replace the emptied reading")
	}
}

// The endpoint answers a claim sent again with its first answer, which can be
// minutes old, so the seat is read rather than taken as empty.
func TestAClaimSentAgainReadsTheSeat(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	c := spentSeatFixture(t, tp, fullResetAnswer)
	claim := func() {
		t.Helper()
		if _, err := tp.ClaimReset(context.Background(), "claude-a.json", "full-reset-2611", "req-1"); err != nil {
			t.Fatalf("ClaimReset: %v", err)
		}
	}
	claim()
	before := len(c.requests())
	claim()
	if sent := c.requests()[before:]; len(sent) != 2 || sent[1].Method == http.MethodPost {
		t.Errorf("requests = %+v, want the claim then a usage read", sent)
	}
	if level, _ := weeklyLevel(t, tp); level == 0 {
		t.Error("the claim sent again emptied the window, want the usage read's level")
	}
}

func TestClaimResetRefusesWhatItCannotSend(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	c := newClaimFixture(t, tp, 200, `{"result":"reset"}`)
	before := len(c.requests())

	for _, tc := range []struct {
		seat string
		want error
	}{
		{"claude-missing.json", ErrNoSuchSeat},
		{"claude-off.json", ErrNoSuchSeat},
		{"claude-key", ErrSeatUnreadable},
		{"claude-b.json", ErrNoOrganization},
	} {
		if _, err := tp.ClaimReset(context.Background(), tc.seat, "full-reset-2611", "req-1"); !errors.Is(err, tc.want) || !errors.Is(err, model.ErrClaimNotSent) {
			t.Errorf("%s: err = %v, want %v, a claim not sent", tc.seat, err, tc.want)
		}
	}
	if sent := c.requests()[before:]; len(sent) != 0 {
		t.Errorf("sent %d requests for claims that could not go out, want none", len(sent))
	}
}

func TestAFailedClaimIsLoggedWithoutTheToken(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	newClaimFixture(t, tp, 500, `{"error":"`+secretToken+`"}`)

	if _, err := tp.ClaimReset(context.Background(), "claude-a.json", "full-reset-2611", "req-1"); err == nil {
		t.Fatal("ClaimReset answered a 500 without an error")
	}
	warned := false
	for _, l := range tp.host.logs() {
		warned = warned || l.Level == "warn" && strings.Contains(l.Message, "could not use a limit reset")
	}
	if !warned {
		t.Error("no warning for the failed claim")
	}
	if got := tp.host.methodsContaining(secretToken); !slices.Equal(got, []string{MethodHostHTTPDo}) {
		t.Errorf("the token travelled through %v, want host.http.do alone", got)
	}
}

// A recheck of a seat the host still cools after its refusal cleared asks the
// host to end the cooldown, as a poll would, and changes no other seat.
func TestRecheckSeatReleasesAStaleCooldown(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	staleHoldFixture(t, tp)
	tp.mu.Lock()
	tp.auths = slices.Clone(tp.host.files)
	tp.mu.Unlock()

	read, err := tp.RecheckSeat(context.Background(), "claude-a.json")
	if err != nil || !read {
		t.Fatalf("RecheckSeat = %v, %v; want a read", read, err)
	}
	if n := tp.host.count(MethodHostRoutingResetCooldown); n != 1 || !tp.host.sent(`{"auth_index":"idx-a"}`) {
		t.Fatalf("reset_cooldown called %d times, want once for idx-a", n)
	}
	for _, row := range tp.Status(testNow, "").Auths {
		switch row.AuthID {
		case "claude-a.json":
			if row.HostStatus == "unavailable" || row.HostHeldUntil != nil {
				t.Errorf("claude-a.json = status %q held until %v, want the cleared seat offered", row.HostStatus, row.HostHeldUntil)
			}
		case "claude-b.json":
			if _, ok := tp.quota.Get(row.AuthID); ok {
				t.Error("the recheck read claude-b.json too")
			}
		}
	}

	// A second recheck inside the gap reads nothing; one after it reads and
	// asks the host nothing more about a span it already cleared.
	if read, err := tp.RecheckSeat(context.Background(), "claude-a.json"); err != nil || read {
		t.Errorf("recheck inside %v = %v, %v; want no read", MinSeatRecheckGap, read, err)
	}
	later := testNow.Add(MinSeatRecheckGap)
	tp.now = func() time.Time { return later }
	if read, err := tp.RecheckSeat(context.Background(), "claude-a.json"); err != nil || !read {
		t.Errorf("recheck after the gap = %v, %v; want a read", read, err)
	}
	if n := tp.host.count(MethodHostRoutingResetCooldown); n != 1 {
		t.Errorf("reset_cooldown called %d times, want once", n)
	}
	if _, err := tp.RecheckSeat(context.Background(), "claude-off.json"); !errors.Is(err, ErrNoSuchSeat) {
		t.Errorf("recheck of a disabled seat: err = %v, want %v", err, ErrNoSuchSeat)
	}
}

// The status page spaces its checks of a seat at least MinSeatRecheckGap
// apart, and retries a skipped one no sooner, so none lands inside the gap
// and reads nothing.
func TestPageRecheckGapsClearTheSeatGap(t *testing.T) {
	t.Parallel()
	page, err := os.ReadFile("../web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`var RESET_CHECK_GAPS = \[([0-9, ]+)\];`).FindSubmatch(page)
	if m == nil {
		t.Fatal("index.html declares no RESET_CHECK_GAPS")
	}
	for _, f := range strings.Split(string(m[1]), ",") {
		s, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || time.Duration(s)*time.Second < MinSeatRecheckGap {
			t.Errorf("RESET_CHECK_GAPS holds %q, want whole seconds of at least %v", f, MinSeatRecheckGap)
		}
	}
	skip := regexp.MustCompile(`var RESET_SKIP_S = ([0-9]+),`).FindSubmatch(page)
	if skip == nil {
		t.Fatal("index.html declares no RESET_SKIP_S")
	}
	if s, _ := strconv.Atoi(string(skip[1])); time.Duration(s)*time.Second < MinSeatRecheckGap {
		t.Errorf("RESET_SKIP_S is %ss, want at least %v", skip[1], MinSeatRecheckGap)
	}
}

func TestWithEntryLeavesTheSliceItCopied(t *testing.T) {
	in := []HostAuthFileEntry{{ID: "a", Status: "unavailable", Unavailable: true}, {ID: "b", Status: "unavailable", Unavailable: true}}
	out := withEntry(in, "a", markCleared)
	if !in[0].Unavailable || in[0].Status != "unavailable" {
		t.Errorf("withEntry wrote the slice it was given: %+v", in[0])
	}
	if out[0].Unavailable || out[0].Status != "active" || !out[1].Unavailable {
		t.Errorf("withEntry = %+v, want only a cleared", out)
	}
}

// A recheck during a poll reads nothing: the poll reads the seat itself, and
// would otherwise replace what the recheck published with a listing it took
// before. A claim during a poll is still sent, and what it emptied counts, but
// the cooldown waits for the poll.
func TestAPollRunningTakesThePlaceOfARecheck(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	c := spentSeatFixture(t, tp, fullResetAnswer)
	before := len(c.requests())

	tp.pollMu.Lock()
	read, err := tp.RecheckSeat(context.Background(), "claude-a.json")
	if err != nil || read {
		t.Errorf("recheck during a poll = %v, %v; want no read", read, err)
	}
	if _, err := tp.ClaimReset(context.Background(), "claude-a.json", "full-reset-2611", "req-1"); err != nil {
		t.Errorf("claim during a poll: %v", err)
	}
	if level, _ := weeklyLevel(t, tp); level != 0 {
		t.Errorf("7-day window at %v after a claim during a poll, want it empty", level)
	}
	if n := tp.host.count(MethodHostRoutingResetCooldown); n != 0 {
		t.Errorf("reset_cooldown called %d times during a poll, want none", n)
	}
	tp.pollMu.Unlock()
	if sent := c.requests()[before:]; len(sent) != 1 || sent[0].Method != http.MethodPost {
		t.Errorf("requests = %+v, want the claim alone", sent)
	}
	if read, err := tp.RecheckSeat(context.Background(), "claude-a.json"); err != nil || !read {
		t.Errorf("recheck once the poll ended = %v, %v; want a read", read, err)
	}
}

func TestASecondClaimDoesNotWait(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	newClaimFixture(t, tp, 200, `{"result":"reset"}`)
	tp.claimMu.Lock()
	defer tp.claimMu.Unlock()
	// The claim running may be this one sent again, so busy is not "not sent".
	if _, err := tp.ClaimReset(context.Background(), "claude-a.json", "full-reset-2611", "req-2"); !errors.Is(err, ErrClaimBusy) || errors.Is(err, model.ErrClaimNotSent) {
		t.Errorf("err = %v, want %v, a claim that may have been sent", err, ErrClaimBusy)
	}
}

// A recheck whose read fails reports it, settles no cooldown on the older
// reading, and still counts toward the gap, so a failing endpoint is not
// asked again at once.
func TestAFailedRecheckSettlesNothing(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	staleHoldFixture(t, tp)
	// A good poll while the host offers the seat leaves a reading a stale
	// cooldown would be settled on; the host then cools the seat.
	cooled, until := tp.host.files[0].Unavailable, tp.host.files[0].NextRetryAfter
	tp.host.files[0].Unavailable, tp.host.files[0].NextRetryAfter = false, time.Time{}
	if err := tp.refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	tp.host.files[0].Unavailable, tp.host.files[0].NextRetryAfter = cooled, until
	tp.now = func() time.Time { return testNow.Add(time.Minute) }
	reads := 0
	tp.host.http = func(HostHTTPRequest) (HostHTTPResponse, error) {
		reads++
		return HostHTTPResponse{StatusCode: 500}, nil
	}

	if read, err := tp.RecheckSeat(context.Background(), "claude-a.json"); err == nil || read {
		t.Errorf("failed recheck = %v, %v; want the read's error", read, err)
	}
	if read, err := tp.RecheckSeat(context.Background(), "claude-a.json"); err != nil || read {
		t.Errorf("recheck inside the gap = %v, %v; want no read", read, err)
	}
	if reads != 1 {
		t.Errorf("usage reads = %d, want 1", reads)
	}
	if n := tp.host.count(MethodHostRoutingResetCooldown); n != 0 {
		t.Errorf("reset_cooldown called %d times after a failed read, want none", n)
	}
}

// A sync asked for while a seat recheck holds the poll lock waits for it and
// reads every seat, where a running poll would have answered for it.
func TestASyncWaitsOutARecheck(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	pollFixture(t, tp)
	if !tp.tryRecheckLock() {
		t.Fatal("the poll lock is taken")
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		tp.recheckUnlock()
	}()
	if !tp.SyncNow(context.Background()) {
		t.Error("SyncNow behind a recheck read nothing")
	}
	if _, ok := tp.quota.Get("claude-b.json"); !ok {
		t.Error("the sync did not read claude-b.json")
	}
}

// A recheck that reads a reset ends a span to the next reset at once, rather
// than at the next poll, as it does after a limit reset is used.
func TestARecheckEndsAResetSpanAtOnce(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	pollFixture(t, tp)
	tp.mu.Lock()
	tp.auths = slices.Clone(tp.host.files)
	tp.mu.Unlock()
	earlier := time.Date(2026, 9, 8, 6, 0, 0, 0, time.UTC)
	tp.quota.Put(seat("claude-a.json", testNow.Add(-time.Hour),
		model.Window{Kind: model.WindowWeekly, Utilization: 0.6, ResetsAt: earlier, Duration: model.WeeklyDuration}))
	pause, err := tp.Pause("claude-a.json", model.BoostReset, nil, testNow.Add(-30*time.Minute))
	if err != nil || !pause.Until.Equal(earlier) {
		t.Fatalf("Pause = %+v, %v; want a reset span until %v", pause, err, earlier)
	}
	// The usage client checks a reset against the wall clock, not the
	// plugin's, so the reading names one a few days from now.
	body := []byte(`{"seven_day":{"utilization":2.0,"resets_at":"` + time.Now().Add(72*time.Hour).UTC().Format(time.RFC3339) + `"}}`)
	tp.host.http = func(HostHTTPRequest) (HostHTTPResponse, error) {
		return HostHTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: body}, nil
	}

	if read, err := tp.RecheckSeat(context.Background(), "claude-a.json"); err != nil || !read {
		t.Fatalf("RecheckSeat = %v, %v; want a read", read, err)
	}
	if p, ok := tp.boosts.paused("claude-a.json", testNow); ok {
		t.Errorf("pause %+v still holds after the recheck read the weekly window reset", p)
	}
}
