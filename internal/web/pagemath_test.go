package web

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// pageFunctions returns the source of each named top-level function of the
// page's script, which the script indents by two spaces and closes with a
// brace at that indent.
func pageFunctions(t *testing.T, names ...string) string {
	t.Helper()
	var b strings.Builder
	for _, name := range names {
		start := regexp.MustCompile(`\n  function ` + name + `\(`).FindIndex(indexHTML)
		if start == nil {
			t.Fatalf("page has no function %s", name)
		}
		end := bytes.Index(indexHTML[start[0]:], []byte("\n  }\n"))
		if end < 0 {
			t.Fatalf("function %s has no end", name)
		}
		b.Write(indexHTML[start[0] : start[0]+end+5])
	}
	return b.String()
}

// TestPageMath runs the page's pure time and quota arithmetic under node
// against known answers, once in each of two zones: one whose
// daylight-saving changes keep midnight, and one whose spring change skips
// it.
func TestPageMath(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	tolerance := regexp.MustCompile(`\n  var RESET_TOLERANCE_MS = [^;\n]+;`).Find(indexHTML)
	if tolerance == nil {
		t.Fatal("page has no RESET_TOLERANCE_MS")
	}
	src := "var H_HOUR = 3600000, H_DAY = 86400000;" + string(tolerance) + "\n" +
		"function num(v) { return typeof v === \"number\" && isFinite(v); }\n" +
		pageFunctions(t, "bucketStart", "bucketAfter", "levelSteps", "stepAt", "stackSeries", "returnSchedule",
			"poolSize", "mergeSpans", "intersectSpans", "spanTime", "histPresets", "histAhead", "levelStart", "lockTrace",
			"parseT", "estimatedAt", "fullRuns", "cutFull", "windowLocks", "settledStart", "settleSpans", "stackLocks", "rosterOff",
			"spendRateAt", "shareRises", "hostSteps", "bucketTally") + `
var fails = [];
function eq(name, got, want) {
  if (JSON.stringify(got) !== JSON.stringify(want)) fails.push(name + ": got " + JSON.stringify(got) + ", want " + JSON.stringify(want));
}
var local = function (y, mo, d, h, mi) { return new Date(y, mo - 1, d, h, mi || 0).getTime(); };

// A day opens at midnight, a week on Monday at midnight.
eq("day of 3 AM", bucketStart(local(2026, 9, 30, 3), "day"), local(2026, 9, 30, 0));
eq("day of 11 PM", bucketStart(local(2026, 9, 30, 23), "day"), local(2026, 9, 30, 0));
eq("week of Sun", bucketStart(local(2026, 10, 4, 23), "week"), local(2026, 9, 28, 0));
eq("week of Mon", bucketStart(local(2026, 10, 5, 0, 30), "week"), local(2026, 10, 5, 0));
// Days and weeks tile the year: each bucket ends where the next starts, and
// stepping back from a bucket's start lands on the bucket before it.
["day", "week"].forEach(function (unit) {
  for (var b = bucketStart(local(2026, 1, 1, 12), unit), n = 0; b < local(2027, 1, 1, 0); b = bucketAfter(b, unit), n++) {
    var next = bucketAfter(b, unit);
    if (bucketStart(next, unit) !== next || bucketStart(next - 1, unit) !== b || bucketAfter(bucketStart(b - 1, unit), unit) !== b) {
      fails.push(unit + " bucket at " + new Date(b) + " does not tile");
      break;
    }
  }
});
if (process.env.TZ === "America/New_York") {
  // The day of the fall-back change is 25 hours and still ends at midnight.
  var fb = local(2026, 11, 1, 0);
  eq("DST day length", (bucketAfter(fb, "day") - fb) / H_HOUR, 25);
  eq("DST next day", bucketAfter(fb, "day"), local(2026, 11, 2, 0));
}
if (process.env.TZ === "America/Santiago") {
  // Sep 6 2026 has no midnight: it opens at 1 AM and is 23 hours, and its
  // week still opens at the Monday's midnight.
  var sk = local(2026, 9, 6, 12);
  eq("skipped midnight day", bucketStart(sk, "day"), local(2026, 9, 6, 1));
  eq("skipped midnight day length", (bucketAfter(bucketStart(sk, "day"), "day") - bucketStart(sk, "day")) / H_HOUR, 23);
  eq("skipped midnight day before", bucketAfter(bucketStart(sk - H_DAY, "day"), "day"), local(2026, 9, 6, 1));
  eq("skipped midnight week", [bucketStart(sk, "week"), bucketAfter(bucketStart(sk, "week"), "week")], [local(2026, 8, 31, 0), local(2026, 9, 7, 0)]);
  eq("week before skipped midnight", bucketStart(local(2026, 9, 7, 0) - 1, "week"), local(2026, 8, 31, 0));
}

// Spans merge where they meet and intersect to their overlap.
var m = mergeSpans([[5, 8], [0, 2], [1, 3], [8, 9]]);
eq("merge", m, [[0, 3], [5, 9]]);
eq("intersect", intersectSpans(m, [[2, 6], [8.5, 20]]), [[2, 3], [5, 6], [8.5, 9]]);
eq("span time", spanTime(m, 1, 6), 3);

// A level holds each reading, zero between windows, the present reading
// to the reset, and zero after it.
var wins = [{ samples: [{ t: 0, u: 0.2 }, { t: 10, u: 0.5 }], end: 20 }, { samples: [{ t: 30, u: 0.1 }] }];
var steps = levelSteps(wins, 0.4, 100, 50);
eq("steps", steps, [{ t: 0, u: 0.2 }, { t: 10, u: 0.5 }, { t: 20, u: 0 }, { t: 30, u: 0.1 }, { t: 50, u: 0.4 }, { t: 100, u: 0 }]);
eq("level before", stepAt(steps, -1), null);
eq("level between", stepAt(steps, 25), 0);
eq("level held", stepAt(steps, 99), 0.4);
eq("level after reset", stepAt(steps, 120), 0);
// With no present reading the level falls at the last window's end; with
// no history it starts at now.
eq("no reading", levelSteps([{ samples: [{ t: 0, u: 0.3 }], end: 40 }], null, null, 50), [{ t: 0, u: 0.3 }, { t: 40, u: 0 }]);
eq("no history", levelSteps([], 0.2, 90, 50), [{ t: 50, u: 0.2 }, { t: 90, u: 0 }]);
// A present reading whose reset has passed falls to zero at that reset.
eq("reset passed", levelSteps([{ samples: [{ t: 0, u: 0.3 }, { t: 10, u: 0.4 }], end: 50 }], 0.4, 30, 50),
  [{ t: 0, u: 0.3 }, { t: 10, u: 0.4 }, { t: 30, u: 0 }]);
eq("reset passed, no history", levelSteps([], 0.2, 40, 50), [{ t: 50, u: 0 }]);

// A day takes the rate of the nearest listed day before it, else the first's.
var rates = [{ kind: "seven_day", days: [[1000, 0.1], [2000, 0.2]] }, { kind: "weekly_scoped", scope: "Fable", days: [[1000, 0.5]] }];
var std = { kind: "seven_day", scope: "" }, fable = { kind: "weekly_scoped", scope: "Fable" };
eq("rate before the first day", spendRateAt(rates, std, 0), 0.1);
eq("rate on a day", spendRateAt(rates, std, 2000000), 0.2);
eq("rate after a gap", spendRateAt(rates, std, 1999000), 0.1);
eq("rate of no window", spendRateAt(rates, { kind: "weekly_scoped", scope: "Opus" }, 0), null);

// This host's part of a day's rises is its spend at the rate, over the
// seat's rise, never more than all of it, and nothing before the spend starts.
var d1 = local(2026, 9, 28, 0), d2 = local(2026, 9, 29, 0), hr = function (t) { return t / 1000; };
var share = function (view, spend, rises) {
  shareRises(rises, spend, view, { spend_from: new Date(d1 + H_HOUR).toISOString(),
    spend_rates: [{ kind: "seven_day", days: [[0, 0.01]] }, { kind: "weekly_scoped", scope: "Fable", days: [[0, 0.02]] }] });
  return rises.map(function (r) { return num(r.host) ? Number(r.host.toFixed(6)) : null; });
};
var week = function () {
  return [{ t: d1, from: 0, to: 0.1 }, { t: d1 + 2 * H_HOUR, from: 0.1, to: 0.3 }, { t: d1 + 9 * H_HOUR, from: 0.3, to: 0.5 }, { t: d2 + H_HOUR, from: 0.5, to: 0.6 }];
};
var spent = [{ family: "Opus", hours: [[hr(d1 + 2 * H_HOUR), 5], [hr(d2), 40]] }, { family: "Fable", hours: [[hr(d1 + 3 * H_HOUR), 5]] }];
eq("host share by day", share(std, spent, week()), [null, 0.05, 0.05, 0.1]);
eq("host share of a family's window", share(fable, spent, week()), [null, 0.05, 0.05, 0]);
eq("host share with no spend", share(std, [], week()), [null, 0, 0, 0]);
var unshared = week();
shareRises(unshared, spent, std, {});
eq("host share with no ledger", unshared, week());
// The host's level climbs by its part of each rise and falls with the level.
eq("host level", hostSteps([{ t: 0, u: 0.2 }, { t: 10, u: 0.5 }, { t: 20, u: 0 }, { t: 30, u: 0.1 }],
  [{ t: 10, host: 0.25 }, { t: 30, host: 0.1 }]), [{ t: 0, u: 0 }, { t: 10, u: 0.25 }, { t: 20, u: 0 }, { t: 30, u: 0.1 }]);

// A present reading a point under the last recorded one clears nothing.
eq("host level under a dip", hostSteps([{ t: 0, u: 0.53 }, { t: 10, u: 0.52 }], [{ t: 0, host: 0.5 }]), [{ t: 0, u: 0.5 }, { t: 10, u: 0.5 }]);
eq("host level past an early reset", hostSteps([{ t: 0, u: 0.53 }, { t: 10, u: 0.1 }], [{ t: 0, host: 0.5 }]), [{ t: 0, u: 0.5 }, { t: 10, u: 0 }]);

// Days add up to the span that holds them, for each seat and the pool.
var poolRenewal = function () { return 0; }, refusedSpans = function () { return []; };
var tallied = week();
share(std, spent, tallied);
var tally = function (t0, t1) { return bucketTally([{ rises: tallied, first: d1 }], std, [], d1, t0, t1, d2 + H_DAY); };
var whole = tally(d1, d2 + H_DAY), one = tally(d1, d2), two = tally(d2, d2 + H_DAY);
eq("host part of a span", [whole.host, whole.seats[0].host].map(function (v) { return v.toFixed(3); }), ["0.200", "0.200"]);
eq("host parts of its days", [one.host, two.host].map(function (v) { return v.toFixed(3); }), ["0.100", "0.100"]);

// A stack sums its lists at every breakpoint.
var st = stackSeries([[{ t: 0, u: 0.5 }], [{ t: 5, u: 1 }, { t: 8, u: 0 }]], 0, 10, [7]);
eq("stack ts", st.ts, [0, 5, 7, 8, 10]);
eq("stack top", st.tops[1], [0.5, 1.5, 1.5, 0.5, 0.5]);

// Only seats holding use with a reset ahead come back, soonest first.
var uses = [
  { cur: 0.3, resets: new Date(300), first: 0, a: "b" },
  { cur: 1, resets: new Date(200), first: 50, a: "a" },
  { cur: 0, resets: new Date(150), first: 0, a: "idle" },
  { cur: 0.5, resets: new Date(90), first: 0, a: "past" }
];
eq("returns", returnSchedule(uses, 100).map(function (r) { return r.a; }), ["a", "b"]);
eq("pool size", [poolSize(uses, 10, 100), poolSize(uses, 60, 100)], [3, 4]);
// A seat read now with no history is in the pool from now.
eq("pool size of a new seat", [poolSize([{ first: null, cur: 0.2 }], 50, 100), poolSize([{ first: null, cur: 0.2 }], 100, 100)], [0, 1]);

// Every span leads by one share of itself.
eq("leads", histPresets(true).concat(histPresets(false)).filter(function (p) { return p[1] !== Infinity; })
  .map(function (p) { return Math.round(histAhead(p[1]) / p[1] * 100); }), [15, 15, 15, 15, 15, 15, 15, 15, 15, 15]);

// A line comes to its present level at the riser into it, at its first
// reading, or after a clearing, and nowhere on a line at another level.
var at = function (t) { return t; }, pct = function (u) { return u * 100; };
var climb = [{ t: 0, u: 0.2 }, { t: 10, u: 0.2 }, { t: 10, u: 0.5 }, { t: 20, u: 0.5 }, { t: 20, u: 0.5 }, { t: 25, u: 0.5 }, { t: 25, u: 0.5 }];
var flat = [{ t: 0, u: 0.5 }, { t: 10, u: 0.5 }, { t: 10, u: 0.5 }, { t: 25, u: 0.5 }];
var cleared = [{ t: 0, u: 0.5 }, { t: 10, u: 0.5, fresh: true }, { t: 25, u: 0.5 }];
// A rise under half a pixel does not end a run, and one of half a pixel or
// more does.
var crept = [{ t: 0, u: 0.5 }, { t: 10, u: 0.5 }, { t: 10, u: 0.502 }, { t: 25, u: 0.502 }];
var stepped = [{ t: 0, u: 0.5 }, { t: 10, u: 0.5 }, { t: 10, u: 0.507 }, { t: 25, u: 0.507 }];
// A run at the level that ends before x does not reach it.
var dipped = [{ t: 0, u: 0.5 }, { t: 10, u: 0.5 }, { t: 10, u: 0.2, fresh: true }, { t: 20, u: 0.2 }, { t: 20, u: 0.5 }, { t: 25, u: 0.5 }];
eq("level start", [levelStart(climb, 25, 50, at, pct), levelStart(flat, 25, 50, at, pct), levelStart(cleared, 25, 50, at, pct),
  levelStart(climb, 25, 20, at, pct), levelStart(crept, 25, 50.2, at, pct), levelStart(stepped, 25, 50.7, at, pct), levelStart(dipped, 25, 50, at, pct),
  levelStart([], 25, 50, at, pct)],
  [10, 0, 10, 25, 0, 10, 20, 25]);

// A lock's path follows the line through each step, cut at the lock's ends,
// starts and ends past a riser at either end, breaks at a clearing, is one
// vertex for an instant, and is empty off the line.
var stepUp = [{ t: 0, u: 0.2 }, { t: 10, u: 0.2 }, { t: 10, u: 0.5 }, { t: 20, u: 0.5 }];
var clearedAt = [{ t: 0, u: 0.5 }, { t: 10, u: 0.5 }, { t: 10, u: 0, fresh: true }, { t: 20, u: 0 }];
eq("lock trace", [lockTrace(stepUp, 5, 15), lockTrace(clearedAt, 0, 20), lockTrace([{ t: 0, u: 0 }, { t: 10, u: 1 }], 5, 5),
  lockTrace(stepUp, 30, 40), lockTrace(stepUp, 10, 15), lockTrace(stepUp, 5, 10), lockTrace(stepUp, 10, 10)],
  [[[{ t: 5, u: 0.2 }, { t: 10, u: 0.2 }, { t: 10, u: 0.5 }, { t: 15, u: 0.5 }]],
    [[{ t: 0, u: 0.5 }, { t: 10, u: 0.5 }], [{ t: 10, u: 0 }, { t: 20, u: 0 }]],
    [[{ t: 5, u: 0.5 }]],
    [],
    [[{ t: 10, u: 0.5 }, { t: 15, u: 0.5 }]],
    [[{ t: 5, u: 0.2 }, { t: 10, u: 0.2 }]],
    [[{ t: 10, u: 0.5 }]]]);

// A window reads full from its first reading at full to the first under it,
// to an early clearing the next cycle opens with, or to its reset; an
// estimate is no reading, and a cycle with no reset gives nothing.
var T0 = Date.parse("2026-10-20T00:00:00Z") / 1000, hr = 3600;
var iso = function (s) { return new Date(s * 1000).toISOString(); };
var cyc = function (reset, samples, more) { return Object.assign({ resets_at: iso(T0 + reset), samples: samples.map(function (s) { return [T0 + s[0], s[1]]; }) }, more || {}); };
var ms = function (h) { return (T0 + h * hr) * 1000; };
eq("full to the reset", fullRuns({ cycles: [cyc(10 * hr, [[0, 0.5], [2 * hr, 1], [3 * hr, 1]])] }), [{ from: ms(2), to: ms(10), end: "reset" }]);
eq("full to a clearing", fullRuns({ cycles: [cyc(10 * hr, [[hr, 1]]), cyc(10 * hr, [[4 * hr, 0.1]])] }), [{ from: ms(1), to: ms(4), end: "cleared" }]);
// A next cycle opening within the tolerance of the reset is the reset, and a
// full reading at or past its cycle's end draws nothing.
eq("next cycle at the reset", fullRuns({ cycles: [cyc(10 * hr, [[hr, 1]]), cyc(17 * 24 * hr, [[10 * hr - 60, 0.1]])] }), [{ from: ms(1), to: ms(10), end: "reset" }]);
eq("full at the cycle's end", fullRuns({ cycles: [cyc(10 * hr, [[10 * hr, 1]])] }), []);
eq("full to a lower reading", fullRuns({ cycles: [cyc(10 * hr, [[hr, 1], [2 * hr, 0.9]])] }), [{ from: ms(1), to: ms(2), end: "fell" }]);
eq("an estimate is no reading", [fullRuns({ cycles: [cyc(10 * hr, [[hr, 1]], { estimated: true })] }),
  fullRuns({ cycles: [cyc(10 * hr, [[hr, 1], [3 * hr, 1]], { estimated_until: iso(T0 + 2 * hr) })] })],
  [[], [{ from: ms(3), to: ms(10), end: "reset" }]]);
eq("no reset", fullRuns({ cycles: [{ samples: [[T0 + hr, 1]] }] }), []);
// A run reaching its reset is ongoing until then; a refusal cuts it, the
// piece before ending as refused; a piece under the tolerance is dropped.
var run = [{ from: ms(1), to: ms(10), end: "reset" }];
eq("ongoing and past", [cutFull(run, [], ms(5)), cutFull(run, [], ms(11))],
  [[{ from: ms(1), to: ms(10), ended: "", full: true }], [{ from: ms(1), to: ms(10), ended: "reset", full: true }]]);
eq("cut by a refusal", cutFull(run, [{ from: ms(3), to: ms(5), ended: "served" }], ms(11)),
  [{ from: ms(1), to: ms(3), ended: "refused", full: true }, { from: ms(5), to: ms(10), ended: "reset", full: true }]);
eq("moments before a refusal", cutFull(run, [{ from: ms(1) + 60000, to: ms(10), ended: "reset" }], ms(11)), []);
// Full stretches keep their start, and so does a refusal a kept full piece
// runs into; a refusal alone, or one a dropped piece runs into, settles.
var lock = function (from, to, end) { return { from: (T0 + from * hr), to: (T0 + to * hr), end: end }; };
var starts = function (locks) { return locks.map(function (l) { return [l.full, l.keepStart]; }); };
eq("kept starts", starts(windowLocks({ locks: [lock(3, 5, "served")] }, run, ms(11))), [[false, true], [true, true], [true, true]]);
eq("settling starts", [starts(windowLocks({ locks: [lock(3, 5, "served")] }, [], ms(11))),
  starts(windowLocks({ locks: [lock(1 + 1 / 60, 10, "reset")] }, run, ms(11)))], [[[false, false]], [[false, false]]]);
// A refusal starts on the line at the first reading after it that rose, use
// from before it caught late; a span marked keepStart keeps its start.
var settled = [{ t0: 5, t1: 20 }, { t0: 5, t1: 20, keepStart: true }];
settleSpans(settled, [{ t: 0, u: 0.5 }, { t: 10, u: 0.6 }, { t: 20, u: 0.6 }], 20, 0.6);
eq("settled starts", settled.map(function (sp) { return sp.t0; }), [10, 5]);
// Stacked merges refusals before settling them, so two that overlap strike
// one unbroken stretch from the first rise, and draws a span marked
// keepStart from its own start.
var win = [{ start: 0, end: 40, samples: [{ t: 0, u: 0.5 }, { t: 25, u: 0.6 }, { t: 40, u: 0.6 }], endU: 0.6 }];
eq("stacked refusals", stackLocks([{ t0: 10, t1: 20 }, { t0: 15, t1: 30 }], win), [[25, 30]]);
eq("stacked kept start", stackLocks([{ t0: 10, t1: 30, keepStart: true }, { t0: 32, t1: 38 }], win), [[10, 30], [32, 38]]);
// A seat is off the roster to the reset a 7d Standard lock expects; an
// ongoing full stretch runs past now only while the snapshot reads full.
// A refusal, or a full stretch that has ended, keeps its own end.
var off = [{ kind: "seven_day", from: 10, to: 100, ended: "", full: true }, { kind: "five_hour", from: 0, to: 5, ended: "reset" },
  { kind: "seven_day", from: 0, to: 8, ended: "fell", full: true }, { kind: "seven_day", from: 60, to: 120, ended: "" }];
eq("roster off", [rosterOff(off, true, 50), rosterOff(off, false, 50)], [[[0, 8], [10, 120]], [[0, 8], [10, 50], [60, 120]]]);

if (fails.length) { console.log(fails.join("\n")); process.exit(1); }
`
	file := filepath.Join(t.TempDir(), "math.js")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	// node reads TZ once at startup, so each zone takes its own run.
	for _, zone := range []string{"America/New_York", "America/Santiago"} {
		cmd := exec.Command(node, file)
		cmd.Env = append(os.Environ(), "TZ="+zone)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("page arithmetic in %s: %v\n%s", zone, err, out)
		}
	}
}

// TestPageRanksBreakTiesInPayloadOrder holds the page to the pick's last tie
// break, the credential id: the payload lists seats by it, while the id the
// page is given is a digest that sorts another way. A seat whose hold was just
// saved ranks last although its score, read before, still says eligible.
func TestPageRanksBreakTiesInPayloadOrder(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	runPageScript(t, node, `var seatOrderByID = { z9: 0, a1: 1, m5: 2 };
function famScore(a) { return a.score; }
function sessionOnly() { return false; }
function opHeld(a) { return !!a.held; }
`+pageFunctions(t, "rankAuths", "firstEligible", "isFree")+`
var tie = { eligible: true, cost: 0.5 };
var seats = [{ auth_id: "a1", score: tie }, { auth_id: "m5", score: { eligible: true, cost: 0.1 } }, { auth_id: "z9", score: tie }];
function order() { return rankAuths(seats).map(function (a) { return a.auth_id; }).join(" "); }
var got = order();
/* A seat just paused still carries its eligible score. */
seats[1].held = true;
got += ", then " + order() + " led by " + firstEligible(rankAuths(seats)).auth_id;
var want = "m5 z9 a1, then z9 a1 m5 led by z9";
console.log(got === want ? "ok" : "ranked " + got + ", want " + want);
`)
}

// TestPageReturnsByDay gathers the returns ahead by the local day they fall on,
// names today and tomorrow, also across a daylight-saving change, and splits
// off the end of a seat's name that a long name keeps when it is cut.
func TestPageReturnsByDay(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	runPageScript(t, node, `process.env.TZ = "America/New_York";
`+pageFunctions(t, "returnDays", "dayName", "nameEnd")+`
var at = function (d, h, m) { return new Date(2026, 9, d, h, m || 0).getTime(); };
var days = returnDays([{ t: at(31, 14), u: 0.5 }, { t: at(31, 23, 59), u: 0.25 }, { t: at(32, 0), u: 1 }, { t: at(34, 4), u: 0.1 }]);
var got = days.map(function (d) { return dayName(d.t, at(31, 23, 30)) + " " + d.u + " x" + d.rows.length; }).join(", ");
/* Nov 1 2026 has 25 hours. */
got += "; " + dayName(at(33, 0, 30), at(32, 0, 30)) + "; " + returnDays([]).length;
got += "; " + ["data-platform-2", "o…@acme.example #1521", "personal", "team-engineering", "-2"].map(nameEnd).join("|");
var want = "Today 0.75 x2, Tomorrow 1 x1, " + new Date(at(34, 4)).toLocaleDateString(undefined, { weekday: "short", month: "short", day: "numeric" }) +
  " 0.1 x1; Tomorrow; 0; -2| #1521|||";
console.log(got === want ? "ok" : "got " + got + ", want " + want);
`)
}

// TestPageTierHeadings holds a tier's heading to the holds in force: a seat
// paused since its score was read is not counted, and a capped seat whose
// reading is too old to score names its ceiling.
func TestPageTierHeadings(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	runPageScript(t, node, `var STANDARD = "", CANNOT_SERVE = {};
function famScore(a) { return a.score; }
function opHeld(a) { return !!(a.paused || a.capped); }
function pauseOf(a) { return a.paused; }
function ceilReached(a) { return !!a.capped; }
function hostDisabled() { return false; }
function hostHolds() { return false; }
`+pageVars(t, `SKIP_CAUSES = [^;]+`)+
		pageFunctions(t, "servesFamily", "tiersOf", "tierServers", "tierRoleOf", "tierText", "isFree", "skipCause", "skipText")+`
var ok = { eligible: true }, stale = { eligible: false, reason: "stale-snapshot" };
function heading(p, seats) { return tierText(p, { tier: tiersOf(seats, [STANDARD]) }, [STANDARD]); }
var a = { priority: 9, score: ok }, b = { priority: 9, score: ok }, top = { priority: 10, score: stale, capped: true };
var got = [heading(10, [top, a, b]), heading(9, [top, a, b])];
b.paused = true;
got.push(heading(9, [top, a, b]));
var want = "at its ceiling / 2 seats free / 1 seat free";
console.log(got.join(" / ") === want ? "ok" : got.join(" / ") + ", want " + want);
`)
}

// TestPageBindingsSayWhatMoves holds the Bindings table's "moves on next
// request" to the pick: a paused or capped seat's conversations, and those
// below a tier that can serve their family again.
func TestPageBindingsSayWhatMoves(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	runPageScript(t, node, `var STANDARD = "", CANNOT_SERVE = { spent: true };
function famScore(a) { return { reason: a.full ? "spent" : "" }; }
function pauseOf(a) { return a.paused; }
function ceilReached(a, fam) { return a.capped === "all" || !!fam && a.capped === fam; }
function opHeld(a, fam) { return !!pauseOf(a) || ceilReached(a, fam); }
function rankedFamilies() { return ["Fable"]; }
`+pageFunctions(t, "servesFamily", "tiersOf", "familyOf", "bindMoves")+`
function moves(top, low) {
  top.auth_id = "top"; top.priority = 10; low.auth_id = "low"; low.priority = 9;
  var st = { auths: [top, low] }, t = tiersOf(st.auths, [STANDARD, "Fable"]);
  return ["top", "low", "gone"].map(function (id) {
    return ["claude-opus-5-5", "claude-fable-5-1"].map(function (m) { return bindMoves(st, { auth_id: id, model: m }, t) || "stays"; }).join("+");
  }).join(" ");
}
var got = [moves({}, {}), moves({ capped: "Fable" }, {}), moves({ paused: true }, {}), moves({ capped: "all" }, { capped: "all" }),
  moves({ full: true }, {}), moves({ full: true }, { full: true })].join(" / ");
var want = "stays+stays tier+tier stays+stays / stays+ceiling tier+stays stays+stays / " +
  "pause+pause stays+stays stays+stays / ceiling+ceiling ceiling+ceiling stays+stays / " +
  "stays+stays stays+stays stays+stays / stays+stays stays+stays stays+stays";
console.log(got === want ? "ok" : got + ", want " + want);
`)
}

// TestPageKeysReadTheSeatsTheyDescribe covers three texts that hold only for
// some pools: the key naming which window counts which request, the families a
// ranking is fetched for, and whether conversations keep their seat.
func TestPageKeysReadTheSeatsTheyDescribe(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	runPageScript(t, node, `var STANDARD = "";
function sortedWindows(l) { return l || []; }
function windowShort(w) { return w.kind === "five_hour" ? "5h Standard" : "7d Standard"; }
function capShort(f) { return "7d " + f; }
function rankLabel(f) { return f || "Standard"; }
function hostDisabled() { return false; }
function byName() { return 0; }
function boostOf(a) { return a.boost; }
`+pageFunctions(t, "andList", "windowKeyText", "keepsSeats", "routingAuths", "scopedFamilies", "rankedFamilies", "familiesOf")+`
function seat(kinds, boost) {
  return { boost: boost, snapshot: { windows: kinds.map(function (k) { return k === "Fable" ? { kind: "weekly_scoped", scope: k } : { kind: k }; }) } };
}
var all = seat(["five_hour", "seven_day", "Fable"]), noFive = seat(["seven_day", "Fable"]), plain = seat(["five_hour", "seven_day"]);
var boosted = seat(["seven_day"], { family: "Fable" });
var got = [windowKeyText([all]), windowKeyText([noFive]), windowKeyText([plain]) || "none", familiesOf({ auths: [boosted] }).length, familiesOf({ auths: [plain] }).length,
  keepsSeats({ config: { affinity: { enabled: false } } }), keepsSeats({ config: { affinity: { enabled: true } } })].join(" / ");
var want = "5h Standard and 7d Standard count every request, and 7d Fable counts Fable requests too / " +
  "7d Standard counts every request, and 7d Fable counts Fable requests too / none / 2 / 1 / false / true";
console.log(got === want ? "ok" : got + ", want " + want);
`)
}
