package quota

import (
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// ringOp is one thing that happens to a ring: a reading recorded, a refusal,
// or a served request.
type ringOp struct {
	apply   func(r *ring)
	reading bool
}

// generatedReadings is a long, seeded run of what one window's ring sees
// over the given number of days with the given cycle length: readings every
// few seconds to every half hour, several inside one minute, idle flat runs,
// rises, readings behind the newest, a lagging source a hair under the
// level, stale falls and confirmed clearings, resets the provider answers
// from both windows for a few minutes, and refusals once the window is a
// quarter used that a served request or the reset ends.
func generatedReadings(seed uint64, kind model.WindowKind, cycle time.Duration, days int, rise float64) []ringOp {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	steps := []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute, 2 * time.Minute, 2 * time.Minute, 5 * time.Minute, 30 * time.Minute}
	var ops []ringOp
	at := testNow
	end := testNow.Add(time.Duration(days) * 24 * time.Hour)
	resets := testNow.Add(cycle)
	level := 0.0
	refusing := false
	reading := func(at time.Time, util float64, resets time.Time) {
		ops = append(ops, ringOp{reading: true, apply: func(r *ring) {
			r.record(at, model.Window{Kind: kind, Utilization: util, ResetsAt: resets})
		}})
	}
	for at.Before(end) {
		at = at.Add(steps[rng.IntN(len(steps))] + time.Duration(rng.IntN(1000))*time.Millisecond)
		if rng.IntN(1500) == 0 {
			// A seat left idle for up to sixteen hours, read every two minutes.
			for idle := at.Add(16 * time.Hour); at.Before(idle) && at.Before(resets); at = at.Add(2 * time.Minute) {
				reading(at, level, resets)
			}
		}
		if at.After(resets) {
			old, oldLevel := resets, level
			resets = resets.Add(cycle)
			level = 0
			if refusing {
				refusing = false
			}
			// The provider answers from both windows for a few minutes.
			if rng.IntN(3) == 0 {
				reading(at, oldLevel, old)
				reading(at.Add(20*time.Second), 0.01, resets)
				reading(at.Add(40*time.Second), oldLevel, resets)
				at = at.Add(time.Minute)
			}
		}
		switch roll := rng.IntN(1000); {
		case roll < 450:
			// Idle: the level holds.
		case roll < 900:
			level = min(1, level+rng.Float64()*rise)
		case roll < 905 && level > 0.2:
			// A confirmed clearing.
			level = rng.Float64() * 0.05
			reading(at, level, resets)
			at = at.Add(2 * time.Minute)
		case roll < 910 && level > 0.2:
			// A stale fall: one low reading, then the level again.
			reading(at, level-0.15, resets)
			at = at.Add(2 * time.Minute)
		case roll < 920:
			// A reading behind the newest.
			reading(at.Add(-10*time.Minute), level, resets)
		case roll < 940:
			// The coarser source lagging the finer one.
			reading(at, max(0, level-0.004), resets)
			continue
		}
		reading(at, level, resets)
		if level >= 0.25 && !refusing && rng.IntN(20) == 0 {
			refusing = true
			admitted, refusedAt, until := at, at.Add(time.Second), resets
			ops = append(ops, ringOp{apply: func(r *ring) { r.refuse(admitted, refusedAt, until) }})
		} else if refusing && rng.IntN(20) == 0 {
			refusing = false
			admitted, servedAt := at, at.Add(2*time.Second)
			ops = append(ops, ringOp{apply: func(r *ring) { r.serve(admitted, servedAt) }})
		}
	}
	return ops
}

// samplesIn counts the samples a ring holds.
func samplesIn(r *ring) int {
	n := 0
	for _, c := range r.cycles {
		n += len(c.Samples)
	}
	return n
}

// TestCompactingOnGrowthMatchesCompactingEveryReading holds put's compaction,
// which runs after a reading that grew the ring or moved the fine edge past
// a sample the coarse tier drops, to compaction after every reading: over long
// generated runs the two rings hold as many samples after every reading,
// publish the same samples every 25th reading, end alike after a final
// compaction, and never exceed the cap.
func TestCompactingOnGrowthMatchesCompactingEveryReading(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  model.WindowKind
		cycle time.Duration
		days  int
		// rise is the most one reading climbs.
		rise float64
		// capped is whether the run reaches historyMaxSamples.
		capped bool
		seeds  uint64
	}{
		{"weekly", model.WindowWeekly, 7 * 24 * time.Hour, 45, 0.001, true, 1},
		{"session", model.WindowSession, model.SessionDuration, 12, 0.02, false, 3},
	} {
		for seed := range tc.seeds {
			ops := generatedReadings(seed+1, tc.kind, tc.cycle, tc.days, tc.rise)
			onGrowth, everyReading := &ring{}, &ring{}
			readings, grown, most := 0, 0, 0
			for i, op := range ops {
				before := samplesIn(onGrowth)
				op.apply(onGrowth)
				if samplesIn(onGrowth) > before || len(onGrowth.cycles) > 0 && before == 0 {
					grown++
				}
				most = max(most, samplesIn(onGrowth))
				if n := samplesIn(onGrowth); n > historyMaxSamples {
					t.Fatalf("%s seed %d: %d samples after op %d, over the cap", tc.name, seed, n, i)
				}
				op.apply(everyReading)
				if op.reading {
					everyReading.compact()
					readings++
				}
				if n, want := samplesIn(onGrowth), samplesIn(everyReading); n != want {
					t.Fatalf("%s seed %d: %d samples after op %d, %d compacting at every reading", tc.name, seed, n, i, want)
				}
				if i%25 == 0 {
					now := onGrowth.newestAt()
					got := onGrowth.export(tc.kind, "", HistoryPublishMax, now)
					want := everyReading.export(tc.kind, "", HistoryPublishMax, now)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("%s seed %d: after op %d, %d samples published, %d compacting at every reading", tc.name, seed, i, got.Samples(), want.Samples())
					}
				}
			}
			if tc.capped && most < historyMaxSamples {
				t.Fatalf("%s seed %d: the ring held at most %d samples and never reached the cap", tc.name, seed, most)
			}
			onGrowth.compact()
			if !reflect.DeepEqual(onGrowth.cycles, everyReading.cycles) {
				t.Errorf("%s seed %d: cycles differ: %d samples in %d cycles, want %d in %d",
					tc.name, seed, samplesIn(onGrowth), len(onGrowth.cycles), samplesIn(everyReading), len(everyReading.cycles))
			}
			if !reflect.DeepEqual(onGrowth.locks, everyReading.locks) {
				t.Errorf("%s seed %d: spans = %+v, want %+v", tc.name, seed, onGrowth.locks, everyReading.locks)
			}
			if !reflect.DeepEqual(onGrowth.fall, everyReading.fall) || !onGrowth.refused.Equal(everyReading.refused) || !onGrowth.served.Equal(everyReading.served) {
				t.Errorf("%s seed %d: pending fall or admissions differ", tc.name, seed)
			}
			if len(onGrowth.locks) == 0 {
				t.Errorf("%s seed %d: the run recorded no refusal span", tc.name, seed)
			}
			if grown == readings {
				t.Errorf("%s seed %d: every reading grew the ring", tc.name, seed)
			}
		}
	}
}

// TestAnIdleSeatKeepsItsCoarseTier covers a seat that goes idle after busy
// days: its flat readings add no sample, and its samples older than a day
// still coarsen as the fine edge passes them, so it publishes after every
// reading what compacting at every reading would.
func TestAnIdleSeatKeepsItsCoarseTier(t *testing.T) {
	put, every := &ring{}, &ring{}
	resets := testNow.Add(6 * 24 * time.Hour)
	record := func(at time.Time, util float64) {
		w := model.Window{Kind: model.WindowWeekly, Utilization: util, ResetsAt: resets}
		put.record(at, w)
		every.add(at, w, false)
		every.compact()
	}
	at := testNow
	for i := range 2 * 24 * 60 {
		record(at, float64(i)/10000)
		at = at.Add(time.Minute)
	}
	level := float64(2*24*60-1) / 10000
	for idle := at.Add(16 * time.Hour); at.Before(idle); at = at.Add(2 * time.Minute) {
		record(at, level)
		got := put.export(model.WindowWeekly, "", HistoryPublishMax, at)
		want := every.export(model.WindowWeekly, "", HistoryPublishMax, at)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%v into the idle run: %d samples published, %d compacting at every reading", at.Sub(idle.Add(-16*time.Hour)), got.Samples(), want.Samples())
		}
	}
}

// heldSeatStore is a store holding one seat with nine days of minute readings
// on a weekly, a 5-hour and a scoped weekly window, refusal spans on each: one
// a served request ended early, and one still ongoing whose expected reset is
// past at, the instant it returns.
func heldSeatStore(tb testing.TB) (*Store, time.Time) {
	tb.Helper()
	at := testNow.Add(9 * 24 * time.Hour)
	spans := []model.Lock{
		{From: testNow.Add(24 * time.Hour).Unix(), To: testNow.Add(26 * time.Hour).Unix(), End: model.LockEndServed, Expected: testNow.Add(4 * 24 * time.Hour).Unix()},
		{From: testNow.Add(8 * 24 * time.Hour).Unix(), To: testNow.Add(8*24*time.Hour + 12*time.Hour).Unix()},
	}
	var saved []model.WindowHistory
	for _, w := range []struct {
		kind  model.WindowKind
		scope string
	}{{model.WindowWeekly, ""}, {model.WindowSession, ""}, {model.WindowWeeklyScoped, "opus"}} {
		h := nineDaysOfMinutes()
		h.Kind, h.Scope, h.Locks = w.kind, w.scope, spans
		saved = append(saved, h)
	}
	s := NewStore()
	s.ImportHistory(map[string][]model.WindowHistory{"seat": saved}, testNow)
	s.Put(model.AuthSnapshot{AuthID: "seat", ObservedAt: at, Windows: []model.Window{
		{Kind: model.WindowWeekly, Utilization: 0.5, ResetsAt: testNow.Add(11 * 24 * time.Hour)},
		{Kind: model.WindowSession, Utilization: 0.5, ResetsAt: testNow.Add(11 * 24 * time.Hour)},
		{Kind: model.WindowWeeklyScoped, Scope: "opus", Utilization: 0.5, ResetsAt: testNow.Add(11 * 24 * time.Hour)},
	}})
	return s, at
}

// TestSpansAreWhatHistoryPublishes holds Spans to History: the same windows
// in the same order, the same refusal spans, an ongoing one past its reset
// ended there, and each cycle's reset and first sample.
func TestSpansAreWhatHistoryPublishes(t *testing.T) {
	s, at := heldSeatStore(t)
	for _, max := range []int{0, 1, HistoryPublishMax} {
		full, spans := s.History("seat", max, at), s.Spans("seat", at)
		if len(full) != 3 || len(spans) != len(full) {
			t.Fatalf("History has %d windows and Spans %d, want 3 each", len(full), len(spans))
		}
		for i, h := range full {
			got := spans[i]
			if got.Kind != h.Kind || got.Scope != h.Scope || !reflect.DeepEqual(got.Locks, h.Locks) {
				t.Errorf("window %d: Spans %s/%s %+v, History %s/%s %+v", i, got.Kind, got.Scope, got.Locks, h.Kind, h.Scope, h.Locks)
			}
			if len(got.Cycles) != len(h.Cycles) {
				t.Fatalf("window %d: %d cycles, want %d", i, len(got.Cycles), len(h.Cycles))
			}
			for j, c := range h.Cycles {
				g := got.Cycles[j]
				if !g.ResetsAt.Equal(c.ResetsAt) || len(g.Samples) != 1 || g.Samples[0] != c.Samples[0] || g.Estimated != c.Estimated {
					t.Errorf("window %d cycle %d: %+v, want the reset and first sample of %v", i, j, g, c.Samples[0])
				}
			}
		}
	}
	h := s.Spans("seat", at)[0]
	if len(h.Locks) != 2 || h.Locks[1].End != model.LockEndReset || h.Locks[0].Expected == 0 {
		t.Errorf("spans = %+v, want the served span with its expected reset and the ongoing one ended by its reset", h.Locks)
	}
	if s.Spans("other", at) != nil {
		t.Error("a seat with no reading has spans")
	}
}

// BenchmarkSpans measures the export the cooldown checks read a held seat's
// refusal spans from.
func BenchmarkSpans(b *testing.B) {
	s, at := heldSeatStore(b)
	b.ReportAllocs()
	for b.Loop() {
		s.Spans("seat", at)
	}
}

// BenchmarkRecord measures recording a nine-day run of two-minute readings,
// most of them an idle flat run, into one ring.
func BenchmarkRecord(b *testing.B) {
	type reading struct {
		at   time.Time
		util float64
	}
	var readings []reading
	level := 0.0
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 9 * 24 * 30 {
		if rng.IntN(4) == 0 {
			level += 0.0005
		}
		readings = append(readings, reading{testNow.Add(time.Duration(i) * 2 * time.Minute), level})
	}
	resets := testNow.Add(10 * 24 * time.Hour)
	for b.Loop() {
		r := &ring{}
		for _, rd := range readings {
			r.record(rd.at, model.Window{Kind: model.WindowWeekly, Utilization: rd.util, ResetsAt: resets})
		}
	}
}
