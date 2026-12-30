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
			if d := tp.lastDecision(t); !strings.Contains(d.Note, "a seat in a higher priority tier is free again") {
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

	tp = tierPlugin(t)
	tp.pause(t, "seat-top")
	mixed := tierRequest("k")
	mixed.Candidates = append(mixed.Candidates, SchedulerAuthCandidate{ID: "other", Provider: "gemini", Priority: 10})
	resp = tp.pick(t, mixed)
	if resp.Handled || !slices.Equal(resp.ExcludeCandidates, []string{"seat-top"}) {
		t.Errorf("response = %+v, want a decline to the other provider's seat on the top tier", resp)
	}
	if d := tp.lastDecision(t); !strings.Contains(d.Note, "another provider holds the highest priority tier") {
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
		tp := tierPlugin(t)
		stale, _ := tp.quota.Get("seat-top")
		stale.ObservedAt = testNow.Add(-time.Hour)
		tp.quota.Put(stale)
		tp.ceil(t, "seat-top", 0.1)
		if resp := tp.pick(t, tierLadder("k")); resp.AuthID != "seat-a" {
			t.Errorf("response = %+v, want seat-a", resp)
		}
	})
}

// A seat whose pause gives way to a ceiling, and back, is held at every
// instant, so no pick and no status view finds it free.
func TestTheHoldsAreReadAtOneInstant(t *testing.T) {
	tp := tierPlugin(t)
	tp.pause(t, "seat-top")
	tp.ceilWindow(t, "seat-top", "seven_day", 0.01)
	store := tp.boosts
	paused, ceilings := store.holdTables(testNow)
	pause, ceiling := paused["seat-top"], ceilings["seat-top"]
	step := func(change func()) {
		store.mu.Lock()
		defer store.mu.Unlock()
		change()
	}
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			step(func() { delete(store.pauses, "seat-top") })
			step(func() { store.pauses["seat-top"] = pause })
			step(func() { delete(store.ceilings, "seat-top") })
			step(func() { store.ceilings["seat-top"] = ceiling })
		}
	}()
	defer func() { stop.Store(true); <-done }()
	req := tierRequest("")
	for i := range 10000 {
		if resp := tp.Plugin.pick(req); resp.AuthID == "seat-top" {
			t.Fatal("a pick chose a held seat")
		}
		if i%10 == 0 {
			for _, a := range tp.Scores(testNow, fableModel).Auths {
				if a.AuthID == "seat-top" && a.Pause == nil && a.Ceiling == nil {
					t.Fatal("the status view shows a held seat free")
				}
			}
		}
	}
}
