package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// staleEnd is an end the ceiling stub refuses as changed.
var staleEnd = time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)

// ceilingSource is a stubSource that takes ceilings.
type ceilingSource struct {
	stubSource
	set     map[string]float64
	cleared []string
	spans   map[string]string
	wants   map[string]time.Time
}

func (s *ceilingSource) SetCeiling(authID, window string, level float64, span string, want *time.Time, now time.Time) (model.Ceiling, error) {
	if span == "2d" {
		return model.Ceiling{}, errors.New("unknown boost span")
	}
	if want != nil {
		if want.Equal(staleEnd) {
			return model.Ceiling{}, model.ErrCeilingEndChanged
		}
		s.wants[authID+" "+window] = *want
	}
	s.set[authID+" "+window] = level
	s.spans[authID+" "+window] = span
	return model.Ceiling{AuthID: authID, Levels: map[string]model.CeilingLevel{window: {Level: level, Span: span}}, SetAt: now}, nil
}

func (s *ceilingSource) ClearCeiling(authID, window string, want *time.Time, _ time.Time) (bool, error) {
	if want != nil && want.Equal(staleEnd) {
		return false, model.ErrCeilingEndChanged
	}
	s.cleared = append(s.cleared, authID+" "+window)
	return true, nil
}

// The page names a seat by its published id, and the route sets the level on
// the window it names of the ceiling on the credential that id stands for,
// answering in published ids only.
func TestCeilingRouteResolvesThePublishedID(t *testing.T) {
	t.Parallel()
	src := &ceilingSource{stubSource: stubSource{status: idStatus()}, set: map[string]float64{}, spans: map[string]string{}, wants: map[string]time.Time{}}
	h := testHandler(src)

	rec := post(h, "/api/ceiling?seat="+testID(seatAID)+"&window=weekly_scoped:Fable&level=85")
	if rec.Code != http.StatusOK || src.set[seatAID+" weekly_scoped:Fable"] != 0.85 || src.spans[seatAID+" weekly_scoped:Fable"] != "" {
		t.Fatalf("set: code %d, set %v, body %s", rec.Code, src.set, rec.Body)
	}
	if strings.Contains(rec.Body.String(), seatAID) {
		t.Errorf("ceiling response %s names the credential id", rec.Body)
	}
	var got struct {
		Seat    string         `json:"seat"`
		Ceiling *model.Ceiling `json:"ceiling"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Seat != testID(seatAID) || got.Ceiling == nil ||
		got.Ceiling.AuthID != testID(seatAID) || got.Ceiling.Levels["weekly_scoped:Fable"].Level != 0.85 {
		t.Errorf("ceiling response = %s (%v), want the seat and its ceiling under the published id", rec.Body, err)
	}

	if rec := post(h, "/api/ceiling?seat="+testID(seatBID)+"&window=five_hour&level=off"); rec.Code != http.StatusOK || len(src.cleared) != 1 || src.cleared[0] != seatBID+" five_hour" {
		t.Errorf("clear: code %d, cleared %v", rec.Code, src.cleared)
	}
	for _, tc := range []struct {
		target string
		code   int
	}{
		{"/api/ceiling?seat=" + seatAID + "&window=seven_day&level=90", http.StatusNotFound},
		{"/api/ceiling?window=seven_day&level=90", http.StatusNotFound},
		{"/api/ceiling?seat=" + testID(seatAID) + "&window=seven_day&level=0", http.StatusBadRequest},
		{"/api/ceiling?seat=" + testID(seatAID) + "&window=seven_day&level=100", http.StatusBadRequest},
		{"/api/ceiling?seat=" + testID(seatAID) + "&window=seven_day&level=0.9", http.StatusBadRequest},
		{"/api/ceiling?seat=" + testID(seatAID) + "&window=seven_day", http.StatusBadRequest},
		{"/api/ceiling?seat=" + testID(seatAID) + "&level=90", http.StatusBadRequest},
		{"/api/ceiling?seat=" + testID(seatAID) + "&window=weekly_scoped&level=90", http.StatusBadRequest},
		{"/api/ceiling?seat=" + testID(seatAID) + "&window=weekly_scoped:fable&level=90", http.StatusBadRequest},
	} {
		if rec := post(h, tc.target); rec.Code != tc.code {
			t.Errorf("POST %s: code %d, want %d", tc.target, rec.Code, tc.code)
		}
	}
	if rec := post(h, "/api/ceiling?seat="+testID(seatAID)+"&window=five_hour&level=80&span=1h"); rec.Code != http.StatusOK || src.spans[seatAID+" five_hour"] != "1h" || strings.Contains(rec.Body.String(), seatAID) {
		t.Errorf("span: code %d, spans %v, body %s", rec.Code, src.spans, rec.Body)
	}
	for _, target := range []string{
		"/api/ceiling?seat=" + testID(seatAID) + "&window=seven_day&level=90&span=2d",
		"/api/ceiling?seat=" + testID(seatAID) + "&window=seven_day&level=off&span=1h",
		"/api/ceiling?seat=" + testID(seatAID) + "&span=1h",
	} {
		if rec := post(h, target); rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s: code %d, want 400", target, rec.Code)
		}
	}
	if len(src.cleared) != 1 {
		t.Errorf("a refused clear reached the source: %v", src.cleared)
	}
	if len(src.set) != 2 {
		t.Errorf("a refused level reached the source: %v", src.set)
	}
	for _, target := range []string{
		"/api/ceiling?seat=" + testID(seatAID) + "&window=seven_day&level=90&until=soon",
		"/api/ceiling?seat=" + testID(seatAID) + "&window=seven_day&level=off&until=soon",
	} {
		if rec := post(h, target); rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s: code %d, want 400", target, rec.Code)
		}
	}
	if rec := post(h, "/api/ceiling?seat="+testID(seatAID)+"&window=seven_day&level=off&until="+staleEnd.Format(time.RFC3339)); rec.Code != http.StatusConflict || len(src.cleared) != 1 {
		t.Errorf("a clear of a level that has changed: code %d, cleared %v; want 409 and the level kept", rec.Code, src.cleared)
	}
	if rec := post(h, "/api/ceiling?seat="+testID(seatAID)+"&window=seven_day&level=off&until=none"); rec.Code != http.StatusOK || len(src.cleared) != 2 {
		t.Errorf("a clear of the level as read: code %d, cleared %v", rec.Code, src.cleared)
	}
	end := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	if rec := post(h, "/api/ceiling?seat="+testID(seatAID)+"&window=five_hour&level=80&until="+end.Format(time.RFC3339)); rec.Code != http.StatusOK || !src.wants[seatAID+" five_hour"].Equal(end) {
		t.Errorf("until: code %d, wants %v", rec.Code, src.wants)
	}
	if rec := post(h, "/api/ceiling?seat="+testID(seatAID)+"&window=seven_day&level=80&until=none"); rec.Code != http.StatusOK || !src.wants[seatAID+" seven_day"].IsZero() {
		t.Errorf("until none: code %d, wants %v", rec.Code, src.wants)
	}
	if rec := post(h, "/api/ceiling?seat="+testID(seatAID)+"&window=five_hour&level=80&until="+staleEnd.Format(time.RFC3339)); rec.Code != http.StatusConflict {
		t.Errorf("a changed end: code %d, want 409", rec.Code)
	}
	if _, ok := src.wants[seatAID+" weekly_scoped:Fable"]; ok {
		t.Errorf("a level with no until carried one: %v", src.wants)
	}
	if rec := get(t, h, "/api/ceiling?seat="+testID(seatAID)+"&window=seven_day&level=90"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: code %d, want 405", rec.Code)
	}
	if rec := post(testHandler(&stubSource{status: idStatus()}), "/api/ceiling?seat="+testID(seatAID)+"&window=seven_day&level=90"); rec.Code != http.StatusNotImplemented {
		t.Errorf("a source that takes no ceilings: code %d, want 501", rec.Code)
	}
}

// The page offers a ceiling on a model-family window only for the families
// the route takes, so its list is model.Families.
func TestPageCeilingFamilies(t *testing.T) {
	t.Parallel()
	m := regexp.MustCompile(`\n  var CEIL_FAMILIES = (\[[^\]\n]*\]);`).FindSubmatch(indexHTML)
	if m == nil {
		t.Fatal("index.html has no CEIL_FAMILIES list")
	}
	var fams []string
	if err := json.Unmarshal(m[1], &fams); err != nil {
		t.Fatalf("CEIL_FAMILIES = %s: %v", m[1], err)
	}
	if !slices.Equal(fams, model.Families) {
		t.Errorf("CEIL_FAMILIES = %q, want model.Families %q", fams, model.Families)
	}
}

// The page takes a level as the whole percents model.ValidCeilingLevel
// takes, so a level it offers is one the route accepts.
func TestPageCeilingBounds(t *testing.T) {
	t.Parallel()
	m := regexp.MustCompile(`\n  var CEIL_MIN = (\d+), CEIL_MAX = (\d+);`).FindSubmatch(indexHTML)
	if m == nil {
		t.Fatal("index.html has no CEIL_MIN and CEIL_MAX")
	}
	lo, hi := string(m[1]), string(m[2])
	if want := fmt.Sprint(math.Round(model.CeilingMin * 100)); lo != want {
		t.Errorf("CEIL_MIN = %s, want model.CeilingMin %s", lo, want)
	}
	if want := fmt.Sprint(math.Round(model.CeilingMax * 100)); hi != want {
		t.Errorf("CEIL_MAX = %s, want model.CeilingMax %s", hi, want)
	}
}

// The page reads a seat as held at its ceiling for a family exactly where
// model.Ceiling.Reached does, so a hold chip, a row's tint and a binding's
// "moves" note name what the pick does.
func TestPageCeilingMatchesTheRuntime(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	later, earlier := now.Add(2*time.Hour), now.Add(-time.Minute)
	session := func(u float64, reset time.Time) model.Window {
		return model.Window{Kind: model.WindowSession, Utilization: u, ResetsAt: reset}
	}
	weekly := func(u float64) model.Window {
		return model.Window{Kind: model.WindowWeekly, Utilization: u, ResetsAt: now.Add(48 * time.Hour)}
	}
	fable := func(u float64) model.Window {
		return model.Window{Kind: model.WindowWeeklyScoped, Scope: model.FamilyFable, Utilization: u, ResetsAt: now.Add(48 * time.Hour)}
	}
	at := func(key string, level float64, until time.Time) map[string]model.CeilingLevel {
		return map[string]model.CeilingLevel{key: {Level: level, Until: until}}
	}
	cases := []struct {
		name    string
		windows []model.Window
		levels  map[string]model.CeilingLevel
	}{
		{"5h past its level", []model.Window{session(0.93, later)}, at("five_hour", 0.9, time.Time{})},
		{"5h under its level", []model.Window{session(0.89, later)}, at("five_hour", 0.9, time.Time{})},
		{"5h exactly at its level", []model.Window{session(0.9, later)}, at("five_hour", 0.9, time.Time{})},
		{"5h past a level still timed", []model.Window{session(0.93, later)}, at("five_hour", 0.9, later)},
		{"5h past a level that ended", []model.Window{session(0.93, later)}, at("five_hour", 0.9, earlier)},
		{"5h past its level after its reset", []model.Window{session(0.93, earlier)}, at("five_hour", 0.9, time.Time{})},
		{"7d full past its level", []model.Window{weekly(1.0)}, at("seven_day", 0.95, time.Time{})},
		{"Fable past its level", []model.Window{weekly(0.4), fable(0.85)}, at("weekly_scoped:Fable", 0.8, time.Time{})},
		{"Fable level on 7d", []model.Window{weekly(0.85)}, at("weekly_scoped:Fable", 0.8, time.Time{})},
		{"7d level under Fable", []model.Window{weekly(0.4), fable(0.85)}, at("seven_day", 0.8, time.Time{})},
	}
	families := []string{"", model.FamilyFable, model.FamilyOpus}
	type seat struct {
		Snapshot struct {
			Windows []model.Window `json:"windows"`
		} `json:"snapshot"`
		Ceiling model.Ceiling `json:"ceiling"`
	}
	var seats []seat
	var want []bool
	for _, c := range cases {
		var s seat
		s.Snapshot.Windows = c.windows
		s.Ceiling = model.Ceiling{AuthID: "a", Levels: c.levels, SetAt: now.Add(-time.Hour)}
		seats = append(seats, s)
		for _, fam := range families {
			want = append(want, s.Ceiling.Reached(c.windows, fam, now))
		}
	}
	data, err := json.Marshal(seats)
	if err != nil {
		t.Fatal(err)
	}
	famList := regexp.MustCompile(`\n  var CEIL_FAMILIES = [^;\n]+;`).Find(indexHTML)
	if famList == nil {
		t.Fatal("index.html has no CEIL_FAMILIES list")
	}
	fams, _ := json.Marshal(families)
	src := fmt.Sprintf("var STANDARD = \"\";%s\nvar NOW = %d;\n", famList, now.UnixMilli()) +
		"function nowMs() { return NOW; }\n" +
		"function num(v) { return typeof v === \"number\" && isFinite(v); }\n" +
		"function sortedWindows(list) { return (list || []).slice(); }\n" +
		pageFunctions(t, "parseT", "ceilKey", "ceilOf", "ceilingFor", "windowRolled", "atCeiling", "appliesTo", "ceilReached") +
		fmt.Sprintf("\nvar out = [];\n%s.forEach(function (a) { %s.forEach(function (f) { out.push(ceilReached(a, f)); }); });\n"+
			"console.log(JSON.stringify(out));\n", data, fams)
	file := filepath.Join(t.TempDir(), "ceiling.js")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := exec.Command(node, file).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got []bool
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("node printed %s: %v", raw, err)
	}
	for i, c := range cases {
		for j, fam := range families {
			if k := i*len(families) + j; k >= len(got) || got[k] != want[k] {
				t.Errorf("%s, family %q: page reached = %v, runtime = %v", c.name, fam, k < len(got) && got[k], want[k])
			}
		}
	}
}
