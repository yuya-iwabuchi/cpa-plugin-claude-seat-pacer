package runtime

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/pace"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/session"
)

// pickEnvelope answers scheduler.pick. It never returns an error: an error
// envelope hard-fails the request with no fallback to another scheduler plugin
// or the host's selector (sdk/cliproxy/auth/conductor_selection.go:807), so
// even an undecodable payload declines.
func (p *Plugin) pickEnvelope(payload []byte) ([]byte, error) {
	var req SchedulerPickRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return okEnvelope(SchedulerPickResponse{Handled: false})
	}
	return okEnvelope(p.pick(req))
}

// pickInput is the request after provider resolution and candidate filtering.
type pickInput struct {
	req      SchedulerPickRequest
	cfg      model.Config
	now      time.Time
	provider string
	// candidates are the governed provider's candidates on the serving tier,
	// and those on a higher one, each of which the operator holds.
	candidates []string
	identity   session.Identity
	// retryOf names the credential that already failed this request, present
	// only on a retry pick.
	retryOf string
	// pinned marks a request the caller locked to one credential. It routes
	// there without binding the conversation, which keeps its own home.
	pinned bool
	snaps  map[string]model.AuthSnapshot
	scores []model.Score
	// ceilings is the operator's ceilings by credential id, read once per
	// pick.
	ceilings map[string]model.Ceiling
	// paused is the operator's live pauses by credential id, read once per
	// pick.
	paused map[string]model.Pause
}

func (in pickInput) isCandidate(authID string) bool {
	for _, id := range in.candidates {
		if id == authID {
			return true
		}
	}
	return false
}

func (in pickInput) scoreOf(authID string) model.Score {
	for _, s := range in.scores {
		if s.AuthID == authID {
			return s
		}
	}
	return model.Score{AuthID: authID, Reason: model.ReasonNotCandidate}
}

// hasAlternativeHome reports whether some candidate other than authID is
// worth moving to: one the pace curve rates eligible, or one whose state
// leaves open that it can serve. A held candidate is never one.
//
// Only a reading that says the provider will not serve rules a candidate out —
// a refusal, or a window it reports as full — because moving to either buys
// nothing and spends a cross-organization cache miss on the way. Every other
// ineligibility leaves open that the candidate can serve: a reading too old to
// trust, one too broken to grade, or none at all says nothing about the
// credential, and staying on a refused binding is a certain failure. Reading
// the score rather than the snapshot is what keeps that distinction, since the
// snapshot map carries readings past MaxStaleness that scoring has already
// discarded.
func (in pickInput) hasAlternativeHome(authID string) bool {
	for _, id := range in.candidates {
		if id != authID && !in.refused(id) && !in.held(id) {
			return true
		}
	}
	return false
}

// refused reports whether a candidate's score says the provider will not serve
// it: a refusal, or a window it reports as full.
func (in pickInput) refused(authID string) bool {
	reason := in.scoreOf(authID).Reason
	return reason == model.ReasonRejected || reason == model.ReasonSpent
}

// held reports whether the operator holds a candidate off this pick: it is
// paused, or at its ceiling.
func (in pickInput) held(authID string) bool {
	_, paused := in.paused[authID]
	return paused || in.capped(authID)
}

// capped reports whether a candidate's latest reading, however old, shows a
// window bearing on the requested model at or above the level its ceiling
// sets on that window. A reading too old to score still holds a credential
// at its ceiling: the operator's limit stands until a reading shows the
// window below it or the window's reset passes.
func (in pickInput) capped(authID string) bool {
	c, ok := in.ceilings[authID]
	if !ok {
		return false
	}
	snap, ok := in.snaps[authID]
	return ok && c.Reached(snap.Windows, model.FamilyOf(in.req.Model), in.now)
}

// servingTier is the highest priority among offered holding a candidate the
// operator leaves free, with the governed provider's candidates down to it.
// Those above it are held, so nothing but a held seat stands between a request
// and the serving tier. Another provider's candidate counts as free, since a
// decline leaves the host to choose by priority. With every candidate held, all
// of them are listed and the tier is math.MinInt.
func (in pickInput) servingTier(offered []SchedulerAuthCandidate) (int, []string) {
	serving := math.MinInt
	for _, c := range offered {
		if !in.governs(c) || !in.held(c.ID) {
			serving = max(serving, c.Priority)
		}
	}
	var out []string
	for _, c := range offered {
		if in.governs(c) && c.Priority >= serving {
			out = append(out, c.ID)
		}
	}
	return serving, out
}

// governs reports whether a candidate belongs to the provider this pick is
// for.
func (in pickInput) governs(c SchedulerAuthCandidate) bool {
	return strings.EqualFold(c.Provider, in.provider)
}

// heldCandidates lists the held candidates, in the order the host offered
// them; nil when there are none.
func (in pickInput) heldCandidates() []string {
	var out []string
	for _, id := range in.candidates {
		if in.held(id) {
			out = append(out, id)
		}
	}
	return out
}

// heldBeyond lists, by id, the seats outside this pick's candidates that are
// paused, or whose latest reading, however old, stands at their ceiling for
// the requested model. A pinned request is offered its one credential alone,
// so it names none.
func (p *Plugin) heldBeyond(in pickInput) []string {
	if in.pinned || len(in.ceilings) == 0 && len(in.paused) == 0 {
		return nil
	}
	offered := make(map[string]bool, len(in.candidates)+1)
	for _, id := range in.candidates {
		offered[id] = true
	}
	offered[in.retryOf] = true
	ids := make(map[string]struct{}, len(in.ceilings)+len(in.paused))
	for id := range in.ceilings {
		ids[id] = struct{}{}
	}
	for id := range in.paused {
		ids[id] = struct{}{}
	}
	var out []string
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if offered[id] {
			continue
		}
		if _, ok := in.paused[id]; ok {
			out = append(out, id)
			continue
		}
		if in.capped(id) {
			out = append(out, id)
		}
	}
	return out
}

// heldNote names how many seats the pick passed over paused and how many at
// their ceiling; empty when none.
func (in pickInput) heldNote(held []string) string {
	paused := 0
	for _, id := range held {
		if _, ok := in.paused[id]; ok {
			paused++
		}
	}
	note := ""
	switch paused {
	case 0:
	case 1:
		note = "1 paused seat excluded"
	default:
		note = fmt.Sprintf("%d paused seats excluded", paused)
	}
	switch capped := len(held) - paused; capped {
	case 0:
	case 1:
		note = joinNotes(note, "1 seat at its ceiling excluded")
	default:
		note = joinNotes(note, fmt.Sprintf("%d seats at their ceiling excluded", capped))
	}
	return note
}

// pick is the routing decision. It performs in-memory reads only: the host
// gives it no timeout, so any blocking call here would park a goroutine for
// good and hold off the host's unload, which waits for every call in flight.
//
// Rules, in order:
//
//  1. Decline (Handled false) when the plugin is disabled, no governed
//     provider is on the route, the model is not governed, no candidate
//     remains, or there is neither a session key nor a usable snapshot.
//  2. The candidates narrow to the serving tier: the highest priority with a
//     seat neither paused nor at its ceiling. A lower tier takes nothing
//     while that one has a candidate, so a conversation bound below it moves
//     up.
//  3. With a session key and affinity on: the session's own binding is
//     honoured when its credential is a candidate, is neither paused nor at
//     its ceiling, and its snapshot shows no window the provider already
//     rejected for this model. A binding that fails any of these fails over
//     to the cold pick, except that a rejected binding stands when no other
//     candidate the operator leaves free can take the model. A subagent with
//     no live binding of its own inherits its parent's credential under
//     those same three conditions, unless that credential is over its 5-hour
//     line and some candidate is eligible: then the cold pick places it.
//  4. Cold pick: pace.Rank over the candidates with stale snapshots and
//     paused seats and seats at their ceiling marked ineligible; the pace
//     winner takes the session. When nothing is eligible but a session key
//     exists, the candidate neither paused nor at its ceiling with the
//     fewest live bindings takes it, preferring one the provider has neither
//     refused nor reported full and breaking ties on the lowest id, so the
//     conversation still gets one stable home. When every candidate is
//     paused or at its ceiling, the pick declines.
//
// A paused seat, or one at its ceiling, is never chosen. Every decline made
// once the candidates are known names those candidates in
// ExcludeCandidates, so a host that reads the field (8.0.71+) passes over them
// rather than choosing one itself.
//
// A request pinned to one credential is routed by the same rules but binds
// nothing, so the conversation's own binding outlives it.
func (p *Plugin) pick(req SchedulerPickRequest) SchedulerPickResponse {
	cfg := p.config()
	now := p.now()
	in := pickInput{req: req, cfg: cfg, now: now, identity: readBridge(req.Options.Headers)}
	in.retryOf = metadataString(req.Options.Metadata, MetadataSelectedAuthID)
	in.pinned = strings.TrimSpace(metadataString(req.Options.Metadata, MetadataPinnedAuthID)) != ""

	decline := func(note string) SchedulerPickResponse {
		return p.declineWithScores(in, note)
	}

	if !cfg.Enabled {
		return decline("plugin disabled")
	}
	in.provider = governedProvider(cfg, req)
	if in.provider == "" {
		return decline("no governed provider on this route")
	}
	if !cfg.GovernsModel(req.Model) {
		return decline("model not governed")
	}
	offered := make([]SchedulerAuthCandidate, 0, len(req.Candidates))
	for _, c := range req.Candidates {
		if c.ID != "" && c.ID != in.retryOf {
			offered = append(offered, c)
		}
	}
	if !slices.ContainsFunc(offered, in.governs) {
		return decline("no candidates for " + in.provider)
	}
	in.snaps = make(map[string]model.AuthSnapshot, len(offered))
	in.paused, in.ceilings = p.boosts.holdTables(now, func(ceilings map[string]model.Ceiling) {
		read := func(id string) {
			if snap, ok := p.quota.Get(id); ok {
				in.snaps[id] = snap
			}
		}
		for _, c := range offered {
			if in.governs(c) {
				read(c.ID)
			}
		}
		// heldBeyond holds the seats outside the offer to their ceilings.
		for id := range ceilings {
			if _, ok := in.snaps[id]; !ok {
				read(id)
			}
		}
	})
	var serving int
	serving, in.candidates = in.servingTier(offered)
	if serving != math.MinInt && !slices.ContainsFunc(in.candidates, func(id string) bool { return !in.held(id) }) {
		return decline("the host's top priority tier with a free credential belongs to another provider")
	}
	usable := slices.ContainsFunc(in.candidates, func(id string) bool {
		snap, ok := in.snaps[id]
		return ok && !snap.Stale(now, cfg.Quota.MaxStaleness)
	})
	if in.identity.Key == "" && !usable {
		return decline("no session key and no usable quota reading")
	}
	in.scores = pace.RankWithStaleness(cfg, in.snaps, in.candidates, req.Model, now)
	pace.ApplyPauses(in.scores, func(id string) bool {
		_, ok := in.paused[id]
		return ok
	})
	pace.ApplyCeilings(in.scores, in.snaps, req.Model, now, func(id string) (model.Ceiling, bool) {
		c, ok := in.ceilings[id]
		return c, ok
	})
	pace.ApplyBoosts(in.scores, p.boosts.boosted(now, model.FamilyOf(req.Model)))

	if cfg.Affinity.Enabled && in.identity.Key != "" {
		if resp, ok := p.pickByAffinity(in); ok {
			return resp
		}
	}
	return p.pickCold(in, "", "")
}

// pickByAffinity applies rule 3. It reports false when no binding decides the
// pick and the caller must fall through to a cold pick.
func (p *Plugin) pickByAffinity(in pickInput) (SchedulerPickResponse, bool) {
	bindings := p.bindingStore()
	id := in.identity
	bound, ok := bindings.Lookup(in.provider, in.req.Model, id.Key, in.now)
	if !ok {
		return p.pickByParent(in)
	}
	// A parent sits idle while its subagents work, and its prompt cache can
	// outlive the binding's idle TTL, so a subagent's request keeps the
	// parent's binding alive as well as its own.
	if in.cfg.Affinity.Subagents && id.Subagent && id.ParentKey != "" {
		bindings.Lookup(in.provider, in.req.Model, id.ParentKey, in.now)
	}
	if !in.isCandidate(bound.AuthID) {
		note := "the host didn't offer its seat"
		switch {
		case bound.AuthID == in.retryOf:
			note = "its seat failed this request"
		case slices.ContainsFunc(in.req.Candidates, func(c SchedulerAuthCandidate) bool { return c.ID == bound.AuthID }):
			note = "a higher priority tier is serving again"
		}
		return p.pickCold(in, bound.AuthID, note), true
	}
	// An operator's pause or ceiling holds whatever the move costs: the
	// binding moves, or the pick declines when no seat it leaves free is
	// offered.
	if _, ok := in.paused[bound.AuthID]; ok {
		return p.pickCold(in, bound.AuthID, "its seat is paused"), true
	}
	if in.capped(bound.AuthID) {
		return p.pickCold(in, bound.AuthID, "its seat is at the ceiling you set for it"), true
	}

	// A window the provider has already rejected for this model makes the
	// binding no home at all, whether or not another candidate outscores it: a
	// host allowed one pick per request has no retry to recover on. With no
	// other candidate able to take the model the move buys nothing and costs a
	// cross-org cache miss, and the fewest-conversations fallback alternates
	// seats request by request, so the binding stands until somewhere better
	// exists.
	if blockedFor(in.snaps[bound.AuthID], in.req.Model) {
		if !in.hasAlternativeHome(bound.AuthID) {
			note := "refused, but no other seat on its priority tier can take this model"
			if len(in.candidates) == 1 {
				note = "refused, but the host offered no other seat on its priority tier"
			}
			return p.decide(in, model.Decision{
				ChosenAuthID: bound.AuthID,
				Kind:         model.DecisionAffinityHit,
				Note:         note,
				Scores:       in.scores,
			}), true
		}
		return p.pickCold(in, bound.AuthID, "Anthropic refused this model on its seat"), true
	}
	// A binding on a credential the provider reports as full is kept on
	// purpose: moving a live conversation is a certain cross-organization
	// cache miss, while the window may reset before the conversation's next
	// request. The note is what tells an operator the seat was chosen knowing
	// that, rather than in ignorance of it; an ordinary hit carries none, so
	// the status view only marks the deliberate case.
	note := ""
	if score := in.scoreOf(bound.AuthID); !score.Eligible && score.Reason == model.ReasonSpent {
		note = "kept on a full seat because moving would lose its prompt cache"
	}
	return p.decide(in, model.Decision{
		ChosenAuthID: bound.AuthID,
		Kind:         model.DecisionAffinityHit,
		Note:         note,
	}), true
}

// pickByParent places a subagent that holds no live binding of its own on its
// parent's credential. A child's own binding outranks its parent's: the seat
// holding a child's cache is the one it last ran on, which differs from the
// parent's once either has moved. It reports false when the parent decides
// nothing, as when its seat is below the serving tier.
func (p *Plugin) pickByParent(in pickInput) (SchedulerPickResponse, bool) {
	id := in.identity
	if !in.cfg.Affinity.Subagents || !id.Subagent || id.ParentKey == "" {
		return SchedulerPickResponse{}, false
	}
	bindings := p.bindingStore()
	parent, ok := bindings.Lookup(in.provider, in.req.Model, id.ParentKey, in.now)
	// A credential the provider has already rejected, or one the operator
	// holds, is no better a home for the child than for the parent.
	if !ok || !in.isCandidate(parent.AuthID) || blockedFor(in.snaps[parent.AuthID], in.req.Model) || in.held(parent.AuthID) {
		return SchedulerPickResponse{}, false
	}
	if over := pace.OverSessionLine(in.scoreOf(parent.AuthID)); over > 0 {
		if _, ok := pace.Best(in.scores); ok {
			return p.pickCold(in, "", fmt.Sprintf("ranked like a new conversation: its parent's seat (%s) was %.1f points over its 5h line", parent.AuthID, 100*over)), true
		}
	}
	if !in.pinned {
		bindings.Bind(in.provider, in.req.Model, id.Key, parent.AuthID, in.now)
	}
	return p.decide(in, model.Decision{
		ChosenAuthID: parent.AuthID,
		Kind:         model.DecisionAffinityHit,
		Note:         "follows the parent session",
	}), true
}

// boostNote is the decision note for a pick the boost on authID won: "boosted
// seat", and for a boost on one family "boosted seat for" that family.
func (p *Plugin) boostNote(authID string, now time.Time) string {
	if b, ok := p.boosts.active(authID, now); ok && b.Family != "" {
		return "boosted seat for " + b.Family
	}
	return "boosted seat"
}

// pickCold applies rule 4. previous names the credential a binding is moving
// away from, which turns the decision into a failover unless the request is
// pinned and so moves no binding.
func (p *Plugin) pickCold(in pickInput, previous, note string) SchedulerPickResponse {
	chosen := ""
	if best, ok := pace.Best(in.scores); ok {
		chosen = best.AuthID
		if best.Boosted {
			note = joinNotes(note, p.boostNote(best.AuthID, in.now))
		}
	} else {
		if len(in.heldCandidates()) == len(in.candidates) {
			return p.declineWithScores(in, joinNotes(note, "every seat the host offered is paused or at its ceiling"))
		}
		if in.identity.Key == "" {
			return p.declineWithScores(in, joinNotes(note, "no seat it could pick was free, and without a conversation id the plugin picks none"))
		}
		chosen = in.leastBound(p.bindingStore().CountByAuth(in.now))
		note = joinNotes(note, "no seat it could pick was free, so the plugin chose the likeliest to serve")
	}
	note = joinNotes(note, in.heldNote(in.heldCandidates()))

	d := model.Decision{ChosenAuthID: chosen, Kind: model.DecisionColdPick, Note: note, Scores: in.scores}
	if previous != "" && !in.pinned {
		d.Kind = model.DecisionFailover
		d.PreviousAuthID = previous
	}
	switch {
	case in.identity.Key == "":
		d.Note = joinNotes(d.Note, "no session key; not bound")
	case in.pinned:
		d.Note = joinNotes(d.Note, "pinned request; binding left alone")
	case in.cfg.Affinity.Enabled:
		p.bindingStore().Bind(in.provider, in.req.Model, in.identity.Key, chosen, in.now)
	}
	return p.decide(in, d)
}

// declineWithScores records a decline with whatever scores the pick has
// reached and answers the host with the held seats excluded: the candidates,
// then every other held seat, such as one on a lower priority tier, which the
// host goes on to offer its own selector once this plugin declines.
func (p *Plugin) declineWithScores(in pickInput, note string) SchedulerPickResponse {
	held := append(in.heldCandidates(), p.heldBeyond(in)...)
	p.record(model.Decision{
		At:         in.now,
		SessionKey: in.identity.Key,
		Model:      in.req.Model,
		Provider:   in.provider,
		Kind:       model.DecisionDeclined,
		Note:       joinNotes(note, in.heldNote(held)),
		Scores:     in.scores,
		Subagent:   in.identity.Subagent,
	})
	return SchedulerPickResponse{Handled: false, ExcludeCandidates: held}
}

// decide fills the request-derived fields of a decision, records it and
// answers the host with the chosen credential.
func (p *Plugin) decide(in pickInput, d model.Decision) SchedulerPickResponse {
	d.At = in.now
	d.SessionKey = in.identity.Key
	d.Model = in.req.Model
	d.Provider = in.provider
	d.Subagent = in.identity.Subagent
	if in.retryOf != "" {
		d.Note = joinNotes(d.Note, "retry after "+in.retryOf)
	}
	p.record(d)
	return SchedulerPickResponse{Handled: true, AuthID: d.ChosenAuthID}
}

// governedProvider resolves the provider this pick is for: the primary
// provider when the plugin governs it, else the first governed entry of the
// route's provider list, else the first governed candidate. An inbound
// /v1/messages is a mixed route with an empty primary provider, so the list
// is the usual source.
func governedProvider(cfg model.Config, req SchedulerPickRequest) string {
	if req.Provider != "" && cfg.GovernsProvider(strings.ToLower(req.Provider)) {
		return strings.ToLower(req.Provider)
	}
	for _, provider := range req.Providers {
		if cfg.GovernsProvider(strings.ToLower(provider)) {
			return strings.ToLower(provider)
		}
	}
	for _, c := range req.Candidates {
		if cfg.GovernsProvider(strings.ToLower(c.Provider)) {
			return strings.ToLower(c.Provider)
		}
	}
	return ""
}

// blockedFor reports whether the provider has already refused a window that
// bears on the requested model.
func blockedFor(snap model.AuthSnapshot, modelID string) bool {
	family := model.FamilyOf(modelID)
	for _, w := range snap.Windows {
		if w.Blocking() && w.BearsOn(family) {
			return true
		}
	}
	return false
}

// leastBound picks the fallback home when no candidate is eligible, among the
// candidates the operator does not hold; empty when there are none. A candidate
// whose state leaves open that it can serve goes before one the provider
// refused or reports as full, as in hasAlternativeHome; then the fewest live
// bindings; then the lowest id, so repeated calls on the same state agree.
func (in pickInput) leastBound(counts map[string]int) string {
	ids := make([]string, 0, len(in.candidates))
	for _, id := range in.candidates {
		if !in.held(id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	sort.Strings(ids)
	chosen := ids[0]
	for _, id := range ids[1:] {
		if r, rc := in.refused(id), in.refused(chosen); r != rc {
			if !r {
				chosen = id
			}
			continue
		}
		if counts[id] < counts[chosen] {
			chosen = id
		}
	}
	return chosen
}

func joinNotes(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "; " + b
	}
}
