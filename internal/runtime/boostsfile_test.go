package runtime

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// boostsWarnings is every warning tp's status view carries about the boosts
// file.
func boostsWarnings(tp *testPlugin) []string {
	var out []string
	for _, w := range tp.Status(testNow, fableModel).Warnings {
		if strings.HasPrefix(w, UnsavedBoostsWarning) || strings.HasPrefix(w, HeldBoostsWarning) ||
			strings.HasPrefix(w, SetAsideBoostsWarning) || strings.HasPrefix(w, SetAsideKeptBoostsWarning) {
			out = append(out, w)
		}
	}
	return out
}

// A build with no boosts file starts with no boost or ceiling and no warning,
// and its first change writes the file.
func TestAMissingBoostsFileStartsEmpty(t *testing.T) {
	tp := seededPlugin(t, filepath.Join(t.TempDir(), "history.json"), testConfigYAML)
	if live := tp.boosts.live(testNow); len(live) != 0 {
		t.Errorf("live boosts with no file = %+v", live)
	}
	if got := boostsWarnings(tp); len(got) != 0 {
		t.Errorf("warnings with no file = %q, want none", got)
	}
	if _, err := tp.Boost("seat-a", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tp.boostsPath()); err != nil {
		t.Errorf("boosts file after the first boost: %v", err)
	}
}

// A boosts file that does not parse, or names an older version, is moved
// aside under the history file's corrupt-file name, the build starts empty
// and says where the file went, and the next change writes a fresh file.
func TestAnUnparseableBoostsFileIsSetAside(t *testing.T) {
	for name, body := range map[string]string{
		"unparseable": `{"version":1,"boosts":[`,
		"older":       `{"version":0,"boosts":[{"auth_id":"seat-a","span":"cleared","set_at":"2026-09-04T19:00:00Z"}]}`,
		"no version":  `{"boosts":[{"auth_id":"seat-a","span":"cleared","set_at":"2026-09-04T19:00:00Z"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, boostsFileName)
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			tp := seededPlugin(t, filepath.Join(dir, "history.json"), testConfigYAML)

			aside := path + ".corrupt-" + strconv.FormatInt(testNow.Unix(), 10)
			if got, err := os.ReadFile(aside); err != nil || string(got) != body {
				t.Errorf("file set aside = %q (%v), want the unreadable file", got, err)
			}
			if live := tp.boosts.live(testNow); len(live) != 0 {
				t.Errorf("live boosts after setting the file aside = %+v, want none", live)
			}
			want := []string{SetAsideBoostsWarning + ": " + filepath.Base(aside)}
			if got := boostsWarnings(tp); !slices.Equal(got, want) {
				t.Errorf("warnings = %q, want %q", got, want)
			}

			if _, err := tp.Boost("seat-b", model.BoostUntilCleared, "", testNow); err != nil {
				t.Fatal(err)
			}
			next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML)
			if _, ok := next.boosts.active("seat-b", testNow); !ok {
				t.Error("the fresh boosts file did not carry seat-b's boost")
			}
			if got := boostsWarnings(next); len(got) != 0 {
				t.Errorf("warnings after a fresh file = %q, want none", got)
			}
		})
	}
}

// heldBoostsFile is a boosts file a build cannot read: how to make one at a
// path, and how to read back what is there afterwards.
type heldBoostsFile struct {
	make func(t *testing.T, path string)
	read func(t *testing.T, path string) string
}

// heldBoostsFiles are the boosts files a build leaves in place: one of a
// newer version, a directory, and, for a user other than root, a file it may
// not read.
func heldBoostsFiles() map[string]heldBoostsFile {
	readFile := func(t *testing.T, path string) string {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("boosts file: %v", err)
		}
		return string(body)
	}
	newer := func(body string) heldBoostsFile {
		return heldBoostsFile{
			make: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			read: readFile,
		}
	}
	out := map[string]heldBoostsFile{
		"newer version":                   newer(`{"version":2,"boosts":[{"auth_id":"seat-a","span":"cleared","set_at":"2026-09-04T19:00:00Z"}],"future":{"x":1}}`),
		"newer version, boosts retyped":   newer(`{"version":2,"boosts":{"x":1}}`),
		"newer version, ceilings retyped": newer(`{"version":2,"ceilings":{"seat-c":0.5}}`),
		"directory": {
			make: func(t *testing.T, path string) {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			read: func(t *testing.T, path string) string {
				t.Helper()
				info, err := os.Stat(path)
				if err != nil || !info.IsDir() {
					t.Fatalf("boosts path: %v, want the directory still there", err)
				}
				return "directory"
			},
		},
	}
	if os.Geteuid() != 0 {
		out["no read permission"] = heldBoostsFile{
			make: func(t *testing.T, path string) {
				body := `{"version":1,"boosts":[{"auth_id":"seat-a","span":"cleared","set_at":"2026-09-04T19:00:00Z"}]}`
				if err := os.WriteFile(path, []byte(body), 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
			},
			read: func(t *testing.T, path string) string {
				t.Helper()
				if err := os.Chmod(path, 0o600); err != nil {
					t.Fatalf("boosts file: %v", err)
				}
				defer func() { _ = os.Chmod(path, 0o000) }()
				return readFile(t, path)
			},
		}
	}
	return out
}

// A boosts file the build cannot read, or of a newer version, stays exactly
// as it is through a boost, a ceiling, a clear that leaves the table empty, a
// prune, a retry tick, a quiesce, a reconfigure and a shutdown. The changes
// still apply in memory, and the status view says the file is held.
func TestAnUnreadableBoostsFileIsLeftUntouched(t *testing.T) {
	for name, tc := range heldBoostsFiles() {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, boostsFileName)
			tc.make(t, path)
			before := tc.read(t, path)
			tp := seededPlugin(t, filepath.Join(dir, "history.json"), testConfigYAML)
			held := func(when string) {
				t.Helper()
				if got := boostsWarnings(tp); len(got) != 1 || !strings.HasPrefix(got[0], HeldBoostsWarning+": ") {
					t.Errorf("warnings %s = %q, want the held-file warning alone", when, got)
				}
				if after := tc.read(t, path); after != before {
					t.Errorf("boosts file %s = %q, want it untouched", when, after)
				}
			}

			if live := tp.boosts.live(testNow); len(live) != 0 {
				t.Errorf("live boosts from a held file = %+v, want none", live)
			}
			held("at the register")

			if _, err := tp.Boost("seat-b", model.BoostUntilCleared, "", testNow); err != nil {
				t.Fatal(err)
			}
			if _, ok := tp.boosts.active("seat-b", testNow); !ok {
				t.Error("a boost set while the file is held does not apply")
			}
			held("after a boost")
			tp.ceilWindow(t, "seat-c", "seven_day", 0.8)
			if _, ok := tp.boosts.ceiling("seat-c", testNow); !ok {
				t.Error("a ceiling set while the file is held does not apply")
			}
			held("after a ceiling")

			tp.Unboost("seat-b", nil, testNow)
			tp.ClearCeiling("seat-c", "seven_day", nil, testNow)
			tp.pruneBoosts(map[string]struct{}{}, testNow)
			tp.pruneBoosts(map[string]struct{}{}, testNow)
			held("after a clear to empty")
			tp.retryBoostSave()
			tp.guardedPoll(context.Background())
			held("after a retry tick")
			tp.callOK(t, MethodPluginQuiesce, nil, nil)
			tp.register(t, MethodPluginReconfigure, testConfigYAML)
			tp.Shutdown()
			held("after a quiesce, a reconfigure and a shutdown")
		})
	}
}

// A configure that reads a boosts file the register could not lifts the
// hold: the build takes the file's table, boosts, ceilings and pauses alike,
// keeps the changes made while the file was held on top of it, and saves
// them. A configure that still cannot
// read it keeps those changes and logs nothing new.
func TestAConfigureThatReadsTheBoostsFileLiftsTheHold(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through the file's mode")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, boostsFileName)
	saved := `{"version":1,"boosts":[{"auth_id":"seat-a","span":"cleared","set_at":"2026-09-04T19:00:00Z"}],` +
		`"ceilings":[{"auth_id":"seat-c","levels":{"five_hour":{"level":0.5}},"set_at":"2026-09-04T19:00:00Z"}],` +
		`"pauses":[{"auth_id":"seat-a","span":"cleared","set_at":"2026-09-04T19:00:00Z"}]}`
	if err := os.WriteFile(path, []byte(saved), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	tp := seededPlugin(t, filepath.Join(dir, "history.json"), testConfigYAML)
	if _, err := tp.Boost("seat-b", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	tp.ceilWindow(t, "seat-c", "seven_day", 0.8)
	if _, err := tp.Pause("seat-b", model.BoostUntilCleared, nil, testNow); err != nil {
		t.Fatal(err)
	}

	heldLogs := func() int {
		n := 0
		for _, l := range tp.host.logs() {
			if strings.Contains(l.Message, "could not read the boosts file") {
				n++
			}
		}
		return n
	}
	tp.register(t, MethodPluginReconfigure, testConfigYAML)
	if _, ok := tp.boosts.active("seat-b", testNow); !ok {
		t.Error("a configure that still cannot read the file dropped seat-b's boost")
	}
	if n := heldLogs(); n != 1 {
		t.Errorf("held-file log lines after a second unreadable configure = %d, want 1", n)
	}

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	tp.register(t, MethodPluginReconfigure, testConfigYAML)
	if got := boostsWarnings(tp); len(got) != 0 {
		t.Errorf("warnings once the file reads = %q, want none", got)
	}
	check := func(who string, p *testPlugin) {
		t.Helper()
		for _, id := range []string{"seat-a", "seat-b"} {
			if _, ok := p.boosts.active(id, testNow); !ok {
				t.Errorf("%s: %s is not boosted, want the file's and the held change's boosts", who, id)
			}
			if _, ok := p.boosts.paused(id, testNow); !ok {
				t.Errorf("%s: %s is not paused, want the file's and the held change's pauses", who, id)
			}
		}
		c, _ := p.boosts.ceiling("seat-c", testNow)
		if got := levelFracs(c.Levels); !maps.Equal(got, map[string]float64{"five_hour": 0.5, "seven_day": 0.8}) {
			t.Errorf("%s: seat-c's levels = %v, want the file's and the held change's", who, got)
		}
	}
	check("the configure", tp)
	check("the next build", seededPlugin(t, tp.opts.HistoryFile, testConfigYAML))
}

// A host that loads the same library again reuses a held build's memory and
// registers it again. That register starts a new run: the changes kept under
// the hold are dropped, the table is the file's alone, and nothing stale is
// written over the file another build left.
func TestARegisterDropsTheChangesKeptUnderAHold(t *testing.T) {
	const newer = `{"version":2,"boosts":[]}`
	const other = `{"version":1,"boosts":[{"auth_id":"seat-a","span":"cleared","set_at":"2026-09-04T19:00:00Z"}]}`
	for name, tc := range map[string]struct {
		written  string
		boosted  map[string]bool
		warnings int
	}{
		"another build's file": {other, map[string]bool{"seat-a": true, "seat-b": false}, 0},
		"still unreadable":     {newer, map[string]bool{"seat-a": false, "seat-b": false}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, boostsFileName)
			if err := os.WriteFile(path, []byte(newer), 0o600); err != nil {
				t.Fatal(err)
			}
			tp := seededPlugin(t, filepath.Join(dir, "history.json"), testConfigYAML)
			if _, err := tp.Boost("seat-b", model.BoostUntilCleared, "", testNow); err != nil {
				t.Fatal(err)
			}
			tp.ceilWindow(t, "seat-c", "seven_day", 0.8)
			tp.callOK(t, MethodPluginQuiesce, nil, nil)

			if err := os.WriteFile(path, []byte(tc.written), 0o600); err != nil {
				t.Fatal(err)
			}
			tp.register(t, MethodPluginRegister, testConfigYAML)
			for id, want := range tc.boosted {
				if _, ok := tp.boosts.active(id, testNow); ok != want {
					t.Errorf("%s boosted %v after the register, want %v", id, ok, want)
				}
			}
			if _, ok := tp.boosts.ceiling("seat-c", testNow); ok {
				t.Error("the register kept seat-c's ceiling from the earlier run")
			}
			if got := boostsWarnings(tp); len(got) != tc.warnings {
				t.Errorf("warnings after the register = %q, want %d", got, tc.warnings)
			}
			tp.register(t, MethodPluginReconfigure, testConfigYAML)
			tp.Shutdown()
			if body, err := os.ReadFile(path); err != nil || string(body) != tc.written {
				t.Errorf("boosts file = %s (%v), want the one written in between", body, err)
			}
		})
	}
}

// Laying the changes kept under a hold over the file's table: on a seat with
// a live boost in both, the one set later stays live and the other ends,
// replaced, where it was set; a boost set and cleared under the hold leaves
// the file's live; ended boosts stay oldest first.
func TestOverlayKeepsTheLaterBoost(t *testing.T) {
	at := func(h int) time.Time { return testNow.Add(time.Duration(h) * time.Hour) }
	boost := func(h int) model.Boost {
		return model.Boost{AuthID: "seat-a", Span: model.BoostUntilCleared, SetAt: at(h)}
	}
	span := func(set, ended int, end string) model.BoostSpan {
		return model.BoostSpan{Span: model.BoostUntilCleared, SetAt: at(set), Ended: at(ended), End: end}
	}
	for name, tc := range map[string]struct {
		file, held []model.Boost
		fileEnded  []model.BoostSpan
		heldEnded  []model.BoostSpan
		live       time.Time
		wantEnded  []model.BoostSpan
	}{
		"held older than the file's": {
			file: []model.Boost{boost(-1)}, held: []model.Boost{boost(-2)},
			live:      at(-1),
			wantEnded: []model.BoostSpan{span(-2, -1, model.BoostEndReplaced)},
		},
		"held newer than the file's": {
			file: []model.Boost{boost(-2)}, held: []model.Boost{boost(-1)},
			live:      at(-1),
			wantEnded: []model.BoostSpan{span(-2, -1, model.BoostEndReplaced)},
		},
		"ended boosts from both, sorted": {
			file: []model.Boost{boost(-1)}, held: []model.Boost{boost(-3)},
			fileEnded: []model.BoostSpan{span(-6, -5, model.BoostEndCleared), span(-4, -3, model.BoostEndCleared)},
			heldEnded: []model.BoostSpan{span(-5, -4, model.BoostEndRanOut)},
			live:      at(-1),
			wantEnded: []model.BoostSpan{span(-6, -5, model.BoostEndCleared), span(-5, -4, model.BoostEndRanOut),
				span(-4, -3, model.BoostEndCleared), span(-3, -1, model.BoostEndReplaced)},
		},
		"set and cleared under the hold": {
			file: []model.Boost{boost(-3)}, heldEnded: []model.BoostSpan{span(-2, -1, model.BoostEndCleared)},
			live:      at(-3),
			wantEnded: []model.BoostSpan{span(-2, -1, model.BoostEndCleared)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newBoostStore()
			_, _ = s.replace(tc.file, map[string][]model.BoostSpan{"seat-a": tc.fileEnded}, nil, nil, testNow)
			ended := map[string][]model.BoostSpan{}
			if tc.heldEnded != nil {
				ended["seat-a"] = tc.heldEnded
			}
			s.overlay(boostTable{boosts: tc.held, ended: ended})
			live, gotEnded := s.seat("seat-a", testNow)
			if live == nil || !live.SetAt.Equal(tc.live) {
				t.Errorf("live boost = %+v, want the one set at %v", live, tc.live)
			}
			if !slices.Equal(gotEnded, tc.wantEnded) {
				t.Errorf("ended boosts = %+v, want %+v", gotEnded, tc.wantEnded)
			}
		})
	}
}

// A reconfigure that finds a held file now unparseable sets it aside, keeps
// and saves the changes made under the hold, and says so rather than that
// the table started empty.
func TestAHeldFileFoundUnparseableKeepsTheHeldChanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, boostsFileName)
	if err := os.WriteFile(path, []byte(`{"version":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tp := seededPlugin(t, filepath.Join(dir, "history.json"), testConfigYAML)
	if _, err := tp.Boost("seat-b", model.BoostUntilCleared, "", testNow); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"boosts":[`), 0o600); err != nil {
		t.Fatal(err)
	}
	tp.register(t, MethodPluginReconfigure, testConfigYAML)

	aside := filepath.Base(path) + ".corrupt-" + strconv.FormatInt(testNow.Unix(), 10)
	if got, want := boostsWarnings(tp), []string{SetAsideKeptBoostsWarning + ": " + aside}; !slices.Equal(got, want) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
	kept := 0
	for _, l := range tp.host.logs() {
		if strings.Contains(l.Message, "changes made since the plugin started are kept and saved") {
			kept++
		}
	}
	if kept != 1 {
		t.Errorf("log lines saying the changes are kept = %d, want 1", kept)
	}
	next := seededPlugin(t, tp.opts.HistoryFile, testConfigYAML)
	if _, ok := next.boosts.active("seat-b", testNow); !ok {
		t.Error("the fresh boosts file does not carry seat-b's boost set under the hold")
	}
}
