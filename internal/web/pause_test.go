package web

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/runtime"
)

// pauseSource is a stubSource that takes pauses.
type pauseSource struct {
	stubSource
	paused  map[string]string
	cleared []string
	// wants is the end each pause was asked to have, "" for none given.
	wants []string
	// staleEnd refuses every pause that names an end, as a moved reset does.
	staleEnd bool
}

func (s *pauseSource) Pause(authID, span string, want *time.Time, now time.Time) (model.Pause, error) {
	if span == "bad" {
		return model.Pause{}, errors.New("unknown boost span")
	}
	switch {
	case want == nil:
		s.wants = append(s.wants, "")
	case want.IsZero():
		s.wants = append(s.wants, "none")
	default:
		s.wants = append(s.wants, want.UTC().Format(time.RFC3339))
	}
	if want != nil && s.staleEnd {
		return model.Pause{}, model.ErrPauseEndChanged
	}
	s.paused[authID] = span
	return model.Pause{AuthID: authID, Span: span, SetAt: now}, nil
}

func (s *pauseSource) Unpause(authID string, want *time.Time, _ time.Time) (bool, error) {
	if want != nil && s.staleEnd {
		return false, model.ErrPauseEndChanged
	}
	s.cleared = append(s.cleared, authID)
	return true, nil
}

// The page names a seat by its published id, and the route pauses the
// credential that id stands for, answering in published ids only.
func TestPauseRouteResolvesThePublishedID(t *testing.T) {
	t.Parallel()
	src := &pauseSource{stubSource: stubSource{status: idStatus()}, paused: map[string]string{}}
	h := testHandler(src)

	rec := post(h, "/api/pause?seat="+testID(seatAID)+"&span=reset")
	if rec.Code != http.StatusOK || src.paused[seatAID] != "reset" {
		t.Fatalf("pause: code %d, paused %v, body %s", rec.Code, src.paused, rec.Body)
	}
	if strings.Contains(rec.Body.String(), seatAID) {
		t.Errorf("pause response %s names the credential id", rec.Body)
	}
	var got struct {
		Seat  string       `json:"seat"`
		Pause *model.Pause `json:"pause"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Seat != testID(seatAID) || got.Pause == nil || got.Pause.AuthID != testID(seatAID) {
		t.Errorf("pause response = %s (%v), want the seat and its pause under the published id", rec.Body, err)
	}

	if rec := post(h, "/api/pause?seat="+testID(seatBID)+"&span=off"); rec.Code != http.StatusOK || len(src.cleared) != 1 || src.cleared[0] != seatBID {
		t.Errorf("clear: code %d, cleared %v", rec.Code, src.cleared)
	}
	for _, tc := range []struct {
		target string
		code   int
	}{
		{"/api/pause?seat=" + seatAID + "&span=1h", http.StatusNotFound},
		{"/api/pause?span=1h", http.StatusNotFound},
		{"/api/pause?seat=" + testID(seatAID) + "&span=bad", http.StatusBadRequest},
	} {
		if rec := post(h, tc.target); rec.Code != tc.code {
			t.Errorf("POST %s: code %d, want %d", tc.target, rec.Code, tc.code)
		}
	}
	if rec := get(t, h, "/api/pause?seat="+testID(seatAID)+"&span=1h"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: code %d, want 405", rec.Code)
	}
	if rec := post(testHandler(&stubSource{status: idStatus()}), "/api/pause?seat="+testID(seatAID)+"&span=1h"); rec.Code != http.StatusNotImplemented {
		t.Errorf("a source that takes no pauses: code %d, want 501", rec.Code)
	}
}

// A pause, and its Off, carry the end their writer expects to the Source, a
// moved one is refused with 409, and an until that does not parse is refused
// with 400 before the Source sees it.
func TestPauseRouteTakesTheExpectedEnd(t *testing.T) {
	t.Parallel()
	src := &pauseSource{stubSource: stubSource{status: idStatus()}, paused: map[string]string{}}
	h := testHandler(src)
	seat := "/api/pause?seat=" + testID(seatAID)

	for _, target := range []string{seat + "&span=reset&until=2026-12-10T22:54:00Z", seat + "&span=cleared&until=none", seat + "&span=1h"} {
		if rec := post(h, target); rec.Code != http.StatusOK {
			t.Fatalf("POST %s: code %d, body %s", target, rec.Code, rec.Body)
		}
	}
	if want := []string{"2026-12-10T22:54:00Z", "none", ""}; strings.Join(src.wants, ",") != strings.Join(want, ",") {
		t.Errorf("ends passed = %q, want %q", src.wants, want)
	}
	for _, target := range []string{seat + "&span=reset&until=tomorrow", seat + "&span=off&until=tomorrow"} {
		if rec := post(h, target); rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s: code %d, want 400", target, rec.Code)
		}
	}
	if rec := post(h, seat+"&span=off&until=none"); rec.Code != http.StatusOK || len(src.cleared) != 1 {
		t.Errorf("a clear of the pause as read: code %d, cleared %v", rec.Code, src.cleared)
	}
	src.staleEnd = true
	if rec := post(h, seat+"&span=reset&until=2026-12-10T22:54:00Z"); rec.Code != http.StatusConflict {
		t.Errorf("a moved end: code %d, want 409", rec.Code)
	}
	if rec := post(h, seat+"&span=off&until=none"); rec.Code != http.StatusConflict || len(src.cleared) != 1 {
		t.Errorf("a clear of a pause that has changed: code %d, cleared %v; want 409 and the pause kept", rec.Code, src.cleared)
	}
}

// A boost takes no expected end for a span, and its Off carries the end of
// the boost the caller saw, refused with 409 when the boost in force ends
// elsewhere.
func TestBoostRouteChecksTheEndItClears(t *testing.T) {
	t.Parallel()
	boost := &boostSource{stubSource: stubSource{status: idStatus()}, boosted: map[string]string{}}
	h := testHandler(boost)
	seat := "/api/boost?seat=" + testID(seatAID)
	if rec := post(h, seat+"&span=reset&until=none"); rec.Code != http.StatusBadRequest || len(boost.boosted) != 0 {
		t.Errorf("a boost with an until: code %d, boosted %v; want 400 and no boost", rec.Code, boost.boosted)
	}
	if rec := post(h, seat+"&span=off&until="+staleEnd.Format(time.RFC3339)); rec.Code != http.StatusConflict || len(boost.cleared) != 0 {
		t.Errorf("a clear of a boost that has changed: code %d, cleared %v; want 409 and the boost kept", rec.Code, boost.cleared)
	}
	if rec := post(h, seat+"&span=off&until=none"); rec.Code != http.StatusOK || len(boost.cleared) != 1 {
		t.Errorf("a clear of the boost as read: code %d, cleared %v", rec.Code, boost.cleared)
	}
}

// The reset the page shows a pause on its reset span ending at, and sends as its
// expected end, is the one runtime.BoostResetAt gives the plugin's pause, and
// the one it shows a boost on one family ending at is the one BoostResetAt
// gives for that family.
// TestPageMath's rules for lifting page functions apply.
func TestPageResetMatchesTheRuntime(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	session := func(reset time.Time) model.Window { return model.Window{Kind: model.WindowSession, ResetsAt: reset} }
	weekly := func(reset time.Time) model.Window { return model.Window{Kind: model.WindowWeekly, ResetsAt: reset} }
	scoped := func(fam string, reset time.Time) model.Window {
		return model.Window{Kind: model.WindowWeeklyScoped, Scope: fam, ResetsAt: reset}
	}
	cases := []struct {
		name    string
		family  string
		windows []model.Window
	}{
		{"weekly ahead", "", []model.Window{session(now.Add(time.Hour)), weekly(now.Add(50 * time.Hour))}},
		{"weekly passed", "", []model.Window{weekly(now.Add(-time.Hour))}},
		{"weekly passed twice", "", []model.Window{weekly(now.Add(-8 * 24 * time.Hour))}},
		{"scoped only, soonest", "", []model.Window{scoped(model.FamilyFable, now.Add(80*time.Hour)), scoped(model.FamilyOpus, now.Add(30*time.Hour))}},
		{"weekly over scoped", "", []model.Window{scoped(model.FamilyFable, now.Add(10*time.Hour)), weekly(now.Add(90 * time.Hour))}},
		{"5h only", "", []model.Window{session(now.Add(3 * time.Hour))}},
		{"5h passed", "", []model.Window{session(now.Add(-time.Minute))}},
		{"no reset read", "", []model.Window{{Kind: model.WindowWeekly}}},
		{"none", "", nil},
		{"Fable window after the weekly", model.FamilyFable, []model.Window{weekly(now.Add(50 * time.Hour)), scoped(model.FamilyFable, now.Add(80*time.Hour))}},
		{"Fable window before the weekly", model.FamilyFable, []model.Window{scoped(model.FamilyOpus, now.Add(5*time.Hour)), scoped(model.FamilyFable, now.Add(10*time.Hour)), weekly(now.Add(90 * time.Hour))}},
		{"Fable window passed", model.FamilyFable, []model.Window{scoped(model.FamilyFable, now.Add(-time.Hour)), weekly(now.Add(30 * time.Hour))}},
		{"no Fable window", model.FamilyFable, []model.Window{scoped(model.FamilyOpus, now.Add(20*time.Hour)), weekly(now.Add(50 * time.Hour))}},
		{"no Fable window, scoped only", model.FamilyFable, []model.Window{scoped(model.FamilyOpus, now.Add(20*time.Hour)), session(now.Add(2 * time.Hour))}},
		{"Fable window names no reset", model.FamilyFable, []model.Window{{Kind: model.WindowWeeklyScoped, Scope: model.FamilyFable}, weekly(now.Add(40 * time.Hour))}},
		{"Fable, 5h only", model.FamilyFable, []model.Window{session(now.Add(3 * time.Hour))}},
	}
	type seat struct {
		Family   string `json:"family"`
		Snapshot struct {
			Windows []model.Window `json:"windows"`
		} `json:"snapshot"`
	}
	var seats []seat
	var want []string
	for _, c := range cases {
		s := seat{Family: c.family}
		s.Snapshot.Windows = c.windows
		seats = append(seats, s)
		at := runtime.BoostResetAt(model.AuthSnapshot{Windows: c.windows}, c.family, now)
		w := ""
		if !at.IsZero() {
			w = at.UTC().Format(time.RFC3339)
		}
		want = append(want, w)
	}
	data, err := json.Marshal(seats)
	if err != nil {
		t.Fatal(err)
	}
	src := fmt.Sprintf("var H_DAY = 86400000;\nvar NOW = %d;\n", now.UnixMilli()) +
		pageFunctions(t, "parseT", "seatReset") +
		fmt.Sprintf("\nconsole.log(JSON.stringify(%s.map(function (a) { var r = seatReset(a, NOW, a.family); "+
			"return r ? r.at.toISOString().replace(\".000Z\", \"Z\") : \"\"; })));\n", data)
	file := filepath.Join(t.TempDir(), "reset.js")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := exec.Command(node, file).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got []string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("node printed %s: %v", raw, err)
	}
	if len(got) != len(cases) {
		t.Fatalf("page gave %d resets for %d cases: %q", len(got), len(cases), got)
	}
	for i, c := range cases {
		if got[i] != want[i] {
			t.Errorf("%s: page reset %q, runtime %q", c.name, got[i], want[i])
		}
	}
}

// A down seat's note names what holds it longest: "takes no requests" only
// while the operator's pause or ceiling holds it off every family until it
// is back, a pause with no end reads "until you end it" after how long it has
// held, and an expired login is the host's to hold whatever pause sits on it.
// TestPageMath's rules for lifting page functions apply.
func TestPageDownNoteNamesTheLongestHold(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	vars := pageVars(t, `CANNOT_SERVE = [^;\n]+`, `HOLD_CAUSE = [^;\n]+`, `DOWN_ENDS = [^;\n]+`, `CEIL_FAMILIES = [^;\n]+`)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	weekFull := fmt.Sprintf(`{kind: "seven_day", utilization: 1, resets_at: %q}`, at(24*time.Hour))
	session := fmt.Sprintf(`{kind: "five_hour", utilization: 0.92, resets_at: %q}`, at(2*time.Hour))
	cases := []struct{ name, seat, want string }{
		{"pause outlasted by a full window",
			fmt.Sprintf(`{score: {reason: "paused"}, pause: {span: "4h", until: %q}, snapshot: {windows: [%s]}}`, at(4*time.Hour), weekFull),
			"held|takes no new conversations|reset"},
		{"pause with no end over a full window",
			fmt.Sprintf(`{score: {reason: "paused"}, pause: {span: "cleared"}, snapshot: {windows: [%s]}}`, weekFull),
			"pause|takes no requests|until you end it"},
		{"pause with no end set two days ago",
			fmt.Sprintf(`{score: {reason: "paused"}, pause: {span: "cleared", set_at: %q}, snapshot: {windows: [%s]}}`, at(-48*time.Hour), weekFull),
			"pause|takes no requests|on for 2d \u00b7 until you end it"},
		{"5h ceiling holding every family",
			fmt.Sprintf(`{score: {reason: "at-ceiling"}, ceiling: {levels: {five_hour: {level: 0.9}}}, snapshot: {windows: [%s]}}`, session),
			"ceiling|takes no requests|lift"},
		{"ceiling reached on a full window",
			fmt.Sprintf(`{score: {reason: "spent"}, ceiling: {levels: {seven_day: {level: 0.95}}}, snapshot: {windows: [%s]}}`, weekFull),
			"held|takes no requests|reset"},
		{"pause saved since the score was read",
			fmt.Sprintf(`{score: {eligible: true}, pause: {span: "4h", until: %q}, snapshot: {windows: [%s]}}`, at(4*time.Hour), session),
			"pause|takes no requests|lift"},
		{"pause saved over a reading too old to score",
			fmt.Sprintf(`{score: {reason: "stale-snapshot"}, pause: {span: "4h", until: %q}, snapshot: {windows: [%s]}}`, at(4*time.Hour), session),
			"pause|takes no requests|lift"},
		{"ceiling saved since the score was read",
			fmt.Sprintf(`{score: {eligible: true}, ceiling: {levels: {five_hour: {level: 0.9}}}, snapshot: {windows: [%s]}}`, session),
			"ceiling|takes no requests|lift"},
		{"expired login under a pause",
			fmt.Sprintf(`{score: {reason: "not-a-candidate"}, login: {state: "expired"}, pause: {span: "1h", until: %q}, snapshot: {windows: []}}`, at(time.Hour)),
			"host|takes no new conversations|until you log in"},
	}
	seats := make([]string, len(cases))
	for i, c := range cases {
		seats[i] = c.seat
	}
	src := fmt.Sprintf("var STANDARD = \"\";%s\nvar NOW = %d, H_HOUR = 3600000;\n", vars, now.UnixMilli()) +
		"function nowMs() { return NOW; }\n" +
		"function num(v) { return typeof v === \"number\" && isFinite(v); }\n" +
		"function sortedWindows(list) { return (list || []).slice(); }\n" +
		"var STAMP_MODES = { lift: function () { return \"lift\"; }, reset: function () { return \"reset\"; }, back: function () { return \"back\"; } };\n" +
		pageFunctions(t, "parseT", "ceilKey", "ceilOf", "ceilingFor", "windowRolled", "atCeiling", "appliesTo", "ceilReached",
			"pauseOf", "opHeld", "opHoldEnd", "famScore", "hostDisabled", "anyEligible", "isFree", "reasonNow", "loginOf", "loginIs", "holdsBack",
			"ceilHolds", "holdingWindows", "holdEndsAt", "seatReturn", "seatDown", "downText", "downEnd", "pauseAge", "durText") +
		"\nconsole.log(JSON.stringify([" + strings.Join(seats, ",\n") + "].map(function (a) {\n" +
		"  var d = seatDown(a, { fams: [STANDARD] }), t = downText(d, NOW);\n" +
		"  return d.kind + \"|\" + t.what + \"|\" + t.when;\n}))); \n"
	file := filepath.Join(t.TempDir(), "down.js")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := exec.Command(node, file).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got []string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("node printed %s: %v", raw, err)
	}
	if len(got) != len(cases) {
		t.Fatalf("page gave %d notes for %d cases: %q", len(got), len(cases), got)
	}
	for i, c := range cases {
		if got[i] != c.want {
			t.Errorf("%s: down note %q, want %q", c.name, got[i], c.want)
		}
	}
}

// TestPageWarnsWhenNoOtherSeatIsFree runs the page's loneNote under node for a
// save on seat a, with one other seat: it names the families the save leaves
// with no seat to take them, and is empty for any other save.
func TestPageWarnsWhenNoOtherSeatIsFree(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	vars := pageVars(t, `CANNOT_SERVE = [^;\n]+`, `CEIL_FAMILIES = [^;\n]+`)
	const (
		// Each is what the case changes on seat a or b, both free otherwise.
		fableCapped = `{ceiling: {levels: {"weekly_scoped:Fable": {level: 0.4}}}}`
		paused      = `{score: {reason: "paused"}, pause: {span: "cleared"}}`
		hostOff     = `{score: {reason: "not-a-candidate"}}`
		spent       = `{score: {reason: "spent"}}`
		staleFull   = `{score: {reason: "stale-snapshot"}, snapshot: {windows: [{kind: "five_hour", utilization: 1, resets_at: "2026-12-05T11:00:00Z"}]}}`
		loginGone   = `{login: {state: "expired"}}`
		noFable     = `{score: {reason: "not-a-candidate"}, byFamily: {}}`
		fullNoFable = `{score: {reason: "spent"}, byFamily: {}}`
		fableSpent  = `{byFamily: {Fable: {reason: "spent"}}}`
		fableFull   = `{byFamily: {}, snapshot: {windows: [{kind: "weekly_scoped", scope: "Fable", utilization: 1, resets_at: "2026-12-08T12:00:00Z"}]}}`
		fableStale  = `{score: {reason: "stale-snapshot"}, byFamily: {}, snapshot: {windows: [{kind: "weekly_scoped", scope: "Fable", utilization: 1, resets_at: "2026-12-08T12:00:00Z"}]}}`
		noFableRead = `{byFamily: {}}`
		rolled      = `{snapshot: {windows: [{kind: "seven_day", utilization: 0.5, resets_at: "2026-12-05T11:00:00Z"}]}}`

		// Each is a save; every window reads 50%.
		pause      = `{pause: "1h", ceil: null}`
		unpause    = `{pause: "off", ceil: null}`
		reached    = `{pause: null, ceil: {"seven_day": {level: "50"}}}`
		above      = `{pause: null, ceil: {"seven_day": {level: "51"}}}`
		swap       = `{pause: "off", ceil: {"seven_day": {level: "20"}}}`
		cleared    = `{pause: null, ceil: {"seven_day": {level: "off"}}}`
		fableLevel = `{pause: null, ceil: {"weekly_scoped:Fable": {level: "20"}}}`
		both       = `{pause: "1h", ceil: {"weekly_scoped:Fable": {level: "20"}}}`
		boostOnly  = `{pause: null, ceil: null, boost: "1h"}`

		all   = "No other seat is free. Requests may fail."
		fable = "No other seat is free for Fable. Fable requests may fail."
	)
	cases := []struct{ name, a, b, save, want string }{
		{name: "pause, other seat free", save: pause},
		{name: "pause, other seat paused", b: paused, save: pause, want: all},
		{name: "pause, other seat paused since its score", b: `{pause: {span: "cleared"}}`, save: pause, want: all},
		{name: "pause, other seat the host holds", b: hostOff, save: pause, want: all},
		{name: "pause, other seat the host holds, its Fable score missing", b: noFable, save: pause, want: all},
		{name: "pause, other seat full", b: spent, save: pause, want: all},
		{name: "pause, other seat full on Fable alone", b: fableSpent, save: pause, want: fable},
		{name: "pause, other seat full on Fable alone, its Fable score missing", b: fableFull, save: pause, want: fable},
		{name: "pause, other seat last read full on Fable too long ago, its score missing", b: fableStale, save: pause},
		{name: "pause, other seat free, its Fable score missing", b: noFableRead, save: pause},
		{name: "pause, other seat full, its Fable score missing", b: fullNoFable, save: pause, want: all},
		{name: "pause, other seat last read full too long ago", b: staleFull, save: pause},
		{name: "pause, other seat's login expired", b: loginGone, save: pause, want: all},
		{name: "pause on a seat whose login expired", a: loginGone, b: paused, save: pause},
		{name: "pause on a seat the host holds, its Fable score missing", a: noFable, b: paused, save: pause},
		{name: "level on a window whose reset has passed", a: rolled, b: paused, save: reached},
		{name: "pause, other seat closed to Fable", b: fableCapped, save: pause, want: fable},
		{name: "pause on a seat already closed to Fable", a: fableCapped, b: paused, save: pause,
			want: "No other seat is free for Standard. Standard requests may fail."},
		{name: "pause on a seat the host holds", a: hostOff, b: paused, save: pause},
		{name: "another span for a live pause", a: paused, b: paused, save: pause},
		{name: "end of a pause", a: paused, b: paused, save: unpause},
		{name: "reached level in place of a pause", a: paused, b: paused, save: swap, want: all},
		{name: "reached level, other seat free", save: reached},
		{name: "reached level, other seat paused", b: paused, save: reached, want: all},
		{name: "level above the reading", b: paused, save: above},
		{name: "level cleared", b: paused, save: cleared},
		{name: "reached Fable level, other seat paused", b: paused, save: fableLevel, want: fable},
		{name: "pause with a Fable level", b: paused, save: both, want: all},
		{name: "boost", b: paused, save: boostOnly},
	}
	rows := make([]string, len(cases))
	for i, c := range cases {
		rows[i] = fmt.Sprintf("[%s, %s, %s]", cmp.Or(c.a, "{}"), cmp.Or(c.b, "{}"), c.save)
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	reset := now.Add(72 * time.Hour).Format(time.RFC3339)
	windows := fmt.Sprintf(`[{kind: "five_hour", utilization: 0.5, resets_at: %[1]q}, {kind: "seven_day", utilization: 0.5, resets_at: %[1]q},
  {kind: "weekly_scoped", scope: "Fable", utilization: 0.5, resets_at: %[1]q}]`, reset)
	src := fmt.Sprintf("var STANDARD = \"\", H_HOUR = 3600000, state = {};%s\nfunction nowMs() { return %d; }\n", vars, now.UnixMilli()) +
		"function num(v) { return typeof v === \"number\" && isFinite(v); }\n" +
		"function sortedWindows(list) { return (list || []).slice(); }\n" +
		"function routingAuths(st) { return st.auths; }\n" +
		pageFunctions(t, "parseT", "ceilKey", "ceilOf", "ceilingFor", "windowRolled", "atCeiling", "appliesTo", "ceilReached",
			"pauseOf", "opHeld", "famScore", "scopedFamilies", "rankedFamilies", "boostOf", "familiesOf", "rankLabel", "andList",
			"hostHolds", "holdsBack", "holdingWindows", "loginOf", "loginIs", "loneNote") +
		"\nconsole.log(JSON.stringify([" + strings.Join(rows, ",\n") + "].map(function (c) {\n" +
		"  var seat = function (id, over) {\n" +
		"    var s = Object.assign({auth_id: id, score: {reason: \"ok\", eligible: true}, snapshot: {windows: " + windows + "}}, over);\n" +
		"    s.byFamily = s.byFamily || {Fable: s.score};\n    return s;\n  };\n" +
		"  var a = seat(\"a\", c[0]);\n  state.data = {auths: [a, seat(\"b\", c[1])]};\n" +
		"  return loneNote(a, c[2]);\n})));\n"
	file := filepath.Join(t.TempDir(), "note.js")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := exec.Command(node, file).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got []string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("node printed %s: %v", raw, err)
	}
	if len(got) != len(cases) {
		t.Fatalf("page gave %d notes for %d cases: %q", len(got), len(cases), got)
	}
	for i, c := range cases {
		if got[i] != c.want {
			t.Errorf("%s: note %q, want %q", c.name, got[i], c.want)
		}
	}
}

// TestPageWarnsInOnePlace runs the page's refreshSeatMenu under node:
// loneNote's warning shows under the pause chosen, else under the ceilings,
// and nowhere while a level typed out of range holds Save; and focus moves to
// the first control only from one that is off or hidden.
func TestPageWarnsInOnePlace(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	runPageScript(t, node, pageVars(t, `CEIL_MIN = [^;\n]+`)+`
var document = {}, seatMenu, ch, moved;
function none() { return null; }
var boostOf = none, seatReset = none, ceilOf = none, ceilValue = none, pauseOf = none, windowResets = none, draftEnd = none,
  refreshSpanRow = none, refreshBoostScope = none, windowShort = none, andList = none;
function nowMs() { return 0; }
function menuStuck() { return []; }
function sortedWindows() { return []; }
function menuChanges() { return ch; }
function loneNote() { return "warning"; }
function firstMenuControl() { return { focus: function () { moved++; } }; }
`+pageFunctions(t, "refreshSeatMenu")+`
function show(pause, raw, focused) {
  var row = { key: "w", w: {}, sel: { setAttribute: none, removeAttribute: none, toggleAttribute: none }, until: {}, forRow: {}, btns: [] };
  ch = { rows: { w: { lv: "10" } }, ceil: {}, boost: null, pause: pause };
  seatMenu = { el: { contains: function (x) { return x === focused; } }, rows: [row], dRaw: raw, dLv: {}, dSpan: {}, save: {}, why: {},
    dPause: null, dBoost: null, ceilLone: {}, pauseLone: {} };
  document.activeElement = focused;
  moved = 0;
  refreshSeatMenu({});
  return [seatMenu.ceilLone.textContent || "", seatMenu.pauseLone.textContent || "", moved].join();
}
var bad = { w: String(CEIL_MAX + 1) }, fails = [];
var control = function (off, hidden) { return { disabled: off, closest: function () { return hidden ? {} : null; } }; };
[["1h", {}, null, ",warning,0"], ["off", {}, null, "warning,,0"], [null, {}, null, "warning,,0"], ["1h", bad, null, ",,0"], [null, bad, null, ",,0"],
 [null, {}, control(false, false), "warning,,0"], [null, {}, control(true, false), "warning,,1"], [null, {}, control(false, true), "warning,,1"]].forEach(function (c) {
  var got = show(c[0], c[1], c[2]);
  if (got !== c[3]) fails.push(JSON.stringify(c) + " shows " + got);
});
console.log(fails.length ? fails.join("\n") : "ok");
`)
}
