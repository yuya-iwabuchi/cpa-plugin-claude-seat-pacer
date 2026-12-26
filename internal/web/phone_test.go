package web

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// TestPagePhoneColumnsFit runs the seat rows' column layout under node for
// every card width a phone can have, with and without reset icons: no column
// reaches into the next, the meter shows only where it has room, and the
// times end inside the card down to a 320 px screen's. It also holds the
// phone's reset wording to the page's ten seconds either side of the instant.
func TestPagePhoneColumnsFit(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	src := pageVars(t, `(?s:GUTTERS = \{.*?\n  \})`, `gutter = [^;\n]+`, `PHONE_W = [^;\n]+`, `LANE_NAME_X = [^;\n]+`, `RESET_ICON_PX = [^;\n]+`) + pageFunctions(t, "gapX", "gutterFloor", "gutterFor", "durText", "untilText", "briefText") + `
var fails = [];
function check(ok, what) { if (!ok) fails.push(what); }
// SMALLEST is the timeline on a 320 px screen, inside the page's and the card's
// padding.
// CH_W is the widest advance of the page's mono faces, Apple's, in ems, and
// PCT_W "100.0%" set in it at 11.5 px; GLYPH_W is the widest state glyph.
var GLYPH_W = 7, CH_W = 0.6182, PCT_W = 6 * CH_W * 11.5, ICONS = RESET_ICON_PX + GUTTERS.phone.iconPad, SMALLEST = 246;
[0, ICONS].forEach(function (slot) {
  var drawn = 0;
  for (var w = SMALLEST; w < PHONE_W; w++) {
    var at = w + " px, slot " + slot + ": ";
    gutter = gutterFor(w, slot);
    var gut = Math.max(w - TL_PEEK, gutterFloor() + slot), resetsEnd = gut - gutter.endPad - slot;
    check(LANE_NAME_X + gutter.nameW <= gutter.glyphX, at + "the name meets the glyph");
    check(gutter.glyphX + GLYPH_W <= gutter.pctX - PCT_W, at + "the glyph meets the use");
    check(gutter.pctX < gutter.metX, at + "the use meets the meter");
    check(gutter.metW === 0 || gutter.metW >= MET_MIN, at + "meter " + gutter.metW);
    check(gutter.metW >= drawn, at + "the meter shrinks as the card grows");
    drawn = gutter.metW;
    check(gapX() >= gutter.metX + (gutter.metW ? gutter.metW + 8 : 0), at + "the gap meets the meter's arrow");
    check(gutter.gapW >= 6 * CH_W * gutter.figPx, at + "a gap of -400.0 does not fit");
    check(gutter.rstW >= 7 * CH_W * gutter.figPx, at + "a time of 23h 59m does not fit");
    check(resetsEnd - gutter.rstW >= gapX() + gutter.gapW, at + "the time meets the gap");
    check(resetsEnd <= w, at + "the time ends at " + resetsEnd);
    check(!gutter.metW || gut === w - TL_PEEK, at + "the meter pushes the gutter to " + gut);
  }
  check(drawn > 0, "no width draws a meter with slot " + slot);
});
check(gutterFor(PHONE_W, 0) === GUTTERS.wide, "a card of PHONE_W is wide");

var now = Date.UTC(2026, 8, 4);
[[10000, "10s", "resets in 10s"], [9999, "now", "resets now"], [-9999, "now", "resets now"], [-10000, "overdue", "overdue"],
  [3600000, "1h", "resets in 1h"]].forEach(function (c) {
  var d = new Date(now + c[0]);
  check(untilText(d, now) === c[1], c[0] + " ms reads " + untilText(d, now));
  check(briefText(d, now) === c[2], c[0] + " ms reads " + briefText(d, now));
});
console.log(fails.length ? fails.slice(0, 20).join("\n") : "ok");
`
	runPageScript(t, node, src)
}

// pageVars is the page's own top-level declarations each matching one of
// names, a pattern for what follows "var ".
func pageVars(t *testing.T, names ...string) string {
	t.Helper()
	var b strings.Builder
	for _, name := range names {
		found := regexp.MustCompile(`\n  var ` + name + `;`).Find(indexHTML)
		if found == nil {
			t.Fatalf("page has no declaration %s", name)
		}
		b.Write(found)
	}
	return b.String() + "\n"
}

// runPageScript runs src under node, which prints ok or what failed.
func runPageScript(t *testing.T, node, src string) {
	t.Helper()
	cmd := exec.Command(node, "-")
	cmd.Stdin = strings.NewReader(src)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "ok" {
		t.Error(got)
	}
}

// TestPagePhoneNoteFits draws a held seat's phone note in an SVG stub that
// sets every character 6 px wide. Every line stays in its room with no word
// lost, the row keeps room for every line, and a countdown neither changes its
// lines nor runs past the room as it ticks to its end and past it.
func TestPagePhoneNoteFits(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	src := `
function El(name, parent) { this.name = name; this.kids = []; this.at = {}; this.text = ""; this.style = {}; this.up = parent; if (parent) parent.kids.push(this); }
El.prototype = {
  setAttribute: function (k, v) { this.at[k] = String(v); },
  getAttribute: function (k) { return k in this.at ? this.at[k] : null; },
  remove: function () { this.up.kids.splice(this.up.kids.indexOf(this), 1); },
  set textContent(v) { this.text = v; this.kids = []; },
  get textContent() { return this.text + this.kids.map(function (k) { return k.textContent; }).join(""); },
  getComputedTextLength: function () { return 6 * this.textContent.length; }
};
function svg(name, attrs, parent) { var e = new El(name, parent); for (var k in attrs) e.setAttribute(k, attrs[k]); return e; }
function svgText(parent, x, y, str, cls, attrs) { var t = svg("text", attrs, parent); t.setAttribute("x", x); t.textContent = str; return t; }
function pauseGlyph() {}
var CROSS_GLYPH = "x", said;
function downText() { return said; }
var STAMP_MODES = { brief: briefText, lift: liftText, back: backText };
` + pageVars(t, `NOTE_H = [^;\n]+`, `DOWN_ENDS = [^;\n]+`) + pageFunctions(t, "phoneNote", "downGlyph", "durText", "untilText", "briefText", "liftText", "backText") + `
var fails = [], now = Date.UTC(2026, 8, 4);
// The note's lines, each with where it starts and ends.
function linesOf(note) {
  var text = note.g.kids.filter(function (k) { return k.kids.length; })[0], lines = [{ x: +text.at.x, s: "" }];
  text.kids.forEach(function (k) {
    if (k.at.dy) lines.push({ x: +k.at.x, s: "" });
    lines[lines.length - 1].s += k.textContent;
  });
  return lines;
}
function draw(down, what, when, room) {
  said = { what: what, when: when };
  var note = phoneNote(new El("svg"), down, now, room), lines = linesOf(note), all = lines.map(function (l) { return l.s; }).join(" ");
  lines.forEach(function (l) { if (l.x + 6 * l.s.length > room) fails.push(room + ": runs past the room: " + l.s); });
  if (note.h !== NOTE_H + (lines.length - 1) * NOTE_LINE_H) fails.push(room + ": " + lines.length + " lines in " + note.h);
  return { n: lines.length, all: all, note: note };
}
[190, 260, 420].forEach(function (room) {
  [["takes no requests", "on for 23h\u00a059m \u00b7 until you log in and end the pause"],
   ["not scored", "held at its ceiling for Standard and Fable requests"],
   ["last read Wednesday December 30 (23h\u00a059m ago)", "not scored \u00b7 may still be picked"],
   ["takes no requests", "until you end it"]].forEach(function (c) {
    var all = draw({ kind: /^(not scored|last read)/.test(c[0]) ? "unread" : "pause", waits: true }, c[0], c[1], room).all;
    if (all !== c[0] + " " + c[1] && all !== c[0] + " \u00b7 " + c[1]) fails.push(room + ": lost words: " + all);
  });
  [["held", "takes no new conversations", "brief"], ["host", "takes no new conversations", "back"], ["pause", "takes no requests", "lift"]].forEach(function (c) {
    var n = 0;
    [86399, 36000, 600, 10, 5, 0, -5, -10, -86399].forEach(function (s) {
      var drawn = draw({ kind: c[0], back: new Date(now + s * 1000) }, c[1], "", room), got = drawn.n;
      var stamp = drawn.note.g.kids.filter(function (k) { return k.kids.length; })[0].kids.slice(-1)[0];
      if (stamp.at["data-ts"] !== String(now + s * 1000) || stamp.at["data-ts-mode"] !== c[2]) fails.push(room + ": " + c[0] + " does not tick as " + c[2]);
      if (n && got !== n) fails.push(room + ": " + c[0] + " goes from " + n + " to " + got + " lines at " + s + "s");
      n = got;
    });
  });
});
if (draw({ kind: "pause", waits: true }, "takes no requests", "until you end it", 420).n !== 1) fails.push("a note that fits one line takes more");
console.log(fails.length ? fails.slice(0, 20).join("\n") : "ok");
`
	runPageScript(t, node, src)
}

// TestPageFocusFollowsAFoldedChip restores focus after a redraw folded the
// focused chip away: the seat's own header takes it, and a chip still drawn
// keeps it.
func TestPageFocusFollowsAFoldedChip(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	runPageScript(t, node, `
var focused = "", body = {}, document = { body: body, activeElement: body };
function stop(key) { return { getAttribute: function () { return key; }, focus: function () { focused = key; } }; }
document.querySelectorAll = function () { return ["seat:a", "seat:b", "fam:b:more", "ctl:b"].map(stop); };
`+pageFunctions(t, "restoreFocus")+`
var fails = [];
[["fam:b:paused", "seat:b"], ["fam:b:more", "fam:b:more"], ["ctl:b", "ctl:b"], ["fam:gone:paused", ""], ["ctl:gone", ""]].forEach(function (c) {
  focused = "";
  restoreFocus(c[0]);
  if (focused !== c[1]) fails.push(c[0] + " gives focus to " + focused);
});
console.log(fails.length ? fails.join("\n") : "ok");
`)
}
