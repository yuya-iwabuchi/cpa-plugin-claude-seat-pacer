package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/pace"
)

// TestPageCurveMatchesTheScorer runs the page's target curve under node and
// holds it to pace.Target for every shape, landings either side of full, the
// curve held at full and not, and points curves mixing every segment kind, so
// the line the charts draw is the one the pick is scored against.
func TestPageCurveMatchesTheScorer(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	type point struct {
		Cfg     map[string]any `json:"cfg"`
		Elapsed float64        `json:"e"`
		Want    float64        `json:"want"`
	}
	var points []point
	for _, shape := range []string{model.ShapeLinear, model.ShapePower, model.ShapeSigmoid} {
		for _, landing := range []float64{0.9, 1, 1.1, 2} {
			for _, hold := range []bool{false, true} {
				cfg := model.Defaults().Pace
				cfg.Shape, cfg.LandingTarget, cfg.HoldAtFull, cfg.CurveExponent = shape, landing, hold, 2
				js := map[string]any{"shape": shape, "landing_target": landing, "hold_at_full": hold,
					"curve_exponent": cfg.CurveExponent, "steepness": cfg.Steepness}
				for step := 0; step <= 20; step++ {
					e := float64(step) / 20
					points = append(points, point{js, e, pace.Target(cfg, e)})
				}
			}
		}
	}
	for _, entries := range [][]string{
		{"0:0", "3.5:30", "5:100 smooth", "6:100 straight", "7:150 step"},
		{"0.5:40", "1:41", "4:42", "4.2:100", "7:101"},
		{"5:100 straight"},
		{"2:10 step", "4:60", "6.36:100", "7:110 straight"},
		{"2:10 via 2:0 pull 10", "4:90 via 2:90 pull 0.1", "5:95", "7:120 via 5:120 pull 3"},
		{"3.5:30 via 3.5:0", "7:100 via 4:30 pull 2.5"},
	} {
		cfg := model.Defaults()
		cfg.Pace.Shape, cfg.Pace.Points = model.ShapePoints, entries
		if w := cfg.Normalize(); len(w) != 0 {
			t.Fatalf("Normalize(%q) warned %q", entries, w)
		}
		js := map[string]any{"shape": model.ShapePoints, "curve": cfg.Pace.Curve, "landing_target": 1.1, "hold_at_full": true}
		for step := 0; step <= 70; step++ {
			e := float64(step) / 70
			points = append(points, point{js, e, pace.Target(cfg.Pace, e)})
		}
	}
	want, err := json.Marshal(points)
	if err != nil {
		t.Fatal(err)
	}
	src := "function num(v) { return typeof v === \"number\" && isFinite(v); }\n" +
		"function clamp(v, lo, hi) { return v < lo ? lo : (v > hi ? hi : v); }\n" +
		pageFunctions(t, "landingOf", "shapeAt", "pointsAt", "guidedAt", "curveTangents", "rawTarget", "targetAt", "curveTop", "fullAt") + `
var fails = [];
` + "var points = " + string(want) + `;
points.forEach(function (p) {
  var got = targetAt(p.cfg, p.e);
  if (Math.abs(got - p.want) > 1e-9) fails.push(JSON.stringify(p.cfg) + " at " + p.e + ": got " + got + ", want " + p.want);
  if (p.e === 1 && Math.abs(curveTop(p.cfg) - p.want) > 1e-9) fails.push(JSON.stringify(p.cfg) + ": curveTop " + curveTop(p.cfg) + ", want " + p.want);
  var full = fullAt(p.cfg);
  if (full !== null && Math.abs(Math.min(targetAt(p.cfg, full), 1) - 1) > 1e-6) fails.push(JSON.stringify(p.cfg) + ": fullAt " + full + " is not where the curve reaches full");
});
if (fails.length) { console.log(fails.join("\n")); process.exit(1); }
`
	file := filepath.Join(t.TempDir(), "curve.js")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, file).CombinedOutput(); err != nil {
		t.Errorf("page curve: %v\n%s", err, out)
	}
}

// TestPageTuneSaveBody runs the page's tuning save body under node: changes go
// into a nested pace mapping where the block has one, removing a dotted twin,
// and are dotted keys where it has none.
func TestPageTuneSaveBody(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	src := pageFunctions(t, "tuneSaveBody") + `
var fails = [];
function eq(name, got, want) {
  if (JSON.stringify(got) !== JSON.stringify(want)) fails.push(name + ": got " + JSON.stringify(got) + ", want " + JSON.stringify(want));
}
var changed = [["landing_target", "pace.landing-target"], ["hold_at_full", "pace.hold-at-full"]];
var draft = { landing_target: 1.3, hold_at_full: true, shape: "linear" };
eq("no block", tuneSaveBody(null, changed, draft), { "pace.landing-target": 1.3, "pace.hold-at-full": true });
eq("flat block", tuneSaveBody({ enabled: true, "pace.shape": "power" }, changed, draft), { "pace.landing-target": 1.3, "pace.hold-at-full": true });
var block = { enabled: true, pace: { shape: "sigmoid", "landing-target": 1.1 }, "pace.landing-target": 1.2 };
eq("nested block", tuneSaveBody(block, changed, draft),
  { "pace.landing-target": null, pace: { shape: "sigmoid", "landing-target": 1.3, "hold-at-full": true } });
eq("nested block untouched", block.pace, { shape: "sigmoid", "landing-target": 1.1 });
if (fails.length) { console.log(fails.join("\n")); process.exit(1); }
`
	file := filepath.Join(t.TempDir(), "tune.js")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, file).CombinedOutput(); err != nil {
		t.Errorf("tune save body: %v\n%s", err, out)
	}
}

// TestPagePointsPlanParses runs the page's points plan under node and holds
// the curve it draws to the one model.ParsePoints reads from the entries it
// writes, points that rounding brings together included, so a saved curve
// runs as it was drawn.
func TestPagePointsPlanParses(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	src := "var CURVE_DAYS = 7;\n" + pageFunctions(t, "pointDay", "pointPct", "pointsPlan") + `
var plans = [
  [{ x: 0, y: 0, kind: "" }, { x: 0.3, y: 0.2, kind: "smooth" }, { x: 6.36 / 7, y: 1, kind: "straight" }, { x: 1, y: 1.10003, kind: "step" }],
  [{ x: 0, y: 0, kind: "" }, { x: 1 / 3, y: 0.123456, kind: "step" }, { x: 1, y: 2.5, kind: "smooth" }],
  // Rounding puts these on one day, and the second below the first.
  [{ x: 0, y: 0, kind: "" }, { x: 1.001 / 7, y: 0.3, kind: "smooth" }, { x: 1.004 / 7, y: 0.29996, kind: "straight" }, { x: 6.999 / 7, y: 1, kind: "straight" }, { x: 1, y: 1, kind: "straight" }],
  // Guides that round outside their stretch, and one whose stretch's start rounds away.
  [{ x: 0, y: 0, kind: "" }, { x: 2 / 7, y: 0.2, kind: "guided", guide: { x: 2.004 / 7, y: 0.00001, pull: 1.234 } },
   { x: 5 / 7, y: 0.9, kind: "guided", guide: { x: 1.996 / 7, y: 0.95, pull: 1 } }, { x: 1, y: 1.3, kind: "guided", guide: { x: 6 / 7, y: 1, pull: 12 } }],
  [{ x: 0, y: 0, kind: "" }, { x: 1.001 / 7, y: 0.3, kind: "smooth" }, { x: 1.004 / 7, y: 0.4, kind: "guided", guide: { x: 1.002 / 7, y: 0.35, pull: 0.5 } }, { x: 1, y: 1, kind: "guided", guide: { x: 0.5 / 7, y: 0.2, pull: 1 } }]
].map(pointsPlan);
console.log(JSON.stringify(plans));
`
	file := filepath.Join(t.TempDir(), "plan.js")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, file).CombinedOutput()
	if err != nil {
		t.Fatalf("points plan: %v\n%s", err, out)
	}
	var plans []struct {
		Points []string           `json:"points"`
		Curve  []model.CurvePoint `json:"curve"`
	}
	if err := json.Unmarshal(out, &plans); err != nil {
		t.Fatalf("points plan output %s: %v", out, err)
	}
	var drawn []struct {
		Curve json.RawMessage `json:"curve"`
	}
	if err := json.Unmarshal(out, &drawn); err != nil {
		t.Fatal(err)
	}
	var pairs []string
	for i, p := range plans {
		got, err := model.ParsePoints(p.Points)
		if err != nil {
			t.Errorf("ParsePoints(%q): %v", p.Points, err)
			continue
		}
		if !reflect.DeepEqual(got, p.Curve) {
			t.Errorf("ParsePoints(%q) = %+v, page draws %+v", p.Points, got, p.Curve)
		}
		pairs = append(pairs, "["+string(drawn[i].Curve)+","+string(hostJSON(t, got))+"]")
	}
	// The status reaches the page re-encoded with each point's keys in
	// alphabetical order, and the page still takes the running curve for the
	// one it saved.
	src = pageFunctions(t, "sameCurve") + "var pairs = [" + strings.Join(pairs, ",") + `];
var bad = pairs.filter(function (p) { return !sameCurve(p[0], p[1]); });
var moved = pairs.filter(function (p) { var c = JSON.parse(JSON.stringify(p[1])); c[c.length - 1].y += 1e-9; return sameCurve(p[0], c); });
if (bad.length || moved.length) { console.log(JSON.stringify({ unequal: bad, movedEqual: moved.length })); process.exit(1); }
`
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, file).CombinedOutput(); err != nil {
		t.Errorf("same curve: %v\n%s", err, out)
	}
}

// hostJSON encodes v as the host passes a management body to the page:
// decoded into maps and encoded again, which orders every object's keys.
func hostJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(generic)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPageSessionLineMatchesTheScorer holds the page's 5h line to
// pace.SessionLine, its reading of a score's points over the line to
// pace.OverSessionLine, the 5-hour lane's state to that reading, and the time an idle seat takes to come back under it
// to the instant the scorer stops counting it.
func TestPageSessionLineMatchesTheScorer(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cfg := model.Defaults().Pace
	cfg.SessionWeight = 1
	score := func(elapsed, used float64, weekly bool, at time.Time) model.Score {
		left := time.Duration((1 - elapsed) * float64(model.SessionDuration))
		snap := model.AuthSnapshot{AuthID: "seat", Source: model.SourceUsageEndpoint, Windows: []model.Window{
			{Kind: model.WindowSession, Utilization: used, ResetsAt: now.Add(left), Duration: model.SessionDuration},
		}}
		if weekly {
			snap.Windows = append(snap.Windows, model.Window{Kind: model.WindowWeekly, Utilization: 0.3, ResetsAt: now.Add(72 * time.Hour), Duration: model.WeeklyDuration})
		}
		return pace.ScoreAuth(cfg, snap, "claude-opus-5-6", at)
	}
	type row struct {
		Elapsed float64     `json:"e"`
		Line    float64     `json:"line"`
		Score   model.Score `json:"score"`
		Over    float64     `json:"over"`
		Resets  int64       `json:"resets"`
		// Back is the whole minutes until the line passes an idle seat, zero
		// where the window resets first.
		Back int `json:"back"`
	}
	var rows []row
	for _, weekly := range []bool{true, false} {
		for step := 0; step <= 20; step++ {
			for _, used := range []float64{0, 0.05, 0.3, 0.55, 0.95} {
				e := float64(step) / 20
				left := time.Duration((1 - e) * float64(model.SessionDuration))
				r := row{Elapsed: e, Line: pace.SessionLine(e), Score: score(e, used, weekly, now), Resets: now.Add(left).UnixMilli()}
				r.Over = pace.OverSessionLine(r.Score)
				for m := 1; r.Over > 0 && time.Duration(m)*time.Minute < left; m++ {
					if pace.OverSessionLine(score(e, used, weekly, now.Add(time.Duration(m)*time.Minute))) < 1e-9 {
						r.Back = m
						break
					}
				}
				rows = append(rows, r)
			}
		}
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	src := "var H_HOUR = 3600000, PACE_BAND = 0.02;\n" +
		"function lineOn() { return true; }\n" +
		"function gatedOnly(w, ws) { return !!ws && !(ws.weight > 0); }\n" +
		"function num(v) { return typeof v === \"number\" && isFinite(v); }\n" +
		"function clamp(v, lo, hi) { return v < lo ? lo : (v > hi ? hi : v); }\n" +
		"function sessionOnly(sc) { return !!(sc && sc.session_only); }\n" +
		"function counted(ws) { return !!ws && num(ws.slack) && ws.weight > 0; }\n" +
		"function durText(s) { return Math.round(s / 60) + \"m\"; }\n" +
		pageFunctions(t, "sessionLine", "onLine", "overLine", "lineBackText", "laneState") + `
var fails = [], now = ` + strconv.FormatInt(now.UnixMilli(), 10) + `, rows = ` + string(data) + `;
rows.forEach(function (r) {
  var ws = overLine(r.score), over = ws ? -ws.slack : 0;
  if (Math.abs(sessionLine(r.e) - r.line) > 1e-9) fails.push("line at " + r.e + ": " + sessionLine(r.e) + ", want " + r.line);
  var w = r.score.windows[0], lane = laneState(w, w), capped = !sessionOnly(r.score);
  if (capped && lane !== (r.over > 0 ? "lineOver" : "lineUnder")) fails.push("lane at " + r.e + " over " + r.over + ": " + lane);
  if (Math.abs(over - r.over) > 1e-9) fails.push("over at " + r.e + ": " + over + ", want " + r.over);
  var back = over > 0 ? lineBackText(over, new Date(r.resets), now) : "";
  var want = r.back ? "back under in " + r.back + "m if idle" : "";
  if (over > 1e-9 && back !== want) fails.push("back at " + r.e + " over " + over + ": " + back + ", want " + want);
});
if (fails.length) { console.log(fails.join("\n")); process.exit(1); }
`
	file := filepath.Join(t.TempDir(), "line.js")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, file).CombinedOutput(); err != nil {
		t.Errorf("page 5h line: %v\n%s", err, out)
	}
}

// TestPagePlaceWithoutTheLine holds the place the page gives a seat without
// the 5h line to the scorer's ranking of the same readings with
// SessionWeight at zero, at hours and days where two seats tie on their week.
func TestPagePlaceWithoutTheLine(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	lined := model.Defaults().Pace
	lined.SessionWeight = 1
	off := lined
	off.SessionWeight = 0
	type entry struct {
		ID    string      `json:"auth_id"`
		Score model.Score `json:"score"`
		Want  int         `json:"want"`
	}
	var pools [][]entry
	changed := false
	for hour := 1; hour <= 4; hour++ {
		for day := 1; day <= 7; day++ {
			snaps := map[string]model.AuthSnapshot{}
			var ids []string
			for i, seat := range []struct{ used5, used7 float64 }{{0.95, 0.30}, {0.60, 0.20}, {0.05, 0.25}, {1, 0.10}, {0.83, 0}, {0.10, 0}} {
				id := "seat-" + strconv.Itoa(i)
				ids = append(ids, id)
				snaps[id] = model.AuthSnapshot{AuthID: id, Source: model.SourceUsageEndpoint, Windows: []model.Window{
					{Kind: model.WindowSession, Utilization: seat.used5, ResetsAt: now.Add(time.Duration(hour) * 71 * time.Minute), Duration: model.SessionDuration},
					{Kind: model.WindowWeekly, Utilization: seat.used7, ResetsAt: now.Add(time.Duration(day) * 23 * time.Hour), Duration: model.WeeklyDuration},
				}}
			}
			want := map[string]int{}
			for i, s := range pace.Rank(off, snaps, ids, "claude-opus-5-6", now) {
				want[s.AuthID] = i + 1
			}
			var seats []entry
			for i, s := range pace.Rank(lined, snaps, ids, "claude-opus-5-6", now) {
				seats = append(seats, entry{ID: s.AuthID, Score: s, Want: want[s.AuthID]})
				changed = changed || want[s.AuthID] != i+1
			}
			pools = append(pools, seats)
		}
	}
	if !changed {
		t.Fatal("the line changes no place, so the pools prove nothing")
	}
	data, err := json.Marshal(pools)
	if err != nil {
		t.Fatal(err)
	}
	runPageScript(t, node, "var pools = "+string(data)+`, seatOrderByID = {}, bad = [];
function num(v) { return typeof v === "number" && isFinite(v); }
function famScore(a) { return a.score; }
function sessionOnly(sc) { return !!(sc && sc.session_only); }
function opHeld() { return false; }
function counted(ws) { return !!ws && num(ws.slack) && ws.weight > 0; }
function routingAuths(st) { return st.auths; }
`+pageFunctions(t, "rankAuths", "isFree", "overLine", "placeOffLine")+`
pools.forEach(function (seats, p) {
  var byFam = { "": {} };
  seats.forEach(function (a, i) { seatOrderByID[a.auth_id] = Number(a.auth_id.slice(5)); byFam[""][a.auth_id] = i; });
  seats.forEach(function (a) {
    var got = placeOffLine({ auths: seats }, { byFam: byFam }, a, "");
    if (got !== a.want) bad.push([p, a.auth_id, got, a.want]);
  });
});
console.log(bad.length ? "place without the line: " + JSON.stringify(bad) : "ok");
`)
}
