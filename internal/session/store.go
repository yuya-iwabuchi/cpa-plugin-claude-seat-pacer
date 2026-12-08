package session

import (
	"container/list"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// Store holds the conversation-to-credential bindings.
//
// Every method is safe for concurrent use, because the pick path runs with no
// serialization from the host. There is no background goroutine: expiry is
// driven by the caller through Sweep, and by Lookup dropping the entry it
// happens to touch. A goroutine here would answer to nothing the host can
// cancel and would run on after the plugin's shutdown, in unmapped code on a
// host that unmaps the library.
//
// A binding is scoped per provider and model as well as per conversation,
// because a model can be served by a different credential set than its
// siblings: a provider-blind or model-blind lookup hands back a credential
// that cannot serve the request.
//
// The lock is an RWMutex because every open status page reads this table on
// each refresh while the pick path shares it: All and CountByAuth take it for
// reading only, so a status request cannot serialize routing. counts is maintained on every
// insert and removal for the same reason — the per-credential tally is read on
// every status render and on every pick that falls back to least-bound, and
// walking the whole table for it costs the cap, which is 65536 by default.
type Store struct {
	mu  sync.RWMutex
	ttl time.Duration
	max int
	// order is the access order, most recently seen at the front, which is
	// what eviction reads. index resolves a composed key in O(1).
	order *list.List
	index map[string]*list.Element
	// counts is bindings per credential id, sized by the pool rather than by
	// the table.
	counts map[string]int
	// changes advances at every change to a binding or to the set of them.
	changes uint64
}

// Changes reports a counter that every change to the table advances: a
// binding made, refreshed, looked up, restored or removed. Two equal readings
// mean the table holds the same bindings with the same times and hits.
func (s *Store) Changes() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.changes
}

// entry is one binding plus the composed key it is filed under, so removing it
// does not have to recompose that key from its parts.
type entry struct {
	index   string
	binding model.Binding
}

// NewStore returns an empty store. ttl bounds idle time rather than total
// session length, so reuse refreshes it; maxSessions caps the table, evicting
// the least recently seen. A non-positive ttl disables expiry and a
// non-positive maxSessions disables the cap, neither of which
// model.Config.Normalize permits.
func NewStore(ttl time.Duration, maxSessions int) *Store {
	return &Store{
		ttl:    ttl,
		max:    maxSessions,
		order:  list.New(),
		index:  make(map[string]*list.Element),
		counts: make(map[string]int),
	}
}

// indexKey composes the table key for one conversation on one provider and
// model. The session key is already opaque and bounded, and provider and model
// are host-supplied identifiers, so the composite needs no hashing.
func indexKey(provider, modelID, sessionKey string) string {
	return provider + "|" + modelID + "|" + sessionKey
}

// Lookup returns the binding for a conversation on one provider and model. A
// hit refreshes LastSeen and counts a hit; a binding idle past the TTL is a
// miss and is dropped. An empty session key names no conversation and always
// misses.
func (s *Store) Lookup(provider, modelID, sessionKey string, now time.Time) (model.Binding, bool) {
	if sessionKey == "" {
		return model.Binding{}, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	el, ok := s.index[indexKey(provider, modelID, sessionKey)]
	if !ok {
		return model.Binding{}, false
	}
	e := el.Value.(*entry)
	if s.expired(e, now) {
		s.remove(el)
		return model.Binding{}, false
	}
	e.binding.LastSeen = now
	e.binding.Hits++
	s.changes++
	s.order.MoveToFront(el)
	return e.binding, true
}

// Bind pins a conversation on one provider and model to a credential and
// returns the resulting binding. Rebinding to the same credential refreshes
// the existing binding; a different credential replaces it, because a new
// credential means a new cached prefix. An entry idle past the TTL is treated
// as absent, so its hit count and bind time do not carry into a new
// conversation that reuses the key. An empty session key names no conversation
// and binds nothing.
func (s *Store) Bind(provider, modelID, sessionKey, authID string, now time.Time) model.Binding {
	if sessionKey == "" {
		return model.Binding{}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	key := indexKey(provider, modelID, sessionKey)
	if el, ok := s.index[key]; ok {
		e := el.Value.(*entry)
		if !s.expired(e, now) && e.binding.AuthID == authID {
			e.binding.LastSeen = now
			s.changes++
			s.order.MoveToFront(el)
			return e.binding
		}
		s.remove(el)
	}

	e := &entry{
		index: key,
		binding: model.Binding{
			SessionKey: sessionKey,
			Provider:   provider,
			Model:      modelID,
			AuthID:     authID,
			BoundAt:    now,
			LastSeen:   now,
		},
	}
	s.index[key] = s.order.PushFront(e)
	s.counts[authID]++
	s.changes++
	s.evict()
	return e.binding
}

// Restore files bindings an earlier run saved and reports how many it kept.
// Each keeps its credential, bind time, last-seen time and hit count. A binding
// naming no conversation or credential, seen after now, or idle past the TTL
// at now is skipped, as is one for a conversation the table already binds on
// that provider and model, which is the newer. Restored bindings file behind
// every binding already held, most recently seen first, and the cap then drops
// the least recently seen.
func (s *Store) Restore(saved []model.Binding, now time.Time) int {
	sorted := slices.Clone(saved)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].LastSeen.After(sorted[j].LastSeen) })

	s.mu.Lock()
	defer s.mu.Unlock()

	n := 0
	for _, b := range sorted {
		if b.SessionKey == "" || b.AuthID == "" || b.LastSeen.After(now) {
			continue
		}
		e := &entry{index: indexKey(b.Provider, b.Model, b.SessionKey), binding: b}
		if _, held := s.index[e.index]; held || s.expired(e, now) {
			continue
		}
		s.index[e.index] = s.order.PushBack(e)
		s.counts[b.AuthID]++
		s.changes++
		n++
	}
	return n - s.evict()
}

// DropAuth unbinds every session on a credential and returns how many it
// removed. A credential that has gone away or been disabled must not keep
// sessions pinned to it.
func (s *Store) DropAuth(authID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := 0
	for el := s.order.Front(); el != nil; {
		next := el.Next()
		if el.Value.(*entry).binding.AuthID == authID {
			s.remove(el)
			n++
		}
		el = next
	}
	return n
}

// All returns every binding, newest LastSeen first and ties broken by session
// key, provider and model, so the status UI renders the same table twice for
// the same state.
func (s *Store) All() []model.Binding {
	s.mu.RLock()
	out := make([]model.Binding, 0, len(s.index))
	for _, el := range s.index {
		out = append(out, el.Value.(*entry).binding)
	}
	s.mu.RUnlock()

	// Provider, model and session key together are the table key, so this
	// ordering is total and does not depend on how the entries were reached,
	// which is what lets the sort run outside the lock.
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case !a.LastSeen.Equal(b.LastSeen):
			return a.LastSeen.After(b.LastSeen)
		case a.SessionKey != b.SessionKey:
			return a.SessionKey < b.SessionKey
		case a.Provider != b.Provider:
			return a.Provider < b.Provider
		default:
			return a.Model < b.Model
		}
	})
	return out
}

// CountByAuth reports how many live bindings each credential holds at now,
// which is the per-credential session count the status UI shows. A binding
// idle past the TTL is not counted, though it stays in the table until Sweep
// or Lookup removes it.
//
// Expired bindings sit at the back of the access order, so only they are
// walked: the cost is the tally plus the expired tail, never the table.
func (s *Store) CountByAuth(now time.Time) map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	counts := make(map[string]int, len(s.counts))
	for authID, n := range s.counts {
		counts[authID] = n
	}
	for el := s.order.Back(); el != nil; el = el.Prev() {
		e := el.Value.(*entry)
		if !s.expired(e, now) {
			break
		}
		if counts[e.binding.AuthID]--; counts[e.binding.AuthID] <= 0 {
			delete(counts, e.binding.AuthID)
		}
	}
	return counts
}

// Len reports how many bindings are held, including any that have expired but
// not yet been swept.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.index)
}

// sweepSlack is how far short of expiry Sweep keeps walking. A pick reads
// its clock before it takes the lock, so concurrent picks can file a binding
// ahead of one seen a moment later, and the access order is monotonic in
// LastSeen only to within that gap.
const sweepSlack = time.Minute

// Sweep removes bindings idle past the TTL and returns how many it removed.
//
// It walks from the least recently seen end and stops at the first binding
// more than sweepSlack short of expiry, so it visits the expired tail and the
// bindings about to join it rather than the table. That removes every expired
// binding while the order is out of step by less than sweepSlack. A binding
// out of step by more waits for the first Sweep at which every binding behind
// it is within sweepSlack of expiry or has moved ahead of it, and each one
// does one or the other within the TTL.
func (s *Store) Sweep(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ttl <= 0 {
		return 0
	}
	n := 0
	for el := s.order.Back(); el != nil; {
		prev := el.Prev()
		e := el.Value.(*entry)
		if now.Sub(e.binding.LastSeen) <= s.ttl-sweepSlack {
			break
		}
		if s.expired(e, now) {
			s.remove(el)
			n++
		}
		el = prev
	}
	return n
}

// expired reports whether a binding has been idle longer than the TTL.
func (s *Store) expired(e *entry, now time.Time) bool {
	return s.ttl > 0 && now.Sub(e.binding.LastSeen) > s.ttl
}

// remove unlinks an element from the order, the index and the per-credential
// tally. It is the only way an entry leaves the table, so the tally cannot
// drift. Callers hold the lock.
func (s *Store) remove(el *list.Element) {
	e := el.Value.(*entry)
	delete(s.index, e.index)
	s.changes++
	s.order.Remove(el)
	if s.counts[e.binding.AuthID]--; s.counts[e.binding.AuthID] <= 0 {
		delete(s.counts, e.binding.AuthID)
	}
}

// evict drops least-recently-seen bindings until the table is within cap and
// reports how many it dropped. Callers hold the lock.
func (s *Store) evict() int {
	if s.max <= 0 {
		return 0
	}
	n := 0
	for len(s.index) > s.max {
		el := s.order.Back()
		if el == nil {
			break
		}
		s.remove(el)
		n++
	}
	return n
}
