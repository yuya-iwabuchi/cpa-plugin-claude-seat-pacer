package quota

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

func sessionAt(util float64, resets time.Time) model.Window {
	return model.Window{Kind: model.WindowSession, Utilization: util, ResetsAt: resets, Duration: model.SessionDuration}
}

func historyOf(t *testing.T, s *Store, id string, kind model.WindowKind) model.WindowHistory {
	t.Helper()
	for _, h := range s.History(id, 0, testNow) {
		if h.Kind == kind && h.Scope == "" {
			return h
		}
	}
	t.Fatalf("no %s history for %s", kind, id)
	return model.WindowHistory{}
}

func TestHistoryRecordsEveryMergedReading(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(3 * time.Hour)
	s.Put(endpointSnapshot("auth-1", testNow, sessionAt(0.10, resets), weeklyWindow(0.2)))
	s.MergeHeaders("auth-1", []model.Window{sessionAt(0.12, resets)}, testNow.Add(2*time.Minute))
	s.Put(endpointSnapshot("auth-1", testNow.Add(4*time.Minute), sessionAt(0.15, resets), weeklyWindow(0.2)))

	h := historyOf(t, s, "auth-1", model.WindowSession)
	if len(h.Cycles) != 1 || len(h.Cycles[0].Samples) != 3 {
		t.Fatalf("history = %+v, want one cycle of three samples", h)
	}
	if got := h.Cycles[0].Samples[1].Utilization; got != 0.12 {
		t.Errorf("header sample = %v, want 0.12", got)
	}
	if !h.Cycles[0].ResetsAt.Equal(resets) {
		t.Errorf("cycle resets_at = %v, want %v", h.Cycles[0].ResetsAt, resets)
	}
	// The weekly window was read twice at one value: two samples bound the
	// flat run, no more.
	if w := historyOf(t, s, "auth-1", model.WindowWeekly); w.Samples() != 2 {
		t.Errorf("weekly samples = %d, want the two ends of a flat run", w.Samples())
	}
}

func TestHistoryFoldsAnIdleRunIntoItsEnds(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(3 * time.Hour)
	for i := 0; i < 30; i++ {
		s.Put(endpointSnapshot("auth-1", testNow.Add(time.Duration(i)*2*time.Minute), sessionAt(0.40, resets)))
	}
	h := historyOf(t, s, "auth-1", model.WindowSession)
	if h.Samples() != 2 {
		t.Fatalf("samples = %d, want 2 for a flat run", h.Samples())
	}
	last := h.Cycles[0].Samples[1]
	if !last.At.Equal(testNow.Add(58 * time.Minute)) {
		t.Errorf("run end = %v, want the newest reading", last.At)
	}
	s.Put(endpointSnapshot("auth-1", testNow.Add(time.Hour), sessionAt(0.41, resets)))
	if h := historyOf(t, s, "auth-1", model.WindowSession); h.Samples() != 3 {
		t.Errorf("samples = %d, want the run plus a changed reading", h.Samples())
	}
}

func TestHistoryReplacesAReadingWithinAMinute(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(3 * time.Hour)
	s.MergeHeaders("auth-1", []model.Window{sessionAt(0.10, resets)}, testNow)
	s.MergeHeaders("auth-1", []model.Window{sessionAt(0.11, resets)}, testNow.Add(20*time.Second))
	s.MergeHeaders("auth-1", []model.Window{sessionAt(0.13, resets)}, testNow.Add(40*time.Second))
	h := historyOf(t, s, "auth-1", model.WindowSession)
	if h.Samples() != 1 || h.Cycles[0].Samples[0].Utilization != 0.13 {
		t.Errorf("history = %+v, want the newest reading of the minute alone", h)
	}
	// Out of order readings never walk the ring backwards.
	s.MergeHeaders("auth-1", []model.Window{sessionAt(0.05, resets)}, testNow.Add(-time.Minute))
	if h := historyOf(t, s, "auth-1", model.WindowSession); h.Samples() != 1 {
		t.Errorf("samples = %d after a stale reading, want 1", h.Samples())
	}
}

func TestHistoryKeepsAMinuteStepUnderSteadyTraffic(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(3 * time.Hour)
	// An hour of response headers 20 seconds apart, rising a point every five
	// minutes.
	for i := 0; i < 180; i++ {
		at := testNow.Add(time.Duration(i) * 20 * time.Second)
		s.MergeHeaders("auth-1", []model.Window{sessionAt(0.10+float64(i/15)/100, resets)}, at)
	}
	h := historyOf(t, s, "auth-1", model.WindowSession)
	levels := map[float64]bool{}
	for _, c := range h.Cycles {
		for _, smp := range c.Samples {
			levels[smp.Utilization] = true
		}
	}
	if len(levels) != 12 {
		t.Errorf("history holds %d distinct levels in %d samples, want all 12 rises kept", len(levels), h.Samples())
	}
}

func TestHistoryOpensACycleAtAReset(t *testing.T) {
	s := NewStore()
	first := testNow.Add(time.Hour)
	s.Put(endpointSnapshot("auth-1", testNow, sessionAt(0.90, first)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(30*time.Minute), sessionAt(0.98, first)))
	// Clock skew inside the tolerance is the same window.
	s.Put(endpointSnapshot("auth-1", testNow.Add(50*time.Minute), sessionAt(0.99, first.Add(time.Minute))))
	second := first.Add(model.SessionDuration)
	s.Put(endpointSnapshot("auth-1", testNow.Add(62*time.Minute), sessionAt(0.02, second)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(64*time.Minute), sessionAt(0.05, second)))

	h := historyOf(t, s, "auth-1", model.WindowSession)
	if len(h.Cycles) != 2 {
		t.Fatalf("cycles = %d, want the boundary at the reset", len(h.Cycles))
	}
	if len(h.Cycles[0].Samples) != 3 || len(h.Cycles[1].Samples) != 2 {
		t.Errorf("cycle sizes = %d, %d; want 3, 2", len(h.Cycles[0].Samples), len(h.Cycles[1].Samples))
	}
	if !h.Cycles[0].ResetsAt.Equal(first) || !h.Cycles[1].ResetsAt.Equal(second) {
		t.Errorf("cycle resets = %v, %v", h.Cycles[0].ResetsAt, h.Cycles[1].ResetsAt)
	}
}

func TestHistoryCoarsensAndCaps(t *testing.T) {
	r := &ring{}
	resets := testNow.Add(10 * 24 * time.Hour)
	// A reading every minute for nine days, every one different.
	n := 9 * 24 * 60
	for i := 0; i < n; i++ {
		r.record(testNow.Add(time.Duration(i)*time.Minute), model.Window{Kind: model.WindowWeekly, Utilization: float64(i) / float64(n), ResetsAt: resets})
	}
	h := r.export(model.WindowWeekly, "", 0, testNow)
	if h.Samples() > historyMaxSamples {
		t.Fatalf("samples = %d, over the cap %d", h.Samples(), historyMaxSamples)
	}
	if h.Samples() < historyMaxSamples-20 {
		t.Errorf("samples = %d, want the ring near full", h.Samples())
	}
	samples := h.Cycles[0].Samples
	newest := samples[len(samples)-1].At
	fine, coarse := 0, 0
	for i := 1; i < len(samples); i++ {
		gap := samples[i].At.Sub(samples[i-1].At)
		if samples[i].At.After(newest.Add(-historyFineSpan)) {
			fine++
			if gap != historyFineStep {
				t.Fatalf("fine-tier gap = %v at %d", gap, i)
			}
		} else {
			coarse++
			// The bucket the fine edge is passing through is partial, so a
			// coarse gap is at most one bucket and at least one step.
			if gap < historyFineStep || gap > historyCoarseStep {
				t.Fatalf("coarse-tier gap = %v at %d", gap, i)
			}
		}
	}
	if avg := newest.Add(-historyFineSpan).Sub(samples[0].At) / time.Duration(coarse); avg < historyCoarseStep-time.Minute {
		t.Errorf("average coarse spacing = %v, want about %v", avg, historyCoarseStep)
	}
	if fine != 24*60 {
		t.Errorf("fine samples = %d, want a day of minutes", fine)
	}
	// 2600 - 1441 fine = 1159 coarse samples at 10 minutes ≈ 8 days: more than
	// the week the window spans.
	if span := newest.Sub(samples[0].At); span < 7*24*time.Hour {
		t.Errorf("history spans %v, want at least the full window", span)
	}
	if coarse == 0 {
		t.Error("no coarse samples")
	}
	if got := r.export(model.WindowWeekly, "", HistoryPublishMax, testNow).Samples(); got > HistoryPublishMax {
		t.Errorf("published samples = %d, want at most %d", got, HistoryPublishMax)
	}
}

// nineDaysOfMinutes is a weekly history no ring has compacted: a distinct
// reading every minute for nine days, across one reset.
func nineDaysOfMinutes() model.WindowHistory {
	h := model.WindowHistory{Kind: model.WindowWeekly}
	n := 9 * 24 * 60
	for c, resets := range []time.Time{testNow.Add(4 * 24 * time.Hour), testNow.Add(11 * 24 * time.Hour)} {
		cycle := model.Cycle{ResetsAt: resets}
		for i := c * n / 2; i < (c+1)*n/2; i++ {
			cycle.Samples = append(cycle.Samples, model.Sample{At: testNow.Add(time.Duration(i) * time.Minute), Utilization: float64(i%(n/2)) / float64(n)})
		}
		h.Cycles = append(h.Cycles, cycle)
	}
	return h
}

// TestReplayMatchesALiveRecording covers the one-pass compaction of a replay:
// a history replayed from disk holds exactly what the same readings recorded
// live do.
func TestReplayMatchesALiveRecording(t *testing.T) {
	saved := nineDaysOfMinutes()
	live := &ring{}
	for _, c := range saved.Cycles {
		for _, smp := range c.Samples {
			live.record(smp.At, model.Window{Kind: saved.Kind, Utilization: smp.Utilization, ResetsAt: c.ResetsAt})
		}
	}
	replayed := &ring{}
	replayed.replay(saved, testNow)
	want, got := live.export(saved.Kind, "", 0, testNow), replayed.export(saved.Kind, "", 0, testNow)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("replayed history holds %d samples in %d cycles, live %d in %d", got.Samples(), len(got.Cycles), want.Samples(), len(want.Cycles))
	}
}

func BenchmarkReplay(b *testing.B) {
	saved := nineDaysOfMinutes()
	for b.Loop() {
		(&ring{}).replay(saved, testNow)
	}
}

func TestHistoryCapEvictsWholeOldCycles(t *testing.T) {
	r := &ring{}
	for c := 0; c < 3; c++ {
		resets := testNow.Add(time.Duration(c+1) * model.SessionDuration)
		for i := 0; i < historyMaxSamples; i++ {
			r.record(testNow.Add(time.Duration(c*historyMaxSamples+i)*time.Minute), model.Window{Kind: model.WindowSession, Utilization: float64(i%7) / 10, ResetsAt: resets})
		}
	}
	h := r.export(model.WindowSession, "", 0, testNow)
	if h.Samples() > historyMaxSamples {
		t.Errorf("samples = %d, over the cap", h.Samples())
	}
	for _, c := range h.Cycles {
		if len(c.Samples) == 0 {
			t.Error("an emptied cycle survived eviction")
		}
	}
}

func TestHistoryIsPrunedWithTheSnapshot(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.1)))
	s.Put(endpointSnapshot("auth-2", testNow, sessionWindow(0.2)))
	s.Prune(map[string]struct{}{"auth-2": {}})
	if s.History("auth-1", 0, testNow) != nil {
		t.Error("pruned credential still has history")
	}
	if len(s.History("auth-2", 0, testNow)) != 1 {
		t.Error("kept credential lost its history")
	}
	if s.History("auth-9", 0, testNow) != nil {
		t.Error("unknown credential reports history")
	}
}

func TestHistoryPublishedRowsCarryNoIdentity(t *testing.T) {
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.1)))
	b, err := json.Marshal(s.History("auth-1", 0, testNow))
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"kind":"five_hour","cycles":[{"resets_at":"2026-09-04T21:00:00Z","samples":[[` + strconv.FormatInt(testNow.Unix(), 10) + `,0.1]]}]}]`
	if string(b) != want {
		t.Errorf("history JSON = %s\nwant %s", b, want)
	}
}

func TestHistorySurvivesSaveAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "history.json")
	s := NewStore()
	first := testNow.Add(time.Hour)
	s.Put(endpointSnapshot("auth-1", testNow, sessionAt(0.90, first), weeklyWindow(0.3)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(2*time.Minute), sessionAt(0.95, first), weeklyWindow(0.31)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(62*time.Minute), sessionAt(0.02, first.Add(model.SessionDuration)), weeklyWindow(0.32)))
	s.Put(endpointSnapshot("auth-2", testNow, sessionWindow(0.5)))
	if err := s.SaveHistory(path, testNow); err != nil {
		t.Fatal(err)
	}

	// A fresh process: the file loads before any reading, and the next poll's
	// reading extends what was loaded rather than starting over.
	fresh := NewStore()
	if err := fresh.LoadHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	if len(fresh.All()) != 0 {
		t.Fatal("an import opened a snapshot row on its own")
	}
	fresh.Put(endpointSnapshot("auth-1", testNow.Add(64*time.Minute), sessionAt(0.04, first.Add(model.SessionDuration)), weeklyWindow(0.33)))
	h := historyOf(t, fresh, "auth-1", model.WindowSession)
	if len(h.Cycles) != 2 || len(h.Cycles[0].Samples) != 2 || len(h.Cycles[1].Samples) != 2 {
		t.Errorf("session history after reload = %+v", h)
	}
	if w := historyOf(t, fresh, "auth-1", model.WindowWeekly); w.Samples() != 4 {
		t.Errorf("weekly samples = %d, want the three saved plus one live", w.Samples())
	}
	// A credential the host no longer lists is pruned with its pending import.
	fresh.Prune(map[string]struct{}{"auth-1": {}})
	fresh.Put(endpointSnapshot("auth-2", testNow.Add(65*time.Minute), sessionWindow(0.6)))
	if h := historyOf(t, fresh, "auth-2", model.WindowSession); h.Samples() != 1 {
		t.Errorf("pruned pending history was adopted: %+v", h)
	}

	// A missing file is silence; a bad one is an error and leaves the store
	// alone.
	if err := NewStore().LoadHistory(filepath.Join(t.TempDir(), "none.json"), testNow); err != nil {
		t.Errorf("missing file: %v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := writeFile(bad, `{"version":99,"seats":{}}`); err != nil {
		t.Fatal(err)
	}
	if err := NewStore().LoadHistory(bad, testNow); err == nil {
		t.Error("unknown version loaded silently")
	}
}

// TestSaveHistoryWritesThroughATemporaryFileOfItsOwn covers a second writer on
// the same file: a temporary path another writer holds, here a directory, must
// not stop the save, and the save leaves no temporary file behind.
func TestSaveHistoryWritesThroughATemporaryFileOfItsOwn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.json")
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.5)))
	if err := s.SaveHistory(path, testNow); err != nil {
		t.Fatalf("SaveHistory beside another writer's temporary path: %v", err)
	}
	fresh := NewStore()
	if err := fresh.LoadHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	fresh.Put(endpointSnapshot("auth-1", testNow.Add(time.Minute), sessionWindow(0.6)))
	if h := historyOf(t, fresh, "auth-1", model.WindowSession); h.Samples() != 2 {
		t.Errorf("session samples after reload = %d, want the saved one and the live one", h.Samples())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if name := e.Name(); name != "history.json" && name != "history.json.tmp" {
			t.Errorf("save left %s behind", name)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("history file mode = %v (%v), want 0600", info.Mode().Perm(), err)
	}
}

// TestLoadHistorySetsAnUnreadableFileAside covers the files a load cannot
// take: one that does not parse or names no written version is moved aside
// whole, and one of a newer version stays where it is.
func TestLoadHistorySetsAnUnreadableFileAside(t *testing.T) {
	for _, body := range []string{`{"version":1,"seats":`, `{"seats":{}}`} {
		path := filepath.Join(t.TempDir(), "history.json")
		if err := writeFile(path, body); err != nil {
			t.Fatal(err)
		}
		s := NewStore()
		err := s.LoadHistory(path, testNow)
		var corrupt *CorruptHistoryError
		if !errors.As(err, &corrupt) {
			t.Fatalf("LoadHistory(%s) = %v, want a CorruptHistoryError", body, err)
		}
		if want := path + ".corrupt-" + strconv.FormatInt(testNow.Unix(), 10); corrupt.Aside != want {
			t.Errorf("aside = %q, want %q", corrupt.Aside, want)
		}
		if kept, err := readFile(corrupt.Aside); err != nil || kept != body {
			t.Errorf("aside file = %q (%v), want the original bytes", kept, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("the unreadable file is still in place: %v", err)
		}
		if len(s.ExportHistory(testNow)) != 0 {
			t.Error("an unreadable file imported something")
		}
	}

	const newer = `{"version":99,"seats":{}}`
	path := filepath.Join(t.TempDir(), "history.json")
	if err := writeFile(path, newer); err != nil {
		t.Fatal(err)
	}
	if err := NewStore().LoadHistory(path, testNow); !errors.Is(err, ErrHistoryVersion) {
		t.Errorf("LoadHistory of a newer file = %v, want ErrHistoryVersion", err)
	}
	if kept, err := readFile(path); err != nil || kept != newer {
		t.Errorf("newer file after a load = %q (%v), want it untouched", kept, err)
	}
}

// TestMoveAsideNeverReplacesAFile covers two files set aside in one second:
// the second takes the next free name, and both keep their bytes.
func TestMoveAsideNeverReplacesAFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "boosts.state")
	base := path + ".corrupt-" + strconv.FormatInt(testNow.Unix(), 10)
	for i, want := range []string{base, base + "-1", base + "-2"} {
		body := "body " + strconv.Itoa(i)
		if err := writeFile(path, body); err != nil {
			t.Fatal(err)
		}
		aside, err := MoveAside(path, testNow)
		if err != nil || aside != want {
			t.Fatalf("MoveAside #%d = %q, %v; want %q", i, aside, err, want)
		}
	}
	for i, name := range []string{base, base + "-1", base + "-2"} {
		if kept, err := readFile(name); err != nil || kept != "body "+strconv.Itoa(i) {
			t.Errorf("%s = %q (%v), want body %d", name, kept, err, i)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the moved file is still in place: %v", err)
	}
}

// TestPrunedHistorySurvivesASave covers the recovery path Prune opens: a seat
// the listing drops keeps its history in pending, and a save taken before the
// seat returns carries that history to disk, so a restart in between does not
// lose it.
func TestPrunedHistorySurvivesASave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.3)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(2*time.Minute), sessionWindow(0.4)))
	s.Put(endpointSnapshot("auth-2", testNow, sessionWindow(0.5)))

	// auth-1 leaves the listing; its history moves to pending.
	s.Prune(map[string]struct{}{"auth-2": {}})
	if err := s.SaveHistory(path, testNow); err != nil {
		t.Fatal(err)
	}

	fresh := NewStore()
	if err := fresh.LoadHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	// auth-1 is listed again and reads once; it adopts the two saved samples.
	fresh.Put(endpointSnapshot("auth-1", testNow.Add(4*time.Minute), sessionWindow(0.45)))
	if h := historyOf(t, fresh, "auth-1", model.WindowSession); h.Samples() != 3 {
		t.Errorf("session samples after prune, save, load, return = %d, want 3", h.Samples())
	}
}

func TestImportBehindLiveReadings(t *testing.T) {
	resets := testNow.Add(3 * time.Hour)
	live := NewStore()
	live.Put(endpointSnapshot("auth-1", testNow.Add(10*time.Minute), sessionAt(0.5, resets)))
	live.ImportHistory(map[string][]model.WindowHistory{"auth-1": {{
		Kind: model.WindowSession,
		Cycles: []model.Cycle{{ResetsAt: resets, Samples: []model.Sample{
			{At: testNow, Utilization: 0.3}, {At: testNow.Add(5 * time.Minute), Utilization: 0.4},
		}}},
	}}}, testNow)
	h := historyOf(t, live, "auth-1", model.WindowSession)
	if h.Samples() != 3 || h.Cycles[0].Samples[2].Utilization != 0.5 {
		t.Errorf("history = %+v, want the saved samples ahead of the live one", h)
	}
	if v := live.HistoryVersion(); v == 0 {
		t.Error("version did not advance")
	}
}

// An estimated cycle is one reconstructed from a token log. The first observed
// reading into it clears the flag and records where the estimate ends; both
// forms survive a save and a load, and a file written without the fields loads
// as observed throughout.
func TestHistoryEstimatedCycleTurnsObserved(t *testing.T) {
	resets := testNow.Add(3 * time.Hour)
	s := NewStore()
	s.ImportHistory(map[string][]model.WindowHistory{"auth-1": {{
		Kind: model.WindowSession,
		Cycles: []model.Cycle{{ResetsAt: resets, Estimated: true, Samples: []model.Sample{
			{At: testNow, Utilization: 0.3}, {At: testNow.Add(5 * time.Minute), Utilization: 0.4},
		}}},
	}}}, testNow)
	// The estimate is adopted as one, ahead of any observation.
	s.Put(endpointSnapshot("auth-1", testNow.Add(5*time.Minute+20*time.Second), sessionAt(0.41, resets)))
	h := historyOf(t, s, "auth-1", model.WindowSession)
	c := h.Cycles[0]
	if c.Estimated || c.EstimatedUntil == nil || !c.EstimatedUntil.Equal(testNow.Add(5*time.Minute)) {
		t.Fatalf("cycle after the first observation = %+v, want the estimate ending at its last sample", c)
	}
	// The observation stands on its own, never folded into the estimate's
	// last sample even inside the fine step.
	if len(c.Samples) != 3 || c.SampleEstimated(c.Samples[2]) || !c.SampleEstimated(c.Samples[1]) {
		t.Errorf("samples = %+v, want two estimated then one observed", c.Samples)
	}

	path := filepath.Join(t.TempDir(), "history.json")
	if err := s.SaveHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	fresh := NewStore()
	if err := fresh.LoadHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	fresh.Put(endpointSnapshot("auth-1", testNow.Add(8*time.Minute), sessionAt(0.45, resets)))
	got := historyOf(t, fresh, "auth-1", model.WindowSession).Cycles[0]
	if got.Estimated || got.EstimatedUntil == nil || !got.EstimatedUntil.Equal(*c.EstimatedUntil) || len(got.Samples) != 4 {
		t.Errorf("reloaded cycle = %+v, want the boundary kept and the new reading appended", got)
	}

	// A wholly estimated cycle round-trips with its flag; a file with neither
	// field is observed throughout.
	est := NewStore()
	est.ImportHistory(map[string][]model.WindowHistory{"auth-1": {{
		Kind:   model.WindowSession,
		Cycles: []model.Cycle{{ResetsAt: resets, Estimated: true, Samples: []model.Sample{{At: testNow, Utilization: 0.3}}}},
	}}}, testNow)
	// The seat's reading opens a new cycle, so the estimated one stays whole.
	est.Put(endpointSnapshot("auth-1", testNow.Add(4*time.Hour), sessionAt(0.02, resets.Add(model.SessionDuration))))
	if err := est.SaveHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	body, _ := readFile(path)
	if !strings.Contains(body, `"estimated":true`) || strings.Contains(body, "estimated_until") {
		t.Errorf("saved file = %s, want the flag and no boundary", body)
	}
	plain := NewStore()
	if err := writeFile(path, `{"version":1,"seats":{"auth-1":[{"kind":"five_hour","cycles":[{"resets_at":"`+resets.Format(time.RFC3339)+`","samples":[[`+epoch(17, 30)+`,0.3]]}]}]}}`); err != nil {
		t.Fatal(err)
	}
	if err := plain.LoadHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	plain.Put(endpointSnapshot("auth-1", testNow.Add(2*time.Minute), sessionAt(0.31, resets)))
	if pc := historyOf(t, plain, "auth-1", model.WindowSession).Cycles[0]; pc.Estimated || pc.EstimatedUntil != nil {
		t.Errorf("a file without the fields loaded as estimated: %+v", pc)
	}
}

// TestHistoryBreaksTheCycleAfterItsResetPasses covers a provider still naming
// the expired reset once the window has rolled: windowReset drops an instant
// that far in the past, leaving the fresh window's near-zero reading nothing
// to roll on, and it would otherwise land in the cycle that just ended and
// draw a plunge to zero instead of a break in the line.
func TestHistoryBreaksTheCycleAfterItsResetPasses(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(5 * time.Minute)
	s.Put(endpointSnapshot("auth-1", testNow, sessionAt(0.90, resets)))

	// Three minutes past the reset, and the provider's stale instant is gone.
	after := resets.Add(3 * time.Minute)
	s.MergeHeaders("auth-1", []model.Window{sessionAt(0.001, time.Time{})}, after)

	h := historyOf(t, s, "auth-1", model.WindowSession)
	if len(h.Cycles) != 2 {
		t.Fatalf("cycles = %+v, want the post-reset reading in a cycle of its own", h.Cycles)
	}
	if n := len(h.Cycles[0].Samples); n != 1 || h.Cycles[0].Samples[0].Utilization != 0.90 {
		t.Errorf("ended cycle = %+v, want only the pre-reset reading", h.Cycles[0].Samples)
	}

	// The reading that finally carries the real reset rolls the fresh cycle
	// onto it rather than opening one per reading.
	next := resets.Add(model.SessionDuration)
	s.MergeHeaders("auth-1", []model.Window{sessionAt(0.004, time.Time{})}, after.Add(2*time.Minute))
	s.MergeHeaders("auth-1", []model.Window{sessionAt(0.02, next)}, after.Add(4*time.Minute))
	h = historyOf(t, s, "auth-1", model.WindowSession)
	if len(h.Cycles) != 2 {
		t.Fatalf("cycles = %d, want the fresh cycle to absorb its own readings", len(h.Cycles))
	}
	if !h.Cycles[1].ResetsAt.Equal(next) {
		t.Errorf("fresh cycle resets_at = %v, want %v", h.Cycles[1].ResetsAt, next)
	}

	// A reading inside the tolerance still belongs to the cycle it names, so
	// clock skew alone never splits one.
	skew := NewStore()
	skew.Put(endpointSnapshot("auth-2", testNow, sessionAt(0.90, resets)))
	skew.MergeHeaders("auth-2", []model.Window{sessionAt(0.91, resets)}, resets.Add(time.Minute))
	if h := historyOf(t, skew, "auth-2", model.WindowSession); len(h.Cycles) != 1 {
		t.Errorf("cycles = %+v, want one; a reading within the tolerance split the cycle", h.Cycles)
	}
}

// TestALowerReadingInsideACycleHoldsTheLevel covers the two sources feeding
// one ring: the usage endpoint reports a window to a hundredth of a percent
// and a response header to a whole percent, so a header reading landing
// between two endpoint reads can print one point under the last sample.
// Utilization only rises until the window resets, so that reading is the
// coarser source lagging, and the ring keeps the higher level.
func TestALowerReadingInsideACycleHoldsTheLevel(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(3 * time.Hour)
	s.Put(endpointSnapshot("auth-1", testNow, sessionAt(0.24, resets)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(10*time.Minute), sessionAt(0.24, resets)))
	// A header read six minutes on, rounded to a whole percent, reads lower.
	s.MergeHeaders("auth-1", []model.Window{sessionAt(0.23, resets)}, testNow.Add(16*time.Minute))
	s.Put(endpointSnapshot("auth-1", testNow.Add(20*time.Minute), sessionAt(0.27, resets)))

	h := historyOf(t, s, "auth-1", model.WindowSession)
	var prev float64
	for _, c := range h.Cycles {
		for _, smp := range c.Samples {
			if smp.Utilization < prev {
				t.Fatalf("history decreases: %.3f after %.3f", smp.Utilization, prev)
			}
			prev = smp.Utilization
		}
	}
	if h.Samples() != 3 {
		t.Errorf("samples = %d, want 3: the lower reading extends the flat run at its level", h.Samples())
	}
}

// TestAClearedWindowOpensACycleUnderTheSameReset covers the provider clearing
// a window's usage early and keeping its reset instant: the fall is too deep
// to be one source lagging the other, so the fresh window's readings open a
// cycle of their own under the same reset instead of being dropped until the
// window climbs back to where it stood. A replayed file keeps the split.
func TestAClearedWindowOpensACycleUnderTheSameReset(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(3 * 24 * time.Hour)
	weekly := func(u float64) model.Window {
		return model.Window{Kind: model.WindowWeekly, Utilization: u, ResetsAt: resets, Duration: model.WeeklyDuration}
	}
	for i, u := range []float64{0.90, 1.00, 1.00, 0.02, 0.05, 0.19} {
		s.Put(endpointSnapshot("auth-1", testNow.Add(time.Duration(i)*10*time.Minute), weekly(u)))
	}

	h := historyOf(t, s, "auth-1", model.WindowWeekly)
	if len(h.Cycles) != 2 {
		t.Fatalf("cycles = %+v, want the clearing to open a second cycle", h.Cycles)
	}
	for i, c := range h.Cycles {
		if !c.ResetsAt.Equal(resets) {
			t.Errorf("cycle %d resets_at = %v, want %v", i, c.ResetsAt, resets)
		}
	}
	var got []float64
	for _, smp := range h.Cycles[1].Samples {
		got = append(got, smp.Utilization)
	}
	if want := []float64{0.02, 0.05, 0.19}; !reflect.DeepEqual(got, want) {
		t.Errorf("fresh cycle = %v, want %v", got, want)
	}

	r := &ring{}
	r.replay(h, testNow)
	if back := r.export(h.Kind, h.Scope, 0, testNow); !reflect.DeepEqual(back, h) {
		t.Errorf("replayed history = %+v, want %+v", back, h)
	}
}

// TestAnEstimateAboveTheFirstReadingIsNotAClearing covers the one fall that
// is not the provider's: an estimate rebuilt from token spend carries its
// shape and not its level, so an observed reading under it is the estimate
// running high. It opens no cycle, and like any lower reading inside a cycle
// it is not recorded.
func TestAnEstimateAboveTheFirstReadingIsNotAClearing(t *testing.T) {
	resets := testNow.Add(3 * time.Hour)
	r := &ring{}
	r.put(testNow, sessionAt(0.40, resets), true)
	r.put(testNow.Add(10*time.Minute), sessionAt(0.50, resets), true)
	r.put(testNow.Add(20*time.Minute), sessionAt(0.30, resets), false)
	if len(r.cycles) != 1 || len(r.cycles[0].Samples) != 2 || !r.cycles[0].Estimated {
		t.Errorf("cycles = %+v, want the reading under the estimate to open no cycle and go unrecorded", r.cycles)
	}
}

// TestADerivedCapReadingIsNotRecorded covers a family cap the headers refuse
// without reporting: its utilization is the 7-day figure standing in, so the
// cap's history keeps the endpoint's readings and neither drops nor splits on
// it.
func TestADerivedCapReadingIsNotRecorded(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(3 * 24 * time.Hour)
	opus := func(u float64, derived bool) model.Window {
		return model.Window{Kind: model.WindowWeeklyScoped, Scope: model.FamilyOpus, Utilization: u,
			ResetsAt: resets, Duration: model.WeeklyDuration, Status: model.StatusRejected, Derived: derived}
	}
	for i := 0; i < 3; i++ {
		at := testNow.Add(time.Duration(i) * 10 * time.Minute)
		s.Put(endpointSnapshot("auth-1", at, opus(1.00, false)))
		s.MergeHeaders("auth-1", []model.Window{opus(0.45, true)}, at.Add(5*time.Minute))
	}
	for _, h := range s.History("auth-1", 0, testNow) {
		if h.Kind != model.WindowWeeklyScoped {
			continue
		}
		if len(h.Cycles) != 1 {
			t.Fatalf("cycles = %+v, want the derived readings to open none", h.Cycles)
		}
		for _, smp := range h.Cycles[0].Samples {
			if smp.Utilization != 1.00 {
				t.Errorf("sample %v, want only the endpoint's 1.00", smp)
			}
		}
		return
	}
	t.Fatal("no Opus cap history")
}

// TestALaggingReadingEndsTheFlatRun covers an idle stretch after a header
// reading that rounded above the endpoint's: every endpoint poll then reads a
// hair under the last sample. The ring holds the level and moves the flat
// run's end to the newest poll, so the cycle's last sample stays the last
// reading at its level, which is where the page draws a later clearing.
func TestALaggingReadingEndsTheFlatRun(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(3 * 24 * time.Hour)
	weekly := func(u float64) model.Window {
		return model.Window{Kind: model.WindowWeekly, Utilization: u, ResetsAt: resets, Duration: model.WeeklyDuration}
	}
	s.Put(endpointSnapshot("auth-1", testNow, weekly(0.2437)))
	s.MergeHeaders("auth-1", []model.Window{weekly(0.25)}, testNow.Add(5*time.Minute))
	for i := 1; i <= 6; i++ {
		s.Put(endpointSnapshot("auth-1", testNow.Add(time.Duration(5+10*i)*time.Minute), weekly(0.2437)))
	}

	h := historyOf(t, s, "auth-1", model.WindowWeekly)
	if len(h.Cycles) != 1 {
		t.Fatalf("cycles = %+v, want one", h.Cycles)
	}
	samples := h.Cycles[0].Samples
	last := samples[len(samples)-1]
	if want := testNow.Add(65 * time.Minute); !last.At.Equal(want) || last.Utilization != 0.25 {
		t.Errorf("last sample = %+v, want 0.25 at the newest poll %v", last, want)
	}
	for i := 1; i < len(samples); i++ {
		if samples[i].Utilization < samples[i-1].Utilization {
			t.Fatalf("history decreases: %+v", samples)
		}
	}
	if len(samples) != 3 {
		t.Errorf("samples = %+v, want the rise, the header reading and the flat run's end", samples)
	}
}

// TestAStaleFallOpensNoCycle covers a steep climb fed by readings of mixed
// age: each fresh reading is followed by one that describes the window as it
// stood minutes earlier, then by a fresh one again. None of the falls is a
// clearing, so the climb stays one cycle and never decreases.
func TestAStaleFallOpensNoCycle(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(2 * time.Hour)
	at := func(m int) time.Time { return testNow.Add(time.Duration(m) * time.Minute) }
	s.Put(endpointSnapshot("auth-1", at(0), sessionAt(0.58, resets)))
	for i, u := range []float64{0.73, 0.75, 0.80, 0.82} {
		s.MergeHeaders("auth-1", []model.Window{sessionAt(u, resets)}, at(2*i+2))
		s.Put(endpointSnapshot("auth-1", at(2*i+3), sessionAt(0.58, resets)))
	}

	h := historyOf(t, s, "auth-1", model.WindowSession)
	if len(h.Cycles) != 1 {
		t.Fatalf("cycles = %+v, want one: no fall was confirmed", h.Cycles)
	}
	samples := h.Cycles[0].Samples
	for i := 1; i < len(samples); i++ {
		if samples[i].Utilization < samples[i-1].Utilization {
			t.Fatalf("history decreases: %+v", samples)
		}
	}
	if last := samples[len(samples)-1]; last.Utilization != 0.82 {
		t.Errorf("last sample = %+v, want the climb's 0.82", last)
	}
}

// TestAClearingConfirmedWithinAMinuteSurvivesReplay covers a clearing whose
// confirming reading lands in the first low one's historyFineStep bucket and
// replaces it, leaving the fresh cycle a single sample. The stored cycle opens
// on a fall, so a replayed file keeps it as a cycle of its own.
func TestAClearingConfirmedWithinAMinuteSurvivesReplay(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(2 * time.Hour)
	s.Put(endpointSnapshot("auth-1", testNow, sessionAt(0.90, resets)))
	s.MergeHeaders("auth-1", []model.Window{sessionAt(0.00, resets)}, testNow.Add(10*time.Minute))
	s.Put(endpointSnapshot("auth-1", testNow.Add(10*time.Minute+30*time.Second), sessionAt(0.01, resets)))

	h := historyOf(t, s, "auth-1", model.WindowSession)
	if len(h.Cycles) != 2 || len(h.Cycles[1].Samples) != 1 || h.Cycles[1].Samples[0].Utilization != 0.01 {
		t.Fatalf("cycles = %+v, want the confirmed clearing as a one-sample cycle at 0.01", h.Cycles)
	}
	r := &ring{}
	r.replay(h, testNow)
	if back := r.export(h.Kind, h.Scope, 0, testNow); !reflect.DeepEqual(back, h) {
		t.Errorf("replayed history = %+v, want %+v", back, h)
	}
}

// TestAnUnconfirmedFallIsForgottenAtTheReset covers a low reading the window
// resets behind before any reading confirms it: the next cycle opens at the
// reset, the fall draws nowhere, and a fall in the fresh window is judged
// against that window alone.
func TestAnUnconfirmedFallIsForgottenAtTheReset(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(20 * time.Minute)
	next := resets.Add(model.SessionDuration)
	s.Put(endpointSnapshot("auth-1", testNow, sessionAt(0.60, resets)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(10*time.Minute), sessionAt(0.10, resets)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(30*time.Minute), sessionAt(0.20, next)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(40*time.Minute), sessionAt(0.10, next)))

	h := historyOf(t, s, "auth-1", model.WindowSession)
	if len(h.Cycles) != 2 {
		t.Fatalf("cycles = %+v, want the old cycle and the one the reset opened", h.Cycles)
	}
	if old := h.Cycles[0].Samples; old[len(old)-1].Utilization != 0.60 {
		t.Errorf("old cycle = %+v, want it to end at 0.60", old)
	}
	if fresh := h.Cycles[1]; !fresh.ResetsAt.Equal(next) || len(fresh.Samples) != 1 || fresh.Samples[0].Utilization != 0.20 {
		t.Errorf("fresh cycle = %+v, want 0.20 alone under the next reset", fresh)
	}
}

// TestAStaleFallBeforeAClearingOpensAtTheClearing covers a stale reading held
// as a fall when the provider then clears the window: the clearing's reading
// sits far under the held one, so the fresh cycle opens there rather than at
// the stale level.
func TestAStaleFallBeforeAClearingOpensAtTheClearing(t *testing.T) {
	s := NewStore()
	resets := testNow.Add(2 * time.Hour)
	for i, u := range []float64{0.82, 0.58, 0.00, 0.01} {
		s.Put(endpointSnapshot("auth-1", testNow.Add(time.Duration(i)*2*time.Minute), sessionAt(u, resets)))
	}

	h := historyOf(t, s, "auth-1", model.WindowSession)
	var got [][]float64
	for _, c := range h.Cycles {
		var us []float64
		for _, smp := range c.Samples {
			us = append(us, smp.Utilization)
		}
		got = append(got, us)
	}
	if want := [][]float64{{0.82}, {0.00, 0.01}}; !reflect.DeepEqual(got, want) {
		t.Errorf("cycles = %v, want %v", got, want)
	}
}

// TestImportKeepsALiveClearing covers a history file imported behind live
// readings that already hold a confirmed clearing, one whose fresh cycle a
// reading within a minute left a single sample. The live cycles keep their
// boundaries behind the stored ones.
func TestImportKeepsALiveClearing(t *testing.T) {
	resets := testNow.Add(2 * time.Hour)
	live := NewStore()
	live.Put(endpointSnapshot("auth-1", testNow, sessionAt(0.90, resets)))
	live.MergeHeaders("auth-1", []model.Window{sessionAt(0.00, resets)}, testNow.Add(10*time.Minute))
	live.Put(endpointSnapshot("auth-1", testNow.Add(10*time.Minute+30*time.Second), sessionAt(0.01, resets)))
	live.ImportHistory(map[string][]model.WindowHistory{"auth-1": {{
		Kind:   model.WindowSession,
		Cycles: []model.Cycle{{ResetsAt: resets, Samples: []model.Sample{{At: testNow.Add(-10 * time.Minute), Utilization: 0.5}}}},
	}}}, testNow)

	h := historyOf(t, live, "auth-1", model.WindowSession)
	if len(h.Cycles) != 2 || len(h.Cycles[0].Samples) != 2 || h.Cycles[1].Samples[0].Utilization != 0.01 {
		t.Errorf("cycles = %+v, want the stored and live climb, then the clearing at 0.01", h.Cycles)
	}
}

// TestImportKeepsAFallHeldOnEitherSide covers the fall a merge holds: a live
// reading that falls under the stored level is held by the merge itself, and
// one the live ring held is carried over only while it is newer than every
// merged sample. Either way the next falling reading opens the clearing at the
// held one, and no cycle starts before the one ahead of it ends.
func TestImportKeepsAFallHeldOnEitherSide(t *testing.T) {
	resets := testNow.Add(2 * time.Hour)
	stored := func(at time.Time, u float64) map[string][]model.WindowHistory {
		return map[string][]model.WindowHistory{"auth-1": {{
			Kind:   model.WindowSession,
			Cycles: []model.Cycle{{ResetsAt: resets, Samples: []model.Sample{{At: at, Utilization: u}}}},
		}}}
	}

	// The only live reading falls under the stored level.
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow.Add(10*time.Minute), sessionAt(0.10, resets)))
	s.ImportHistory(stored(testNow, 0.90), testNow)
	s.Put(endpointSnapshot("auth-1", testNow.Add(12*time.Minute), sessionAt(0.12, resets)))
	h := historyOf(t, s, "auth-1", model.WindowSession)
	if len(h.Cycles) != 2 || !h.Cycles[1].Samples[0].At.Equal(testNow.Add(10*time.Minute)) {
		t.Errorf("cycles = %+v, want the clearing opened at the held 10-minute reading", h.Cycles)
	}

	// The live ring held a fall that the stored history has moved past.
	s = NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionAt(0.50, resets)))
	s.Put(endpointSnapshot("auth-1", testNow.Add(2*time.Minute), sessionAt(0.10, resets)))
	s.ImportHistory(stored(testNow.Add(10*time.Minute), 0.80), testNow)
	s.Put(endpointSnapshot("auth-1", testNow.Add(12*time.Minute), sessionAt(0.08, resets)))
	h = historyOf(t, s, "auth-1", model.WindowSession)
	for i := 1; i < len(h.Cycles); i++ {
		prev := h.Cycles[i-1].Samples
		if !h.Cycles[i].Samples[0].At.After(prev[len(prev)-1].At) {
			t.Errorf("cycles = %+v, want every cycle to start after the one before it ends", h.Cycles)
		}
	}
}

// resetFlap is a session window's reset as the provider answered it in
// practice: for a few minutes after the reset it answers from either window,
// the old one under its own reset, then its level again under the new reset,
// before the fresh window's readings settle.
func resetFlap(old time.Time) []struct {
	at     time.Duration
	u      float64
	resets time.Time
} {
	fresh := old.Add(model.SessionDuration)
	return []struct {
		at     time.Duration
		u      float64
		resets time.Time
	}{
		{-40 * time.Minute, 0.40, old},
		{time.Second, 0.66, old},
		{19 * time.Second, 0.00, fresh},
		{21 * time.Second, 0.66, old},
		{30 * time.Second, 0.01, fresh},
		{61 * time.Second, 0.02, fresh},
		{62 * time.Second, 0.65, old},
		{3 * time.Minute, 0.66, fresh},
		{4*time.Minute + 2*time.Second, 0.64, fresh},
		{6*time.Minute + 11*time.Second, 0.10, fresh},
		{16 * time.Minute, 0.16, fresh},
	}
}

// wantOneRoll checks a history holds the old window, ending at its level,
// and then the fresh window alone, in at most `fresh` cycles that together
// only rise from zero, with none of the old window's level in them.
func wantOneRoll(t *testing.T, h model.WindowHistory, fresh int) {
	t.Helper()
	if n := len(h.Cycles); n < 2 || n > 1+fresh {
		t.Fatalf("cycles = %+v, want the old window and at most %d fresh", h.Cycles, fresh)
	}
	if last := h.Cycles[0].Samples[len(h.Cycles[0].Samples)-1]; last.Utilization != 0.66 {
		t.Errorf("old window ends at %v, want 0.66", last.Utilization)
	}
	prev := -1.0
	for _, c := range h.Cycles[1:] {
		for _, smp := range c.Samples {
			if smp.Utilization < prev || smp.Utilization > 0.16 {
				t.Fatalf("fresh window = %+v, want it to rise from zero to 0.16", h.Cycles[1:])
			}
			prev = smp.Utilization
		}
	}
}

func TestAResetTheProviderAnswersFromBothWindowsRollsOnce(t *testing.T) {
	s := NewStore()
	old := testNow.Add(-2 * time.Hour)
	for _, r := range resetFlap(old) {
		s.Put(endpointSnapshot("auth-1", old.Add(r.at), sessionAt(r.u, r.resets)))
	}
	wantOneRoll(t, historyOf(t, s, "auth-1", model.WindowSession), 1)
}

// TestAStoredResetFlapReplaysAsOneRoll covers a stored history that split a
// reset flap into one cycle per answer, the settled readings in the last: a
// replay folds the one-reading answers into the fresh window and drops the
// old window's level, and the settled cycle stays a cycle of its own, since
// a stored cycle of several readings is a boundary as recorded.
func TestAStoredResetFlapReplaysAsOneRoll(t *testing.T) {
	old := testNow.Add(-2 * time.Hour)
	flap := resetFlap(old)
	h := model.WindowHistory{Kind: model.WindowSession}
	h.Cycles = append(h.Cycles, model.Cycle{ResetsAt: old, Samples: []model.Sample{
		{At: old.Add(flap[0].at), Utilization: flap[0].u}, {At: old.Add(flap[1].at), Utilization: flap[1].u},
	}})
	for _, r := range flap[2 : len(flap)-1] {
		h.Cycles = append(h.Cycles, model.Cycle{ResetsAt: r.resets, Samples: []model.Sample{{At: old.Add(r.at), Utilization: r.u}}})
	}
	settled := &h.Cycles[len(h.Cycles)-1]
	last := flap[len(flap)-1]
	settled.Samples = append(settled.Samples, model.Sample{At: old.Add(last.at), Utilization: last.u})
	if len(h.Cycles) < 8 {
		t.Fatalf("stored history = %+v, want the flap split across its answers", h.Cycles)
	}
	r := &ring{}
	r.replay(h, testNow)
	wantOneRoll(t, r.export(h.Kind, h.Scope, 0, testNow), 2)
}

// TestPublishedHistoryKeepsTheNewestCycle covers a 5-hour ring of two months of
// short cycles: it publishes within the bound, its newest cycle whole.
func TestPublishedHistoryKeepsTheNewestCycle(t *testing.T) {
	r := &ring{}
	at := testNow
	for c := range 300 {
		cycle := model.Cycle{ResetsAt: at.Add(5 * time.Hour)}
		for i := range 6 {
			cycle.Samples = append(cycle.Samples, model.Sample{At: at.Add(time.Duration(i) * 40 * time.Minute), Utilization: float64(i+c%3) / 10})
		}
		r.cycles = append(r.cycles, cycle)
		at = at.Add(5 * time.Hour)
	}
	cur := model.Cycle{ResetsAt: at.Add(5 * time.Hour)}
	for i := range 91 {
		cur.Samples = append(cur.Samples, model.Sample{At: at.Add(time.Duration(i) * 2 * time.Minute), Utilization: float64(i) / 100})
	}
	r.cycles = append(r.cycles, cur)

	pub := r.export(model.WindowSession, "", HistoryPublishMax, testNow)
	if got := pub.Samples(); got > HistoryPublishMax {
		t.Fatalf("published samples = %d, want at most %d", got, HistoryPublishMax)
	}
	if got := pub.Cycles[len(pub.Cycles)-1].Samples; !reflect.DeepEqual(got, cur.Samples) {
		t.Errorf("newest cycle published %d of its %d samples", len(got), len(cur.Samples))
	}
}

// TestThinKeepsEachStepsLevel holds every publish step to its promise: each
// step's last level in a cycle is the one recorded, so a total over any span
// made of whole steps matches the unthinned cycle's.
func TestThinKeepsEachStepsLevel(t *testing.T) {
	var samples []model.Sample
	for i := range 3000 {
		samples = append(samples, model.Sample{At: testNow.Add(time.Duration(i*7) * time.Minute), Utilization: float64(i) / 3000})
	}
	lastByStep := func(s []model.Sample, step time.Duration) map[int64]float64 {
		out := map[int64]float64{}
		for _, x := range s {
			out[x.At.Truncate(step).Unix()] = x.Utilization
		}
		return out
	}
	for _, step := range publishSteps[1:] {
		kept := thin(samples, step)
		if len(kept) != keptCount([]model.Cycle{{Samples: samples}}, step) {
			t.Errorf("step %v: thin kept %d, keptCount says otherwise", step, len(kept))
		}
		if !reflect.DeepEqual(lastByStep(kept, step), lastByStep(samples, step)) {
			t.Errorf("step %v: a step's last level differs from the recorded one", step)
		}
		if kept[0] != samples[0] || kept[len(kept)-1] != samples[len(samples)-1] {
			t.Errorf("step %v: first or last sample dropped", step)
		}
	}
}

// TestPublishedHistoryKeepsTheNewestCycleAtQuarterHours covers a 5-hour ring
// whose older cycles exceed the bound even at the coarsest step: the newest
// cycle still publishes at 15 minutes.
func TestPublishedHistoryKeepsTheNewestCycleAtQuarterHours(t *testing.T) {
	r := &ring{}
	at := testNow
	for range 420 {
		cycle := model.Cycle{ResetsAt: at.Add(5 * time.Hour)}
		for i := range 5 {
			cycle.Samples = append(cycle.Samples, model.Sample{At: at.Add(time.Duration(i) * 50 * time.Minute), Utilization: float64(i+1) / 10})
		}
		r.cycles = append(r.cycles, cycle)
		at = at.Add(5 * time.Hour)
	}
	cur := model.Cycle{ResetsAt: at.Add(5 * time.Hour)}
	for i := range 40 {
		cur.Samples = append(cur.Samples, model.Sample{At: at.Add(time.Duration(i) * 3 * time.Minute), Utilization: float64(i) / 100})
	}
	r.cycles = append(r.cycles, cur)

	pub := r.export(model.WindowSession, "", HistoryPublishMax, testNow)
	if got, want := pub.Cycles[len(pub.Cycles)-1].Samples, thin(cur.Samples, 15*time.Minute); !reflect.DeepEqual(got, want) {
		t.Errorf("newest cycle published %d samples, want its %d at 15 minutes", len(got), len(want))
	}
}

// A credential's last reading survives a restart at its own age, and becomes
// live only once the host lists the credential.
func TestLastReadingSurvivesSaveAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.4), weeklyWindow(0.2)))
	s.Put(endpointSnapshot("auth-2", testNow.Add(-time.Minute), sessionWindow(0.1)))
	if err := s.SaveHistory(path, testNow); err != nil {
		t.Fatal(err)
	}

	fresh := NewStore()
	if err := fresh.LoadHistory(path, testNow.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(fresh.All()) != 0 {
		t.Fatal("a loaded reading opened a row before the host listed its credential")
	}
	restored := fresh.Restore(map[string]struct{}{"auth-1": {}})
	if len(restored) != 1 || !restored["auth-1"].ObservedAt.Equal(testNow) {
		t.Fatalf("Restore = %v, want auth-1 at %v", restored, testNow)
	}
	got, ok := fresh.Get("auth-1")
	if !ok || !got.ObservedAt.Equal(testNow) || got.Source != model.SourceUsageEndpoint {
		t.Fatalf("restored snapshot = %+v", got)
	}
	want := []model.Window{sessionWindow(0.4), weeklyWindow(0.2)}
	if len(got.Windows) != len(want) {
		t.Fatalf("restored windows = %+v, want %+v", got.Windows, want)
	}
	for i := range want {
		if !got.Windows[i].ResetsAt.Equal(want[i].ResetsAt) || got.Windows[i].Utilization != want[i].Utilization ||
			got.Windows[i].Kind != want[i].Kind || got.Windows[i].Duration != want[i].Duration {
			t.Errorf("restored window %d = %+v, want %+v", i, got.Windows[i], want[i])
		}
	}
	if fresh.Restore(map[string]struct{}{"auth-1": {}}) != nil {
		t.Error("a reading was restored twice")
	}

	// A fresher reading replaces the restored one, and its history extends
	// the saved samples.
	fresh.Put(endpointSnapshot("auth-1", testNow.Add(3*time.Minute), sessionWindow(0.5), weeklyWindow(0.21)))
	if got, _ := fresh.Get("auth-1"); got.Windows[0].Utilization != 0.5 {
		t.Errorf("live reading after restore = %+v", got.Windows)
	}
	if h := historyOf(t, fresh, "auth-1", model.WindowSession); h.Samples() != 2 {
		t.Errorf("session samples = %d, want the saved one plus the live one", h.Samples())
	}

	// A credential the host stops listing loses its pending reading at the
	// next prune.
	fresh.Prune(map[string]struct{}{"auth-1": {}})
	if fresh.Restore(map[string]struct{}{"auth-2": {}}) != nil {
		t.Error("a pruned pending reading was restored")
	}
}

// A header reading for a credential with a pending reading merges into it,
// so the windows the headers do not carry keep their saved values.
func TestHeaderReadingResumesAPendingReading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(0.4), weeklyWindow(0.2)))
	if err := s.SaveHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	fresh := NewStore()
	if err := fresh.LoadHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	fresh.MergeHeaders("auth-1", []model.Window{sessionWindow(0.45)}, testNow.Add(time.Minute))
	got, ok := fresh.Get("auth-1")
	if !ok || len(got.Windows) != 2 {
		t.Fatalf("merged snapshot = %+v, want both windows", got)
	}
	if got.Windows[0].Utilization != 0.45 || got.Windows[1].Utilization != 0.2 {
		t.Errorf("merged windows = %+v, want the header session over the saved weekly", got.Windows)
	}
	if !got.ObservedAt.Equal(testNow.Add(time.Minute)) || got.Source != model.SourceUsageEndpoint {
		t.Errorf("merged snapshot observed %v source %q", got.ObservedAt, got.Source)
	}
}

// A reading JSON cannot carry is left out of the file, and the rest of the
// file is still written.
func TestUnencodableReadingDoesNotFailTheSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow, sessionWindow(math.NaN())))
	s.Put(endpointSnapshot("auth-2", testNow, sessionWindow(0.3)))
	if err := s.SaveHistory(path, testNow); err != nil {
		t.Fatalf("SaveHistory with a NaN reading: %v", err)
	}
	fresh := NewStore()
	if err := fresh.LoadHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	restored := fresh.Restore(map[string]struct{}{"auth-1": {}, "auth-2": {}})
	if _, ok := restored["auth-1"]; ok || len(restored) != 1 {
		t.Errorf("Restore = %v, want auth-2 alone", restored)
	}
}

// A reading stamped after the load instant came from a clock since set back,
// and is not restored.
func TestFutureReadingIsNotRestored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	s := NewStore()
	s.Put(endpointSnapshot("auth-1", testNow.Add(time.Hour), sessionWindow(0.9)))
	s.Put(endpointSnapshot("auth-2", testNow, sessionWindow(0.3)))
	if err := s.SaveHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	fresh := NewStore()
	if err := fresh.LoadHistory(path, testNow); err != nil {
		t.Fatal(err)
	}
	restored := fresh.Restore(map[string]struct{}{"auth-1": {}, "auth-2": {}})
	if _, ok := restored["auth-1"]; ok || len(restored) != 1 {
		t.Errorf("Restore = %v, want auth-2 alone", restored)
	}
}
