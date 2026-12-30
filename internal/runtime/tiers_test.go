package runtime

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// tierPlugin is a plugin with readings for seat-top, seat-a and seat-b, whose
// cold pick among the last two is seat-b.
func tierPlugin(t *testing.T) *testPlugin {
	t.Helper()
	tp := newTestPlugin(t, testConfigYAML)
	tp.seats(t)
	top := seatB(t)
	top.AuthID = "seat-top"
	tp.quota.Put(top)
	return tp
}

// tierRequest offers seat-top on priority 10 above seat-a and seat-b on 9, as
// a host that offers every tier does.
func tierRequest(key string) SchedulerPickRequest {
	return prioritized(pickRequest(fableModel, key, "seat-a", "seat-top", "seat-b"), 9, 10, 9)
}

// prioritized sets each candidate's priority, in order.
func prioritized(req SchedulerPickRequest, priorities ...int) SchedulerPickRequest {
	for i, p := range priorities {
		req.Candidates[i].Priority = p
	}
	return req
}

// A lower tier takes nothing while the top one has a seat the operator leaves
// free, even one the provider refuses.
func TestTheTopTierTakesEveryConversation(t *testing.T) {
	tp := tierPlugin(t)
	if resp := tp.pick(t, tierRequest("k")); resp.AuthID != "seat-top" {
		t.Fatalf("response = %+v, want seat-top", resp)
	}
	for _, s := range tp.lastDecision(t).Scores {
		if s.AuthID != "seat-top" {
			t.Errorf("the pick ranked %s from a lower tier", s.AuthID)
		}
	}
	refused, _ := tp.quota.Get("seat-top")
	refused.Windows = slices.Clone(refused.Windows)
	refused.Windows[1].Status = model.StatusRejected
	tp.quota.Put(refused)
	if resp := tp.pick(t, tierRequest("k2")); resp.AuthID != "seat-top" {
		t.Errorf("response = %+v, want the refused seat-top until the host stops offering it", resp)
	}
}

// With the top tier paused or at its ceiling, the next tier is paced as the
// top one is: the pace winner takes a new conversation, a bound one moves
// there once and stays, and it moves back up when the hold ends.
func TestAHeldTopTierPacesTheNextOne(t *testing.T) {
	for name, hold := range map[string]struct {
		set   func(*testPlugin)
		clear func(*testPlugin)
		notes []string
	}{
		"ceiling": {
			set:   func(tp *testPlugin) { tp.ceil(t, "seat-top", 0.1) },
			clear: func(tp *testPlugin) { tp.clearEvery("seat-top") },
			notes: []string{"its seat is at the ceiling you set for it", "1 seat at its ceiling excluded"},
		},
		"pause": {
			set:   func(tp *testPlugin) { tp.pause(t, "seat-top") },
			clear: func(tp *testPlugin) { _, _ = tp.Unpause("seat-top", nil, testNow) },
			notes: []string{"its seat is paused", "1 paused seat excluded"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			tp := tierPlugin(t)
			tp.pick(t, tierRequest("bound"))
			hold.set(tp)

			if resp := tp.pick(t, tierRequest("new")); resp.AuthID != "seat-b" {
				t.Fatalf("new conversation = %+v, want seat-b, the lower tier's pace winner", resp)
			}
			if resp := tp.pick(t, tierRequest("bound")); resp.AuthID != "seat-b" {
				t.Fatalf("bound conversation = %+v, want seat-b", resp)
			}
			d := tp.lastDecision(t)
			if d.Kind != model.DecisionFailover || d.PreviousAuthID != "seat-top" {
				t.Errorf("decision = %+v, want a failover from seat-top", d)
			}
			for _, note := range hold.notes {
				if !strings.Contains(d.Note, note) {
					t.Errorf("decision note %q, want %q", d.Note, note)
				}
			}
			tp.pick(t, tierRequest("bound"))
			if d := tp.lastDecision(t); d.Kind != model.DecisionAffinityHit || d.ChosenAuthID != "seat-b" {
				t.Errorf("decision = %+v, want the conversation kept on seat-b", d)
			}

			hold.clear(tp)
			if resp := tp.pick(t, tierRequest("bound")); resp.AuthID != "seat-top" {
				t.Errorf("bound conversation = %+v after the hold, want seat-top", resp)
			}
			if d := tp.lastDecision(t); !strings.Contains(d.Note, "a higher priority tier is serving again") {
				t.Errorf("decision note %q", d.Note)
			}
		})
	}
}

// A ceiling on one family's window moves only that family down a tier.
func TestAFamilyCeilingDropsOnlyThatFamilyATier(t *testing.T) {
	tp := tierPlugin(t)
	tp.ceilWindow(t, "seat-top", "weekly_scoped:Fable", 0.1)
	if resp := tp.pick(t, tierRequest("k")); resp.AuthID != "seat-b" {
		t.Errorf("Fable request = %+v, want seat-b", resp)
	}
	opus := tierRequest("k")
	opus.Model = "claude-opus-5"
	if resp := tp.pick(t, opus); resp.AuthID != "seat-top" {
		t.Errorf("Opus request = %+v, want seat-top", resp)
	}
}

// With every tier held the pick declines and excludes them all, and another
// provider's tier above the free seats leaves the choice to the host.
func TestTiersThePluginLeavesToTheHost(t *testing.T) {
	tp := tierPlugin(t)
	for _, id := range []string{"seat-top", "seat-a", "seat-b"} {
		tp.pause(t, id)
	}
	resp := tp.pick(t, tierRequest("k"))
	if resp.Handled || !slices.Equal(resp.ExcludeCandidates, []string{"seat-a", "seat-top", "seat-b"}) {
		t.Errorf("response = %+v, want a decline excluding every seat", resp)
	}
	tp.pick(t, tierRequest(""))
	if d := tp.lastDecision(t); !strings.Contains(d.Note, "every seat the host offered is paused or at its ceiling") {
		t.Errorf("keyless decision note %q, want the hold named", d.Note)
	}

	tp = tierPlugin(t)
	tp.pause(t, "seat-top")
	mixed := tierRequest("k")
	mixed.Candidates = append(mixed.Candidates, SchedulerAuthCandidate{ID: "other", Provider: "gemini", Priority: 10})
	resp = tp.pick(t, mixed)
	if resp.Handled || !slices.Equal(resp.ExcludeCandidates, []string{"seat-top"}) {
		t.Errorf("response = %+v, want a decline to the other provider's seat on the top tier", resp)
	}
	if d := tp.lastDecision(t); !strings.Contains(d.Note, "belongs to another provider") {
		t.Errorf("decision note %q", d.Note)
	}
	mixed.Candidates[3].Priority = 11
	resp = tp.pick(t, mixed)
	if resp.Handled || !slices.Equal(resp.ExcludeCandidates, []string{"seat-top"}) {
		t.Errorf("response = %+v, want a decline to the other provider's tier", resp)
	}
}

// tierLadder offers seat-top, seat-a and seat-b on a tier each, the pace
// winner seat-b lowest.
func tierLadder(key string) SchedulerPickRequest {
	return prioritized(pickRequest(fableModel, key, "seat-a", "seat-top", "seat-b"), 9, 10, 8)
}

// A retry off the last seat of a tier, a request with no conversation id and
// one over a capped seat whose reading is too old to score each go to the next
// tier down, and no further.
func TestTheNextTierDownTakesOver(t *testing.T) {
	t.Run("retry", func(t *testing.T) {
		tp := tierPlugin(t)
		retry := tierLadder("k")
		retry.Options.Metadata[MetadataSelectedAuthID] = "seat-top"
		if resp := tp.pick(t, retry); resp.AuthID != "seat-a" {
			t.Errorf("response = %+v, want seat-a after seat-top failed", resp)
		}
	})
	t.Run("no conversation id", func(t *testing.T) {
		tp := tierPlugin(t)
		tp.pause(t, "seat-top")
		if resp := tp.pick(t, tierLadder("")); resp.AuthID != "seat-a" {
			t.Errorf("response = %+v, want seat-a", resp)
		}
	})
	t.Run("stale capped seat", func(t *testing.T) {
		tp := newTestPlugin(t, testConfigYAML)
		tp.seats(t)
		stale := seatB(t)
		stale.AuthID, stale.ObservedAt = "seat-top", testNow.Add(-time.Hour)
		tp.quota.Put(stale)
		tp.ceil(t, "seat-top", 0.1)
		if resp := tp.pick(t, tierLadder("k")); resp.AuthID != "seat-a" {
			t.Errorf("response = %+v, want seat-a", resp)
		}
	})
}

// A seat over its ceiling is paused, reads under it, reads over it again and
// has its pause ended. It is held at every instant, so no pick finds it free
// and every decline names it. A pause that gives way to a ceiling and back is
// held the same way.
func TestTheHoldsAreReadAtOneInstant(t *testing.T) {
	over := seatB(t)
	over.AuthID = "seat-top"
	under := over
	under.Windows = slices.Clone(over.Windows)
	under.Windows[1].Utilization = 0.03
	for name, steps := range map[string]func(*testPlugin, model.Pause, model.Ceiling) []func(){
		"usage falls under a pause": func(tp *testPlugin, pause model.Pause, _ model.Ceiling) []func() {
			return []func(){
				func() { tp.held(func(s *boostStore) { s.pauses["seat-top"] = pause }) },
				func() { tp.quota.Put(under) },
				func() { tp.quota.Put(over) },
				func() { tp.held(func(s *boostStore) { delete(s.pauses, "seat-top") }) },
			}
		},
		"pause and ceiling trade places": func(tp *testPlugin, pause model.Pause, ceiling model.Ceiling) []func() {
			return []func(){
				func() { tp.held(func(s *boostStore) { s.pauses["seat-top"] = pause }) },
				func() { tp.held(func(s *boostStore) { delete(s.ceilings, "seat-top") }) },
				func() { tp.held(func(s *boostStore) { s.ceilings["seat-top"] = ceiling }) },
				func() { tp.held(func(s *boostStore) { delete(s.pauses, "seat-top") }) },
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			tp := tierPlugin(t)
			tp.pause(t, "seat-top")
			tp.ceilWindow(t, "seat-top", "seven_day", 0.5)
			paused, ceilings := tp.boosts.holdTables(testNow, func(map[string]model.Ceiling) {})
			cycle := steps(tp, paused["seat-top"], ceilings["seat-top"])
			var stop atomic.Bool
			done := make(chan struct{})
			go func() {
				defer close(done)
				for !stop.Load() {
					for _, step := range cycle {
						step()
					}
				}
			}()
			defer func() { stop.Store(true); <-done }()
			free := tierRequest("")
			// seat-top sits below a free seat, so its hold shows in the
			// exclusions a decline names.
			below := tierRequest("")
			below.Candidates = append(below.Candidates, SchedulerAuthCandidate{ID: "other", Provider: "gemini", Priority: 11})
			for range 10000 {
				if resp := tp.Plugin.pick(free); resp.AuthID == "seat-top" {
					t.Fatal("a pick chose a held seat")
				}
				if resp := tp.Plugin.pick(below); !slices.Contains(resp.ExcludeCandidates, "seat-top") {
					t.Fatalf("a decline left out a held seat: %+v", resp)
				}
			}
		})
	}
}

// The status view reads usage once it has the holds' lock: a view that began
// while the seat was paused at 3%, and gets the lock after the seat went over
// its ceiling and the pause ended, shows the seat held.
func TestTheStatusViewReadsUsageWithTheHolds(t *testing.T) {
	tp := tierPlugin(t)
	tp.pause(t, "seat-top")
	tp.ceilWindow(t, "seat-top", "seven_day", 0.5)
	over, _ := tp.quota.Get("seat-top")
	under := over
	under.Windows = slices.Clone(over.Windows)
	under.Windows[1].Utilization = 0.03
	tp.quota.Put(under)
	if snap, _ := tp.quota.Get("seat-top"); snap.Windows[1].Utilization != 0.03 {
		t.Fatalf("reading = %+v, want the one under the ceiling", snap)
	}

	view := make(chan model.Status, 1)
	tp.held(func(s *boostStore) {
		go func() { view <- tp.Scores(testNow, fableModel) }()
		time.Sleep(50 * time.Millisecond)
		tp.quota.Put(over)
		delete(s.pauses, "seat-top")
	})
	for _, a := range (<-view).Auths {
		if a.AuthID == "seat-top" && a.Score.Eligible {
			t.Errorf("score = %+v, want the seat at its ceiling", a.Score)
		}
	}
}

// held runs change under the boost store's lock.
func (tp *testPlugin) held(change func(*boostStore)) {
	tp.boosts.mu.Lock()
	defer tp.boosts.mu.Unlock()
	change(tp.boosts)
}
