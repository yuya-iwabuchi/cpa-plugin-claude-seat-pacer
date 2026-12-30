package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/quota"
)

// boostsFileName is the file, beside the history file, that carries the live
// and ended boosts, the ceilings and the pauses from one run to the next. Its
// name does not end in .json for the reason bindingsFileName's does not.
const boostsFileName = "boosts.state"

// boostsFileVersion is the format of the boosts file. A file of a newer
// version is left alone rather than misread, and one of an older version is
// set aside.
const boostsFileVersion = 1

// boostsFile is the on-disk form of the boost table.
type boostsFile struct {
	Version int           `json:"version"`
	Boosts  []model.Boost `json:"boosts"`
	// Ended is each credential's ended boosts, oldest first, keyed by
	// credential id. A build that does not know the key ignores it.
	Ended map[string][]model.BoostSpan `json:"ended,omitempty"`
	// Ceilings is every credential's ceiling. A build that does not know the
	// key ignores it.
	Ceilings []model.Ceiling `json:"ceilings,omitempty"`
	// Pauses is every live pause. A build that does not know the key ignores
	// it.
	Pauses []model.Pause `json:"pauses,omitempty"`
}

// ErrNoReset is the error Boost, Pause and SetCeiling return for a BoostReset
// span on a credential whose reading names no reset to last until.
var ErrNoReset = errors.New("the seat's reading names no reset")

// ErrUnknownSpan is the error Boost, Pause and SetCeiling return for a span
// they do not name.
var ErrUnknownSpan = errors.New("unknown boost span")

// ErrUnknownFamily is the error Boost returns for a family BoostFamily does
// not name.
var ErrUnknownFamily = errors.New("unknown model family")

// BoostFamily is the family a boost set for family covers, spelled as
// model.Families spells it: "" for every request, and otherwise the member
// of model.Families that family names whole, ignoring case. Any other family
// is ErrUnknownFamily.
func BoostFamily(family string) (string, error) {
	if family == "" {
		return "", nil
	}
	for _, f := range model.Families {
		if strings.EqualFold(f, family) {
			return f, nil
		}
	}
	return "", fmt.Errorf("%w %q", ErrUnknownFamily, family)
}

// boostStore holds the live boosts, the ended ones, the ceilings and the
// pauses, by credential id. A boost that runs out moves to the ended ones when
// the store next reads it. It locks internally, so a pick reads it without
// the plugin's mutex. saveMu is held across each change and the file write
// that follows it, and across a restore, so the file and the table never
// disagree once a change returns unless the write failed, which unsaved
// records.
type boostStore struct {
	mu     sync.Mutex
	boosts map[string]model.Boost
	// ended holds each credential's ended boosts, oldest first, at most
	// model.BoostsEndedMax of them.
	ended map[string][]model.BoostSpan
	// ceilings holds each credential's ceiling, with at least one level,
	// which may since have ended. A change stores a new Ceiling with its own
	// Levels map, so a Ceiling read out of the store is never written again.
	ceilings map[string]model.Ceiling
	// pauses holds each credential's pause, which may since have ended.
	pauses map[string]model.Pause
	// missed holds the credentials with a boost, a ceiling or a pause the
	// latest listing left out.
	missed map[string]struct{}
	// unsaved is the error of the last write of the boosts file, which
	// failed, and empty while the file holds the table. mu guards it, and
	// saveMu is held across every change to it.
	unsaved string
	// held is why the last restore could not read the boosts file, which
	// holds every write and removal of the file until a restore reads it,
	// and empty while writes go ahead. aside is the name the last restore
	// moved an unparseable file to, and empty when it moved none; asideKept
	// marks a restore that kept the changes made under a hold over it. mu
	// guards all three, and saveMu is held across every change to them.
	held      string
	aside     string
	asideKept bool
	saveMu    sync.Mutex
}

// setUnsaved records the outcome of a write of the boosts file. The caller
// holds saveMu.
func (s *boostStore) setUnsaved(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsaved = ""
	if err != nil {
		s.unsaved = err.Error()
	}
}

// unsavedErr is the error of the last write of the boosts file when it
// failed, and empty while the file holds the table.
func (s *boostStore) unsavedErr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unsaved
}

// heldErr is why the boosts file could not be read while its writes are
// held, and empty while they go ahead.
func (s *boostStore) heldErr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held
}

// asideFile is the name the last restore moved an unparseable boosts file
// to, and empty when it moved none. kept reports that the restore kept the
// changes made under a hold rather than starting empty.
func (s *boostStore) asideFile() (aside string, kept bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.aside, s.asideKept
}

// setRestored records the outcome of a restore: held for a file it could not
// read, aside for one it moved away, and kept for one that kept the changes
// made under a hold. The caller holds saveMu.
func (s *boostStore) setRestored(held, aside string, kept bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held, s.aside, s.asideKept = held, aside, aside != "" && kept
}

func newBoostStore() *boostStore {
	return &boostStore{boosts: make(map[string]model.Boost), ended: make(map[string][]model.BoostSpan), ceilings: make(map[string]model.Ceiling), pauses: make(map[string]model.Pause)}
}

// setPause records pause, replacing any pause on its credential.
func (s *boostStore) setPause(pause model.Pause) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pauses[pause.AuthID] = pause
}

// clearPause drops the pause on authID and reports whether one held at now.
// A non-nil want is the end the caller expects the pause in force to have,
// zero for none: when one holds at now and ends elsewhere, clearPause keeps
// it and returns model.ErrPauseEndChanged.
func (s *boostStore) clearPause(authID string, want *time.Time, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pause, ok := s.pauses[authID]
	held := ok && pause.Active(now)
	if held && !endsAsSeen(pause.Until, want) {
		return false, model.ErrPauseEndChanged
	}
	delete(s.pauses, authID)
	return held, nil
}

// endsAsSeen reports whether a setting ending at until, zero for no end, is
// the one a caller that expects want saw: want is nil when the caller names
// no end, zero for none, and otherwise matches until within
// model.CeilingEndTolerance.
func endsAsSeen(until time.Time, want *time.Time) bool {
	return want == nil || (model.CeilingLevel{Until: until}).EndsAt(*want)
}

// paused returns the pause on authID that holds at now.
func (s *boostStore) paused(authID string, now time.Time) (model.Pause, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pause, ok := s.pauses[authID]
	return pause, ok && pause.Active(now)
}

// pauseTable returns each pause that holds at now, by credential id.
func (s *boostStore) pauseTable(now time.Time) map[string]model.Pause {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pausesAt(now)
}

// holdTables returns pauseTable and ceilingTable as of one instant of the
// store, so a seat whose pause gives way to a ceiling is held in the pair.
// read runs under the same lock, given the ceilings, for the usage readings
// they are held to: no pause or ceiling changes between them. It may take the
// quota store's lock, which nothing holds while asking for this one.
func (s *boostStore) holdTables(now time.Time, read func(map[string]model.Ceiling)) (map[string]model.Pause, map[string]model.Ceiling) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ceilings := s.ceilingsAt(now)
	read(ceilings)
	return s.pausesAt(now), ceilings
}

// pausesAt is pauseTable under a held mu.
func (s *boostStore) pausesAt(now time.Time) map[string]model.Pause {
	out := make(map[string]model.Pause, len(s.pauses))
	for id, pause := range s.pauses {
		if pause.Active(now) {
			out[id] = pause
		}
	}
	return out
}

// pauseList returns each pause that holds at now, ordered by credential id.
func (s *boostStore) pauseList(now time.Time) []model.Pause {
	table := s.pauseTable(now)
	out := make([]model.Pause, 0, len(table))
	for _, id := range slices.Sorted(maps.Keys(table)) {
		out = append(out, table[id])
	}
	return out
}

// newestEnded is a copy of the last model.BoostsEndedMax of spans, which run
// oldest first.
func newestEnded(spans []model.BoostSpan) []model.BoostSpan {
	return slices.Clone(spans[max(0, len(spans)-model.BoostsEndedMax):])
}

// endLocked records b on authID as ended at t for the reason end, dropping
// the oldest ended boosts past model.BoostsEndedMax. A boost that ends where
// it was set is not recorded. The caller holds mu.
func (s *boostStore) endLocked(authID string, b model.Boost, t time.Time, end string) {
	if !t.After(b.SetAt) {
		return
	}
	s.ended[authID] = newestEnded(append(s.ended[authID], b.Ended(t, end)))
}

// sweepLocked moves the boost on authID to the ended ones when it has run out
// by now. The caller holds mu.
func (s *boostStore) sweepLocked(authID string, now time.Time) {
	if b, ok := s.boosts[authID]; ok && !b.Active(now) {
		delete(s.boosts, authID)
		s.endLocked(authID, b, b.Until, model.BoostEndRanOut)
	}
}

// active returns the boost on authID that holds at now.
func (s *boostStore) active(authID string, now time.Time) (model.Boost, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boosts[authID]
	return b, ok && b.Active(now)
}

// boosted is the predicate pace.ApplyBoosts takes for a request whose model
// model.FamilyOf folds onto family: a boost active at now that covers family.
func (s *boostStore) boosted(now time.Time, family string) func(string) bool {
	return func(id string) bool {
		b, ok := s.active(id, now)
		return ok && b.Covers(family)
	}
}

// set records b, ending any boost live on its credential where b begins.
func (s *boostStore) set(b model.Boost) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(b.AuthID, b.SetAt)
	if prev, ok := s.boosts[b.AuthID]; ok {
		s.endLocked(b.AuthID, prev, b.SetAt, model.BoostEndReplaced)
	}
	s.boosts[b.AuthID] = b
}

// clear ends the boost live on authID at now and reports whether there was
// one. A non-nil want is the end the caller expects that boost to have, zero
// for none: when it ends elsewhere, clear keeps it and returns
// model.ErrBoostEndChanged.
func (s *boostStore) clear(authID string, want *time.Time, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(authID, now)
	b, ok := s.boosts[authID]
	if ok && !endsAsSeen(b.Until, want) {
		return false, model.ErrBoostEndChanged
	}
	if ok {
		delete(s.boosts, authID)
		s.endLocked(authID, b, now, model.BoostEndCleared)
	}
	return ok, nil
}

// seat returns the boost live on authID at now, or nil, and a copy of its
// ended boosts.
func (s *boostStore) seat(authID string, now time.Time) (*model.Boost, []model.BoostSpan) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(authID, now)
	var live *model.Boost
	if b, ok := s.boosts[authID]; ok {
		live = &b
	}
	return live, slices.Clone(s.ended[authID])
}

// live returns every boost that holds at now, by credential id, moving the
// ones that ran out to the ended ones.
func (s *boostStore) live(now time.Time) []model.Boost {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveLocked(now)
}

// liveLocked is live for a caller that holds mu.
func (s *boostStore) liveLocked(now time.Time) []model.Boost {
	out := make([]model.Boost, 0, len(s.boosts))
	for id := range s.boosts {
		s.sweepLocked(id, now)
		if b, ok := s.boosts[id]; ok {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AuthID < out[j].AuthID })
	return out
}

// table returns every boost that holds at now, as live does, and a copy of
// every credential's ended boosts, read under one hold of mu so that no
// boost is in both.
func (s *boostStore) table(now time.Time) ([]model.Boost, map[string][]model.BoostSpan) {
	s.mu.Lock()
	defer s.mu.Unlock()
	live := s.liveLocked(now)
	ended := make(map[string][]model.BoostSpan, len(s.ended))
	for id, spans := range s.ended {
		ended[id] = slices.Clone(spans)
	}
	return live, ended
}

// setCeilingLevel sets window key of authID's ceiling to l, making a
// ceiling when the credential has none at now, and returns the ceiling. With
// keepEnd, a key whose level holds at now keeps that level's span and end.
func (s *boostStore) setCeilingLevel(authID, key string, l model.CeilingLevel, keepEnd bool, want *time.Time, now time.Time) (model.Ceiling, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, _ := s.ceilings[authID].At(now)
	if prev, ok := c.Levels[key]; ok && keepEnd {
		l.Span, l.Until, l.Since = prev.Span, prev.Until, prev.Since
	}
	if want != nil && !l.EndsAt(*want) {
		return model.Ceiling{}, model.ErrCeilingEndChanged
	}
	c.AuthID = authID
	c = c.WithLevel(key, l, now)
	s.ceilings[authID] = c
	return c, nil
}

// clearCeilingLevel clears the level on window key of authID's ceiling,
// dropping the ceiling once it holds no level, and reports whether there was
// a level that held at now to clear. A non-nil want is the end the caller
// expects that level to have, zero for none: when it ends elsewhere,
// clearCeilingLevel keeps it and returns model.ErrCeilingEndChanged.
func (s *boostStore) clearCeilingLevel(authID, key string, want *time.Time, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	held, _ := s.ceilings[authID].At(now)
	if l, ok := held.Levels[key]; ok && !endsAsSeen(l.Until, want) {
		return false, model.ErrCeilingEndChanged
	}
	c, ok := s.ceilings[authID].WithoutLevel(key, now)
	switch {
	case !ok:
	case len(c.Levels) == 0:
		delete(s.ceilings, authID)
	default:
		s.ceilings[authID] = c
	}
	return ok, nil
}

// ceiling returns authID's ceiling with the levels that hold at now,
// reporting false when none does.
func (s *boostStore) ceiling(authID string, now time.Time) (model.Ceiling, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ceilings[authID].At(now)
}

// resetAt is quota.Store.ResetSince: when authID's window key reset after
// since, and whether it did.
type resetAt func(authID, key string, since time.Time) (time.Time, bool)

// endAtResets brings forward the end of each boost, pause and ceiling level
// holding at now on a BoostReset span to the reset its window had since the
// span began, where reset names one before the span's end, and reports
// whether it moved any.
func (s *boostStore) endAtResets(reset resetAt, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	earlier := func(span, authID, key string, since, until time.Time) (time.Time, bool) {
		if span != model.BoostReset || key == "" || since.IsZero() || until.IsZero() || !now.Before(until) {
			return time.Time{}, false
		}
		at, ok := reset(authID, key, since)
		return at, ok && at.Before(until)
	}
	moved := false
	for id, b := range s.boosts {
		if at, ok := earlier(b.Span, id, b.ResetWindow, b.SetAt, b.Until); ok {
			b.Until = at
			s.boosts[id] = b
			s.sweepLocked(id, now)
			moved = true
		}
	}
	for id, pause := range s.pauses {
		if at, ok := earlier(pause.Span, id, pause.ResetWindow, pause.SetAt, pause.Until); ok {
			pause.Until = at
			s.pauses[id] = pause
			moved = true
		}
	}
	for id, c := range s.ceilings {
		var levels map[string]model.CeilingLevel
		for key, l := range c.Levels {
			if at, ok := earlier(l.Span, id, key, l.Since, l.Until); ok {
				if levels == nil {
					levels = maps.Clone(c.Levels)
				}
				l.Until = at
				levels[key] = l
			}
		}
		if levels != nil {
			c.Levels = levels
			s.ceilings[id] = c
			moved = true
		}
	}
	return moved
}

// ceilingTable returns each ceiling with a level that holds at now, holding
// only those levels, by credential id.
func (s *boostStore) ceilingTable(now time.Time) map[string]model.Ceiling {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ceilingsAt(now)
}

// ceilingsAt is ceilingTable under a held mu.
func (s *boostStore) ceilingsAt(now time.Time) map[string]model.Ceiling {
	out := make(map[string]model.Ceiling, len(s.ceilings))
	for id, c := range s.ceilings {
		if c, ok := c.At(now); ok {
			out[id] = c
		}
	}
	return out
}

// ceilingList returns each ceiling with a level that holds at now, holding
// only those levels, ordered by credential id.
func (s *boostStore) ceilingList(now time.Time) []model.Ceiling {
	table := s.ceilingTable(now)
	out := make([]model.Ceiling, 0, len(table))
	for _, c := range table {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AuthID < out[j].AuthID })
	return out
}

// prune drops every boost, live or ended, every ceiling and every pause on a
// credential
// that neither keep nor the listing before it holds, the one listing's grace
// quota.Store.Prune gives a credential's history, and reports whether it
// dropped any.
func (s *boostStore) prune(keep map[string]struct{}) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	dropped := false
	missed := make(map[string]struct{})
	check := func(id string) {
		if _, ok := keep[id]; ok {
			return
		}
		if _, ok := s.missed[id]; ok {
			delete(s.boosts, id)
			delete(s.ended, id)
			delete(s.ceilings, id)
			delete(s.pauses, id)
			dropped = true
			return
		}
		missed[id] = struct{}{}
	}
	for id := range s.boosts {
		check(id)
	}
	for id := range s.ended {
		check(id)
	}
	for id := range s.ceilings {
		check(id)
	}
	for id := range s.pauses {
		check(id)
	}
	s.missed = missed
	return dropped
}

// replace swaps the table for boosts, ended, ceilings and pauses, moving a
// boost that ran out by now to the ended ones, dropping a ceiling level an
// operator cannot set or that ended by now, skipping a ceiling left with no
// level, and skipping a pause that ended by now. A live boost's family is
// spelled as BoostFamily spells it, and a boost on a family BoostFamily does
// not name is dropped. It reports how many levels and how many boosts it
// dropped as ones an operator cannot set.
func (s *boostStore) replace(boosts []model.Boost, ended map[string][]model.BoostSpan, ceilings []model.Ceiling, pauses []model.Pause, now time.Time) (invalid, badBoosts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.boosts = make(map[string]model.Boost, len(boosts))
	s.ended = make(map[string][]model.BoostSpan, len(ended))
	s.ceilings = make(map[string]model.Ceiling, len(ceilings))
	s.pauses = make(map[string]model.Pause, len(pauses))
	for _, pause := range pauses {
		if pause.AuthID != "" && pause.Active(now) {
			s.pauses[pause.AuthID] = pause
		}
	}
	for _, c := range ceilings {
		levels := make(map[string]model.CeilingLevel, len(c.Levels))
		for key, l := range c.Levels {
			switch {
			case !model.ValidCeilingKey(key) || !model.ValidCeilingLevel(l.Level):
				invalid++
			case l.Active(now):
				levels[key] = l
			}
		}
		if c.AuthID != "" && len(levels) > 0 {
			c.Levels = levels
			s.ceilings[c.AuthID] = c
		}
	}
	for id, spans := range ended {
		if id == "" || len(spans) == 0 {
			continue
		}
		s.ended[id] = newestEnded(spans)
	}
	for _, b := range boosts {
		if b.AuthID == "" {
			continue
		}
		family, err := BoostFamily(b.Family)
		if err != nil {
			badBoosts++
			continue
		}
		b.Family = family
		s.boosts[b.AuthID] = b
		s.sweepLocked(b.AuthID, now)
	}
	return invalid, badBoosts
}

// boostTable is the whole boost table as one read of the store holds it.
type boostTable struct {
	boosts   []model.Boost
	ended    map[string][]model.BoostSpan
	ceilings []model.Ceiling
	pauses   []model.Pause
}

// snapshot returns the table as it holds at now.
func (s *boostStore) snapshot(now time.Time) boostTable {
	live, ended := s.table(now)
	return boostTable{boosts: live, ended: ended, ceilings: s.ceilingList(now), pauses: s.pauseList(now)}
}

// overlay lays t over the table. On a credential with a live boost in both,
// the one set later stays live and the other ends, replaced, where the later
// one was set; t's other live boosts join the table. t's ended boosts join
// each credential's own, which stay ordered by when each was set, oldest
// first, dropping the oldest past model.BoostsEndedMax. Each of t's ceiling
// levels replaces the level on that window, and each of t's pauses the
// credential's pause.
func (s *boostStore) overlay(t boostTable) {
	s.mu.Lock()
	defer s.mu.Unlock()
	touched := make(map[string]struct{}, len(t.ended)+len(t.boosts))
	for id, spans := range t.ended {
		s.ended[id] = append(slices.Clone(s.ended[id]), spans...)
		touched[id] = struct{}{}
	}
	for _, b := range t.boosts {
		id := b.AuthID
		touched[id] = struct{}{}
		prev, ok := s.boosts[id]
		switch {
		case !ok:
			s.boosts[id] = b
		case b.SetAt.After(prev.SetAt):
			s.ended[id] = append(s.ended[id], prev.Ended(b.SetAt, model.BoostEndReplaced))
			s.boosts[id] = b
		case prev.SetAt.After(b.SetAt):
			s.ended[id] = append(s.ended[id], b.Ended(prev.SetAt, model.BoostEndReplaced))
		}
	}
	for id := range touched {
		spans := s.ended[id]
		if len(spans) == 0 {
			continue
		}
		sort.SliceStable(spans, func(i, j int) bool { return spans[i].SetAt.Before(spans[j].SetAt) })
		s.ended[id] = newestEnded(spans)
	}
	for _, c := range t.ceilings {
		levels := maps.Clone(s.ceilings[c.AuthID].Levels)
		if levels == nil {
			levels = make(map[string]model.CeilingLevel, len(c.Levels))
		}
		maps.Copy(levels, c.Levels)
		c.Levels = levels
		s.ceilings[c.AuthID] = c
	}
	for _, pause := range t.pauses {
		s.pauses[pause.AuthID] = pause
	}
}

// adopt swaps the boosts, the ended boosts, the ceilings and the pauses for
// from's in one hold of mu. A pick reads the ceilings, the pauses and each
// seat's boost under holds of their own, so one pick that spans the swap can
// see some of each table.
// from is a store no other goroutine holds.
func (s *boostStore) adopt(from *boostStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.boosts, s.ended, s.ceilings, s.pauses = from.boosts, from.ended, from.ceilings, from.pauses
}

// Boost boosts authID for span from now, for the requests of family, read by
// BoostFamily, and saves the table, replacing any boost on authID. A
// BoostReset span ends at the reset BoostResetAt reads for family from the
// credential's latest reading, or earlier when that window resets first.
func (p *Plugin) Boost(authID, span, family string, now time.Time) (model.Boost, error) {
	family, err := BoostFamily(family)
	if err != nil {
		return model.Boost{}, err
	}
	until, window, err := p.spanEnd(authID, span, family, now)
	if err != nil {
		return model.Boost{}, err
	}
	b := model.Boost{AuthID: authID, Span: span, SetAt: now, Until: until, ResetWindow: window, Family: family}
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	p.boosts.set(b)
	p.saveBoostsLocked(now)
	return b, nil
}

// spanEnd returns when span, set on authID at now for the requests of family,
// "" for every request, ends, zero for model.BoostUntilCleared, and for
// model.BoostReset the model.CeilingKey of the window whose reset that is.
func (p *Plugin) spanEnd(authID, span, family string, now time.Time) (time.Time, string, error) {
	switch span {
	case model.BoostHour:
		return now.Add(time.Hour), "", nil
	case model.BoostFourHours:
		return now.Add(4 * time.Hour), "", nil
	case model.BoostUntilCleared:
		return time.Time{}, "", nil
	case model.BoostReset:
		snap, _ := p.quota.Get(authID)
		if until, window := boostReset(snap, family, now); !until.IsZero() {
			return until, window, nil
		}
		return time.Time{}, "", ErrNoReset
	}
	return time.Time{}, "", fmt.Errorf("%w %q", ErrUnknownSpan, span)
}

// Pause pauses authID for span from now, replacing any pause on it, and
// saves the table. A BoostReset span ends at the reset BoostResetAt reads
// from the credential's latest reading, or earlier when that window resets
// first. A non-nil want is the end the caller
// expects, zero for none: when the pause would end elsewhere, past
// model.CeilingEndTolerance, or a reset span's reading names no reset any
// more, Pause changes nothing and returns model.ErrPauseEndChanged.
func (p *Plugin) Pause(authID, span string, want *time.Time, now time.Time) (model.Pause, error) {
	until, window, err := p.spanEnd(authID, span, "", now)
	if errors.Is(err, ErrNoReset) && want != nil {
		return model.Pause{}, fmt.Errorf("%w: %w", model.ErrPauseEndChanged, err)
	}
	if err != nil {
		return model.Pause{}, err
	}
	if !endsAsSeen(until, want) {
		return model.Pause{}, model.ErrPauseEndChanged
	}
	pause := model.Pause{AuthID: authID, Span: span, SetAt: now, Until: until, ResetWindow: window}
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	p.boosts.setPause(pause)
	p.saveBoostsLocked(now)
	return pause, nil
}

// Unpause clears the pause on authID, saves the table, and reports whether
// one held. A non-nil want is the end the caller expects the pause in force
// to have, zero for none: when it ends elsewhere, past
// model.CeilingEndTolerance, Unpause changes nothing and returns
// model.ErrPauseEndChanged.
func (p *Plugin) Unpause(authID string, want *time.Time, now time.Time) (bool, error) {
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	ok, err := p.boosts.clearPause(authID, want, now)
	if ok {
		p.saveBoostsLocked(now)
	}
	return ok, err
}

// Unboost clears the boost on authID, saves the table, and reports whether
// there was one. A non-nil want is the end the caller expects the boost to
// have, zero for none: when it ends elsewhere, past
// model.CeilingEndTolerance, Unboost changes nothing and returns
// model.ErrBoostEndChanged.
func (p *Plugin) Unboost(authID string, want *time.Time, now time.Time) (bool, error) {
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	ok, err := p.boosts.clear(authID, want, now)
	if ok {
		p.saveBoostsLocked(now)
	}
	return ok, err
}

// ErrCeilingLevel is the error SetCeiling returns for a level an operator
// cannot set.
var ErrCeilingLevel = errors.New("ceiling level out of range")

// ErrCeilingWindow is the error SetCeiling returns for a window key that
// model.ValidCeilingKey refuses.
var ErrCeilingWindow = errors.New("unknown ceiling window")

// SetCeiling sets the level on window, a model.CeilingKey, of authID's
// ceiling to level, a fraction in whole percent between model.CeilingMin and
// model.CeilingMax, keeps the levels on its other windows, saves the table,
// and returns the ceiling. The level lasts for span, a boost span counted
// from now whose BoostReset is the window's own reset; an empty span keeps
// the window's span and end when it has a level, and otherwise lasts until
// cleared. A non-nil want is the end the caller expects the level to have,
// zero for none: when the level would end elsewhere, past
// model.CeilingEndTolerance, or a reset span's window names no reset any
// more, SetCeiling changes nothing and returns model.ErrCeilingEndChanged.
func (p *Plugin) SetCeiling(authID, window string, level float64, span string, want *time.Time, now time.Time) (model.Ceiling, error) {
	if !model.ValidCeilingKey(window) {
		return model.Ceiling{}, fmt.Errorf("%w: %q", ErrCeilingWindow, window)
	}
	if !model.ValidCeilingLevel(level) {
		return model.Ceiling{}, fmt.Errorf("%w: %v", ErrCeilingLevel, level)
	}
	l := model.CeilingLevel{Level: level}
	if span != "" {
		until, err := p.ceilingEnd(authID, window, span, now)
		if errors.Is(err, ErrNoReset) && want != nil {
			return model.Ceiling{}, fmt.Errorf("%w: %w", model.ErrCeilingEndChanged, err)
		}
		if err != nil {
			return model.Ceiling{}, err
		}
		if span != model.BoostUntilCleared {
			l.Span, l.Until, l.Since = span, until, now
		}
	}
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	c, err := p.boosts.setCeilingLevel(authID, window, l, span == "", want, now)
	if err != nil {
		return model.Ceiling{}, err
	}
	p.saveBoostsLocked(now)
	return c, nil
}

// ceilingEnd returns when span, set on window of authID at now, ends: zero
// for model.BoostUntilCleared. A BoostReset span ends at the window's own
// reset as its latest reading names it.
func (p *Plugin) ceilingEnd(authID, window, span string, now time.Time) (time.Time, error) {
	if span != model.BoostReset {
		until, _, err := p.spanEnd(authID, span, "", now)
		return until, err
	}
	snap, _ := p.quota.Get(authID)
	if until := CeilingResetAt(snap, window, now); !until.IsZero() {
		return until, nil
	}
	return time.Time{}, ErrNoReset
}

// CeilingResetAt is the reset a BoostReset ceiling level on window key lasts
// until: the reset of the window snap names under key: a 5-hour
// reset when it lies ahead of now, or a weekly reset carried forward by
// whole weeks past now. Zero when the reading names none.
func CeilingResetAt(snap model.AuthSnapshot, key string, now time.Time) time.Time {
	for _, w := range snap.Windows {
		if w.ResetsAt.IsZero() || model.CeilingKey(w) != key {
			continue
		}
		if w.Kind == model.WindowSession {
			if w.ResetsAt.After(now) {
				return w.ResetsAt
			}
			continue
		}
		return nextWeeklyReset(w.ResetsAt, now)
	}
	return time.Time{}
}

// ClearCeiling clears the level on window of authID's ceiling, keeping the
// levels on its other windows and dropping the ceiling once none is left,
// saves the table, and reports whether that window had a level. A non-nil
// want is the end the caller expects that level to have, zero for none: when
// it ends elsewhere, past model.CeilingEndTolerance, ClearCeiling changes
// nothing and returns model.ErrCeilingEndChanged.
func (p *Plugin) ClearCeiling(authID, window string, want *time.Time, now time.Time) (bool, error) {
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	ok, err := p.boosts.clearCeilingLevel(authID, window, want, now)
	if ok {
		p.saveBoostsLocked(now)
	}
	return ok, err
}

// endBoostsAtResets ends each boost, pause and ceiling level on a reset span
// whose window has reset since the span began, at that reset, and saves the
// table when it ended one.
func (p *Plugin) endBoostsAtResets(now time.Time) {
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	if p.boosts.endAtResets(p.quota.ResetSince, now) {
		p.saveBoostsLocked(now)
	}
}

// pruneBoosts drops every boost, ceiling and pause on a credential absent from
// keep and from the listing before it, and saves the table when it dropped
// one.
func (p *Plugin) pruneBoosts(keep map[string]struct{}, now time.Time) {
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	if p.boosts.prune(keep) {
		p.saveBoostsLocked(now)
	}
}

// BoostResetAt is the reset a BoostReset span on the requests of family lasts
// until: for a family other than "", that family's weekly window's, else the
// all-models weekly window's, else the soonest model-family weekly window's,
// else the 5-hour window's when it lies ahead of now, skipping a window that
// names no reset. A weekly reset at or before now has rolled over since the
// reading, so it is carried forward by whole weeks. Zero when the reading
// names none.
func BoostResetAt(snap model.AuthSnapshot, family string, now time.Time) time.Time {
	at, _ := boostReset(snap, family, now)
	return at
}

// boostReset is BoostResetAt with the model.CeilingKey of the window whose
// reset it is.
func boostReset(snap model.AuthSnapshot, family string, now time.Time) (time.Time, string) {
	familyKey := model.CeilingKey(model.Window{Kind: model.WindowWeeklyScoped, Scope: family})
	var weekly, scoped, session, own time.Time
	var scopedKey string
	for _, w := range snap.Windows {
		if w.ResetsAt.IsZero() {
			continue
		}
		switch w.Kind {
		case model.WindowWeekly:
			weekly = nextWeeklyReset(w.ResetsAt, now)
		case model.WindowWeeklyScoped:
			r := nextWeeklyReset(w.ResetsAt, now)
			if scoped.IsZero() || r.Before(scoped) {
				scoped, scopedKey = r, model.CeilingKey(w)
			}
			if familyKey != "" && model.CeilingKey(w) == familyKey {
				own = r
			}
		case model.WindowSession:
			if w.ResetsAt.After(now) {
				session = w.ResetsAt
			}
		}
	}
	switch {
	case !own.IsZero():
		return own, familyKey
	case !weekly.IsZero():
		return weekly, string(model.WindowWeekly)
	case !scoped.IsZero():
		return scoped, scopedKey
	case !session.IsZero():
		return session, string(model.WindowSession)
	}
	return time.Time{}, ""
}

// nextWeeklyReset is the first weekly reset after now on the cycle reset
// falls on.
func nextWeeklyReset(reset, now time.Time) time.Time {
	if reset.After(now) {
		return reset
	}
	return reset.Add((now.Sub(reset)/model.WeeklyDuration + 1) * model.WeeklyDuration)
}

// boostsPath is where the boosts file lives: in the history file's directory.
// Empty when no history location is known, which keeps boosts in memory only.
func (p *Plugin) boostsPath() string {
	if p.opts.HistoryFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(p.opts.HistoryFile), boostsFileName)
}

// saveBoostsLocked writes the live and ended boosts, the ceilings and the
// live pauses to the boosts file, or removes the file when it would hold
// none. The caller holds saveMu. While the last restore could not read the
// file, it neither writes nor removes it. A failed write marks the table
// unsaved, and the next change, each poll tick, each configure other than a
// build's register or first configure, plugin.quiesce and a shutdown of a
// build not yet handed over each write an unsaved table again; a register or
// first configure takes the file instead. The failure goes to host.log, which
// a host that has already closed the build's callbacks drops.
func (p *Plugin) saveBoostsLocked(now time.Time) {
	path := p.boostsPath()
	if path == "" || p.boosts.heldErr() != "" {
		return
	}
	live, ended := p.boosts.table(now)
	ceilings := p.boosts.ceilingList(now)
	pauses := p.boosts.pauseList(now)
	if len(live) == 0 && len(ended) == 0 && len(ceilings) == 0 && len(pauses) == 0 {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		p.boosts.setUnsaved(err)
		if err != nil {
			p.host.log("warn", "claude-seat-pacer could not remove the boosts file", map[string]any{"error": err.Error()})
		}
		return
	}
	body, err := json.Marshal(boostsFile{Version: boostsFileVersion, Boosts: live, Ended: ended, Ceilings: ceilings, Pauses: pauses})
	if err == nil {
		err = quota.WriteFile(path, body)
	}
	p.boosts.setUnsaved(err)
	if err != nil {
		p.host.log("warn", "claude-seat-pacer could not save the boosts", map[string]any{"error": err.Error()})
	}
}

// retryBoostSave writes a table whose last save failed, and does nothing when
// no save is pending or the file's writes are held. It runs at each poll tick
// and, when the host stops the build, at plugin.quiesce and shutdown.
func (p *Plugin) retryBoostSave() {
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	if p.boosts.unsavedErr() != "" {
		p.saveBoostsLocked(p.now())
	}
}

// resumeBoosts runs at each configure that does not restore the table: it
// restores again while the last restore could not read the boosts file,
// keeping the changes made since, and otherwise writes a table whose last
// save failed.
func (p *Plugin) resumeBoosts() {
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	switch {
	case p.boosts.heldErr() != "":
		p.restoreBoostsLocked(p.now(), true)
	case p.boosts.unsavedErr() != "":
		p.saveBoostsLocked(p.now())
	}
}

// errBoostsNewer reports a boosts file of a newer version than this build
// reads.
var errBoostsNewer = errors.New("boosts file is of a newer version than this build reads")

// readBoostsFile reads the boosts file at path. A missing file reads as an
// empty one. A file whose version is a number above boostsFileVersion is
// err, whatever the rest of it holds, since a newer format may change any
// field. Otherwise a file that does not parse, or names another version, is
// moved aside by quota.MoveAside and reads as an empty one, with aside naming
// where it went and bad why. Any other failure, one that could not be moved
// aside included, is err, and the file stays where it is.
func readBoostsFile(path string, now time.Time) (f boostsFile, aside string, bad, err error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return boostsFile{}, "", nil, nil
	}
	if err != nil {
		return boostsFile{}, "", nil, err
	}
	var head struct {
		Version any `json:"version"`
	}
	if json.Unmarshal(body, &head) == nil {
		if v, ok := head.Version.(float64); ok && v > boostsFileVersion {
			return boostsFile{}, "", nil, fmt.Errorf("%w: it names version %v", errBoostsNewer, v)
		}
	}
	parseErr := json.Unmarshal(body, &f)
	switch {
	case parseErr == nil && f.Version == boostsFileVersion:
		return f, "", nil, nil
	case parseErr == nil:
		parseErr = fmt.Errorf("boosts file names version %d", f.Version)
	}
	aside, err = quota.MoveAside(path, now)
	if err != nil {
		return boostsFile{}, "", nil, fmt.Errorf("boosts file is unreadable (%v) and could not be moved aside: %w", parseErr, err)
	}
	return boostsFile{}, aside, parseErr, nil
}

// restoreBoosts replaces the boost table, the ceilings and the pauses with
// the boosts file's. It runs when a build registers or takes its first
// configure; from then on the table in memory is the build's own, and each
// change writes it to the file. A host that loads the same library again
// reuses the build's memory and registers it again, so the build takes
// whatever table another build has written since.
//
// A missing file leaves the table empty. One that does not parse, or names an
// older version, is moved aside and leaves the table empty, or the changes
// kept under a hold, and the status view names where it went. A file that
// cannot be read, or names a newer version, stays as it is: the table starts
// empty, every write and removal of the file is held, the status view says
// so, and each reconfigure within the run restores again until one reads the
// file. Changes made while the
// writes are held apply in memory, and the reconfigure that reads the file
// lays them over the file's table and saves the result. A register starts a
// new run: it drops the hold and the changes kept under it, and starts from
// the file alone.
func (p *Plugin) restoreBoosts(now time.Time) {
	p.boosts.saveMu.Lock()
	defer p.boosts.saveMu.Unlock()
	p.restoreBoostsLocked(now, false)
}

// restoreBoostsLocked is restoreBoosts for a caller that holds saveMu. With
// keep, a restore while the file is held keeps the changes made under the
// hold, as a reconfigure within the run does. The boosts, the ended boosts,
// the ceilings and the pauses are each swapped whole.
func (p *Plugin) restoreBoostsLocked(now time.Time, keep bool) {
	path := p.boostsPath()
	if path == "" {
		return
	}
	wasHeld := ""
	if keep {
		wasHeld = p.boosts.heldErr()
	}
	p.boosts.setUnsaved(nil)
	f, aside, bad, err := readBoostsFile(path, now)
	if err != nil {
		if err.Error() != wasHeld {
			p.host.log("warn", "claude-seat-pacer could not read the boosts file; it stays untouched, and boosts, ceilings and pauses are not saved until a configure reads it", map[string]any{"path": path, "error": err.Error()})
		}
		if wasHeld == "" {
			p.boosts.adopt(newBoostStore())
		}
		p.boosts.setRestored(err.Error(), "", false)
		return
	}
	switch {
	case aside != "" && wasHeld != "":
		p.host.log("warn", "claude-seat-pacer set an unreadable boosts file aside; its boosts, ceilings and pauses are gone, and the changes made since the plugin started are kept and saved", map[string]any{"aside": aside, "error": bad.Error()})
	case aside != "":
		p.host.log("warn", "claude-seat-pacer set an unreadable boosts file aside and starts with no boosts, ceilings or pauses", map[string]any{"aside": aside, "error": bad.Error()})
	}
	if aside != "" {
		aside = filepath.Base(aside)
	}
	next := newBoostStore()
	n, nb := next.replace(f.Boosts, f.Ended, f.Ceilings, f.Pauses, now)
	if n > 0 {
		p.host.log("warn", fmt.Sprintf("claude-seat-pacer dropped %d ceiling levels from the boosts file that name an unknown window or a level out of range", n), map[string]any{"dropped": n})
	}
	if nb > 0 {
		p.host.log("warn", fmt.Sprintf("claude-seat-pacer dropped %d boosts from the boosts file that name an unknown model family", nb), map[string]any{"dropped": nb})
	}
	if wasHeld != "" {
		next.overlay(p.boosts.snapshot(now))
	}
	p.boosts.adopt(next)
	p.boosts.setRestored("", aside, wasHeld != "")
	if wasHeld != "" {
		p.saveBoostsLocked(now)
	}
}
