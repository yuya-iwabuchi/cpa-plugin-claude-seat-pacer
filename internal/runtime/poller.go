package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/quota"
)

// Poll scheduling. The first poll waits for the host to finish wiring its auth
// manager, which is not guaranteed to have happened when plugin.register
// returns; a poll that cannot list credentials retries sooner than the
// configured interval.
const (
	startupGrace  = 2 * time.Second
	listRetryWait = 15 * time.Second
)

// fetchStagger spaces one credential's usage read from the next. The endpoint
// throttles the caller as well as single credentials: reads that land
// together earn a 429 for every seat, so a pool polled back to back throttles
// itself.
const fetchStagger = 400 * time.Millisecond

// hostDrainTimeout bounds the wait for host callbacks still parked in the host
// once the poll loop has stopped.
const hostDrainTimeout = 5 * time.Second

// resetSettle spaces a reset-driven poll from the window reset it follows: the
// provider publishes the fresh window a moment after the instant itself, so a
// read landing exactly on the reset still answers with the closing window's
// utilization.
const resetSettle = 4 * time.Second

// resetWakeFloor is the shortest wake a window reset can ask for. A provider
// that keeps reporting a reset a few seconds ahead would otherwise hold the
// loop at one poll per settle delay.
const resetWakeFloor = 30 * time.Second

// errNoGovernedCredential is the listing failure a poll records when the host
// names no credential this plugin governs.
const errNoGovernedCredential = "the host listed no credential this plugin governs"

// poller drives the periodic poll. It is stopped and joined at plugin.quiesce
// and plugin.shutdown; a management refresh runs the same poll inline on its
// own goroutine instead.
type poller struct {
	stop chan struct{}
	done chan struct{}
}

// startPoller starts the poll loop once; later calls are no-ops, which is what
// lets plugin.reconfigure share a handler with plugin.register.
func (p *Plugin) startPoller() {
	p.lifeMu.Lock()
	defer p.lifeMu.Unlock()
	if p.poller != nil {
		return
	}
	pl := &poller{stop: make(chan struct{}), done: make(chan struct{})}
	p.poller = pl
	// A new loop's first poll falls due at its start delay: a wake a previous
	// loop left, or a signal a forced read raised with no loop running, would
	// move it.
	p.mu.Lock()
	p.nextPollAt = time.Time{}
	p.mu.Unlock()
	select {
	case <-p.rearm:
	default:
	}
	go p.runPoller(pl)
}

// rearmPoller tells the poll loop that nextPollAt moved, so it sleeps until
// then instead of to the wake it last set. The signal never blocks and never
// takes a lock: SyncNow raises it holding pollMu, which a stopping loop may be
// waiting on.
func (p *Plugin) rearmPoller() {
	select {
	case p.rearm <- struct{}{}:
	default:
	}
}

// untilNextPoll is the wait to nextPollAt, zero once it has passed.
func (p *Plugin) untilNextPoll() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return max(p.nextPollAt.Sub(p.now()), 0)
}

// defaultHistoryFile is the history file's location when the config names
// none: under the host's own state directory, in a directory of the plugin's
// name. Empty when no home directory is known, which turns persistence off.
func defaultHistoryFile() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".cli-proxy-api", "plugins", "claude-seat-pacer", "history.json")
}

// loadHistory reads the history file once, ahead of the first poll, so the
// charts show the previous run's samples from the first status response and
// its readings are restored at the first listing. It
// runs under pollMu on the poll goroutine or a management request, never on
// the pick path.
//
// The load counts as done only once the file has actually been read or set
// aside, which is what saveHistory waits for: a run with persistence off, or
// one whose read failed, must not write the file it never took the previous
// samples from. Persistence turned on by a reload therefore still loads before
// it saves, and a read that failed is retried on the next poll.
//
// Two files end the attempt for good, each with one warning. One that does not
// parse has been moved aside, so the load is done and saves start a fresh
// file. One of a newer version belongs to a newer build, so this run neither
// reads nor writes it and keeps no history on disk.
func (p *Plugin) loadHistory(cfg model.Config) {
	if !cfg.Quota.PersistHistory || p.opts.HistoryFile == "" {
		return
	}
	p.mu.Lock()
	done := p.historyLoaded || p.historyRefused
	p.mu.Unlock()
	if done {
		return
	}
	// The load instant is the wall clock: an operator reading the directory
	// compares the aside file's name against it, and requests the host stamps
	// after the load are after it.
	err := p.quota.LoadHistory(p.opts.HistoryFile, time.Now())
	var corrupt *quota.CorruptHistoryError
	switch {
	case errors.Is(err, quota.ErrHistoryVersion):
		p.host.log("warn", "claude-seat-pacer leaves a newer history file alone and keeps no history on disk this run", map[string]any{"path": p.opts.HistoryFile})
		p.mu.Lock()
		p.historyRefused = true
		p.mu.Unlock()
		return
	case errors.As(err, &corrupt):
		p.host.log("warn", "claude-seat-pacer set an unreadable history file aside and starts a fresh one", map[string]any{"aside": corrupt.Aside, "error": corrupt.Err.Error()})
	case err != nil:
		p.host.log("warn", "claude-seat-pacer could not read the utilization history", map[string]any{"error": err.Error()})
		return
	}
	p.mu.Lock()
	p.historyLoaded = true
	p.historySaved = p.quota.HistoryVersion()
	p.mu.Unlock()
}

// saveHistory writes the history file when the store has changed since the
// last write. It runs after a poll and at stop, on the poll goroutine or the
// lifecycle call, never on the pick path.
func (p *Plugin) saveHistory(cfg model.Config) {
	if !cfg.Quota.PersistHistory || p.opts.HistoryFile == "" {
		return
	}
	version := p.quota.HistoryVersion()
	p.mu.Lock()
	unchanged := version == p.historySaved || !p.historyLoaded
	p.mu.Unlock()
	if unchanged {
		return
	}
	if err := p.quota.SaveHistory(p.opts.HistoryFile, p.now()); err != nil {
		p.host.log("warn", "claude-seat-pacer could not write the utilization history", map[string]any{"error": err.Error()})
		return
	}
	p.mu.Lock()
	p.historySaved = version
	p.mu.Unlock()
}

// stopPoller stops the poll loop and waits for it. It is idempotent, and a
// later plugin.register starts a fresh loop.
//
// The final save takes pollMu, the lock a poll's own save already runs under.
// Joining the loop goroutine does not cover a management refresh, which runs
// p.poll inline on the HTTP goroutine; under the lock the two saves run one
// after the other, so the file ends holding the newer store and historySaved
// names the version it holds.
func (p *Plugin) stopPoller() {
	p.lifeMu.Lock()
	defer p.lifeMu.Unlock()
	if p.poller == nil {
		return
	}
	close(p.poller.stop)
	<-p.poller.done
	p.poller = nil
	p.pollMu.Lock()
	defer p.pollMu.Unlock()
	p.saveHistory(p.config())
}

// Shutdown stops the poll loop, saves the bindings and retries a failed
// boosts save unless the build has been handed over, marks it handed over,
// stops the local API socket, and then drains the host calls they left
// outstanding. It is idempotent. Only the unload reaches it, and by then the
// host has waited for every in-flight plugin call to return
// (internal/pluginhost/client_guard.go:112-122), so nothing can start another
// callback beside it.
//
// An unloaded library can stay mapped until the process exits, so the stopped
// loop is what keeps a detached plugin from polling on. The drain keeps the
// unload safe for every host call that ends within it, against the hazard
// named on the host type.
//
// plugin.quiesce precedes a replacement rather than an unload, and runs while
// the host is still counting its own call, so it stops the loop and the
// socket, saves the bindings and retries a failed boosts save, but drains
// nothing.
func (p *Plugin) Shutdown() {
	p.stopPoller()
	p.mu.Lock()
	handedOver := p.handedOver
	p.handedOver = true
	p.mu.Unlock()
	if !handedOver {
		p.saveBindings()
		p.retryBoostSave()
	}
	p.stopLocalAPI()
	p.host.drain(hostDrainTimeout)
}

func (p *Plugin) runPoller(pl *poller) {
	defer close(pl.done)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-pl.stop
		cancel()
	}()

	timer := time.NewTimer(p.startDelay)
	defer timer.Stop()
	// The load takes pollMu, as a poll's own load does, so a management
	// refresh landing before the first poll cannot read the file beside it.
	p.guard("history load", func() {
		p.pollMu.Lock()
		defer p.pollMu.Unlock()
		p.loadHistory(p.config())
	})
	for {
		select {
		case <-pl.stop:
			return
		case <-p.rearm:
			timer.Reset(p.untilNextPoll())
			continue
		case <-timer.C:
		}
		timer.Reset(p.guardedPoll(ctx))
	}
}

// guardedPoll runs one poll under guard and returns the wait before the next,
// first bringing the local API socket in line with the config and writing a
// boosts table whose last save failed. A poll that panics costs itself only:
// the next one waits a regular interval, and nextPollAt names that wake so
// the page's countdown stays true.
func (p *Plugin) guardedPoll(ctx context.Context) time.Duration {
	p.guard("local API sync", p.syncLocalAPI)
	p.guard("boosts save", p.retryBoostSave)
	wait := p.config().Quota.PollInterval
	if p.guard("poll", func() { wait = p.pollAndSchedule(ctx) }) {
		p.mu.Lock()
		p.nextPollAt = p.now().Add(wait)
		p.mu.Unlock()
	}
	return wait
}

// guard runs fn and recovers a panic from it, logging what panicked. The poll
// loop runs its work through guard because it runs on its own goroutine, where
// a panic cannot reach Call's recover and recover() does not cross the C
// boundary: one escaping would terminate the host process.
func (p *Plugin) guard(what string, fn func()) (panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			p.host.spawn(func() {
				p.host.log("error", "claude-seat-pacer recovered from a panic", map[string]any{
					"in":    what,
					"panic": fmt.Sprintf("%v", r),
				})
			})
		}
	}()
	fn()
	return false
}

// pollAndSchedule runs one poll, drops the bindings idle past the affinity
// TTL, saves the bindings file when checkpointBindings finds it due, and
// records when the next poll falls due. The wake it returns is the
// one the loop takes, so nextPollAt names it and the status view's "next in"
// counts down to the poll that actually happens.
//
// The loop's timer fires only once nextPollAt has passed, and only SyncNow
// moves nextPollAt later, so a poll that finds it still ahead holding pollMu
// was overtaken by a forced read: that read was its sweep, and it reads
// nothing and sleeps to the wake SyncNow set. The read time is recorded under
// pollMu, so SyncNow's MinForcedPollGap check sees it as soon as the lock is
// free.
func (p *Plugin) pollAndSchedule(ctx context.Context) time.Duration {
	ctx, cancel := context.WithTimeout(ctx, pollBudget)
	defer cancel()
	p.pollMu.Lock()
	defer p.pollMu.Unlock()
	if wait := p.untilNextPoll(); wait > 0 {
		return wait
	}

	wait, _ := p.pollLocked(ctx)
	now := p.now()
	p.bindingStore().Sweep(now)
	p.checkpointBindings(now)
	wait = nextPollWait(p.quota.All(), now, wait)
	p.mu.Lock()
	p.polledAt = now
	p.nextPollAt = now.Add(wait)
	p.mu.Unlock()
	return wait
}

// nextPollWait is the delay before the next poll: interval, or the time to the
// earliest window reset still ahead of now plus resetSettle when that lands
// sooner. A seat's utilization drops to zero on the provider's side the moment
// one of its windows resets, and both the page and the scorer carry the
// pre-reset reading until a poll replaces it.
//
// Only a reset still in the future shortens a wake, which is what keeps the
// loop off a reset it has already served: the poll a reset drives leaves that
// instant in the past, and the wake after it is the plain interval. A
// shortened wait floors at resetWakeFloor, never past the interval, so a reset
// a hair ahead of now neither undercuts the settle the provider needs nor, if
// the provider keeps reporting one, spins the loop. Several seats resetting
// inside one settle window share the single poll at its end.
//
// MinForcedPollGap does not apply. It bounds what open status pages may ask of
// the usage endpoint, and this is the loop's own scheduled poll. A
// reset seconds after a regular poll does cost one extra read; window resets
// are few, and each instant shortens exactly one wake.
func nextPollWait(snaps []model.AuthSnapshot, now time.Time, interval time.Duration) time.Duration {
	var earliest time.Time
	for _, snap := range snaps {
		for _, w := range snap.Windows {
			if w.ResetsAt.IsZero() || !w.ResetsAt.After(now) {
				continue
			}
			if earliest.IsZero() || w.ResetsAt.Before(earliest) {
				earliest = w.ResetsAt
			}
		}
	}
	if earliest.IsZero() {
		return interval
	}
	return min(max(earliest.Sub(now)+resetSettle, resetWakeFloor), interval)
}

// refresh polls every governed credential now and reports the first failure:
// a credential listing that failed, a usage fetch that failed, or a context
// that expired part-way. It runs inline on the caller's goroutine, so a
// management request that triggers it sees the refreshed state in its own
// response.
func (p *Plugin) refresh(ctx context.Context) error {
	p.poll(ctx)
	p.mu.Lock()
	listErr, fetchErr := p.listErr, p.fetchErr
	p.mu.Unlock()
	switch {
	case listErr != "":
		return errPoll(listErr)
	case fetchErr != "":
		return errPoll(fetchErr)
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return nil
}

type errPoll string

func (e errPoll) Error() string { return string(e) }

// poll reads every governed OAuth credential's usage once and returns how long
// to wait before the next poll. Polls are serialized so a manual refresh
// cannot overlap the loop.
func (p *Plugin) poll(ctx context.Context) time.Duration {
	p.pollMu.Lock()
	defer p.pollMu.Unlock()
	wait, _ := p.pollLocked(ctx)
	return wait
}

// pollLocked is poll for a caller already holding pollMu, and also reports
// whether its context cut the sweep short. That is decided before the
// listing is published, so a deadline that lapses afterwards, during the
// history save, does not count.
func (p *Plugin) pollLocked(ctx context.Context) (wait time.Duration, cutShort bool) {
	cfg := p.config()
	if !cfg.Enabled {
		p.mu.Lock()
		p.listErr, p.fetchErr = "", ""
		p.holds = nil
		p.mu.Unlock()
		return cfg.Quota.PollInterval, false
	}
	p.loadHistory(cfg)
	defer p.saveHistory(cfg)
	p.warnSingleCandidate()

	entries, err := p.host.authList(ctx)
	if err != nil {
		p.mu.Lock()
		p.listErr = err.Error()
		p.mu.Unlock()
		p.host.log("warn", "claude-seat-pacer could not list credentials", map[string]any{"error": err.Error()})
		return listRetryWait, false
	}

	governed := make([]HostAuthFileEntry, 0, len(entries))
	for _, entry := range entries {
		if cfg.GovernsProvider(strings.ToLower(entry.Provider)) || cfg.GovernsProvider(strings.ToLower(entry.Type)) {
			governed = append(governed, entry)
		}
	}
	if len(governed) == 0 {
		// The host answers a listing it cannot serve with an empty set and no
		// error, whenever its auth manager is not wired yet or the auth dir
		// holds no file (internal/pluginhost/auth_callbacks.go:135-151). An
		// empty governed set is therefore an incomplete read: publishing it
		// would prune away every snapshot the plugin routes on.
		p.mu.Lock()
		p.listErr = errNoGovernedCredential
		p.mu.Unlock()
		p.host.log("warn", "claude-seat-pacer: "+errNoGovernedCredential, map[string]any{"listed": len(entries)})
		return listRetryWait, false
	}

	// A disabled credential is never read, so a reading restored for it would
	// stand unrefreshed for as long as the host lists it.
	listed := make(map[string]struct{}, len(governed))
	restorable := make(map[string]struct{}, len(governed))
	for _, entry := range governed {
		if id := authID(entry); id != "" {
			listed[id] = struct{}{}
			if !entry.Disabled {
				restorable[id] = struct{}{}
			}
		}
	}
	restored := p.quota.Restore(restorable)
	p.mu.Lock()
	if len(p.auths) == 0 {
		// The first listing names the restored rows while this poll reads.
		p.auths = governed
	}
	p.mu.Unlock()

	keep := make(map[string]struct{}, len(governed))
	read := make(map[string]bool, len(governed))
	fetchErr := ""
	fetched := 0
	throttled := false
	// lastLimited is the last read seat whose 429 may be the caller's
	// throttle, empty when the read before this one succeeded.
	lastLimited := ""
	now := p.now()
	client := quota.NewClient(hostDoer{h: p.host}, cfg.Quota.UsageURL, cfg.Quota.RequestTimeout)
	for _, entry := range governed {
		id := authID(entry)
		if entry.Disabled || entry.RuntimeOnly {
			// The host never offers a disabled credential, and a runtime-only
			// one has no file for host.auth.get to read.
			continue
		}
		if id == "" || entry.AuthIndex == "" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		// The host answers from its own store, so every seat's file is read
		// on every poll, whether its usage is read or not.
		auth, authErr := p.host.authGet(ctx, entry.AuthIndex)
		if authErr == nil {
			p.readLogin(id, hostRefusal(entry), auth.JSON)
		}
		// A restored reading that still describes its seat stands until the
		// next poll, and a throttle answers every seat the sweep has not
		// reached yet: each keeps the outcome it already had.
		if snap, ok := restored[id]; throttled || ok && standing(snap, now, cfg.Quota.PollInterval) {
			keep[id] = struct{}{}
			continue
		}
		if fetched > 0 && !p.wait(ctx, p.fetchStagger) {
			break
		}
		fetched++
		snap, err := p.fetchOne(ctx, client, id, entry, auth, authErr)
		if snap.AuthID == "" {
			// Not an OAuth credential: nothing to poll and nothing to route on.
			continue
		}
		keep[id] = struct{}{}
		p.quota.Put(snap)
		dead := p.tokenDead(id, entry, now)
		p.mu.Lock()
		var state pollState
		if err != nil {
			state.err = err.Error()
			state.category = string(quota.Category(err))
			if fetchErr == "" {
				fetchErr = err.Error()
			}
		} else {
			read[id] = true
		}
		// One seat's 429 can be its own, as a dead token's always is; two
		// live seats refused in a row are the endpoint throttling the caller.
		switch {
		case dead && err != nil:
		case quota.Category(err) != quota.CategoryRateLimited:
			lastLimited = ""
		case lastLimited != "":
			throttled, state.throttled = true, true
			prev := p.polls[lastLimited]
			prev.throttled = true
			p.polls[lastLimited] = prev
		default:
			lastLimited = id
		}
		p.polls[id] = state
		p.mu.Unlock()
	}
	if ctx.Err() != nil {
		// The credential list was read only in part. Publishing it would drop
		// rows the plugin is still routing on, so the previous poll's view
		// stands. The listing itself succeeded, and a fetch this same deadline
		// aborted says nothing about the endpoint, so refresh reports the
		// cut-short context; the per-credential outcomes the poll did record
		// stand in the status view.
		p.mu.Lock()
		p.listErr, p.fetchErr = "", ""
		p.mu.Unlock()
		return cfg.Quota.PollInterval, true
	}
	// Snapshots follow the host's listing rather than the fetch set: a
	// credential that is disabled, runtime-only or carries no access token is
	// never fetched, and a runtime-only one is served header readings through
	// Store.MergeHeaders. Pruning against the fetch set would discard every
	// such credential's recorded history on each poll.
	p.quota.Prune(listed)
	// A boost on a credential the host stopped listing has no seat on the
	// page to clear it from, so it goes once two listings in a row leave the
	// credential out, as its history does.
	p.pruneBoosts(listed, p.now())
	p.endBoostsAtResets(p.now())

	p.mu.Lock()
	p.listErr = ""
	p.fetchErr = fetchErr
	p.auths = governed
	for id := range p.polls {
		if _, ok := keep[id]; !ok {
			delete(p.polls, id)
		}
	}
	for id := range p.logins {
		if _, ok := listed[id]; !ok {
			delete(p.logins, id)
		}
	}
	// Cache counters follow the host's listing rather than the fetch set, so a
	// credential the plugin serves but does not poll keeps its status row.
	for id := range p.cache {
		if _, ok := listed[id]; !ok {
			delete(p.cache, id)
		}
	}
	p.mu.Unlock()
	p.reportLogins(governed)
	p.releaseHolds(ctx, governed, read)
	return cfg.Quota.PollInterval, false
}

// standing reports whether a restored reading still describes its seat: taken
// less than interval before now, with no window reset in between.
func standing(snap model.AuthSnapshot, now time.Time, interval time.Duration) bool {
	if now.Sub(snap.ObservedAt) >= interval {
		return false
	}
	for _, w := range snap.Windows {
		if w.ResetsAt.After(snap.ObservedAt) && !w.ResetsAt.After(now) {
			return false
		}
	}
	return true
}

// tokenDead reports whether a seat's access token, as its file last read,
// can serve nothing: it has run out, or the host lists its refresh token
// revoked since the login the plugin last saw. The usage endpoint answers
// such a token with 401 and then mostly 429.
func (p *Plugin) tokenDead(id string, entry HostAuthFileEntry, now time.Time) bool {
	p.mu.Lock()
	track, ok := p.logins[id]
	p.mu.Unlock()
	if !ok {
		return false
	}
	return !track.expires.After(now) || hostRefusal(entry) == refusalRevoked && !track.newDevice
}

// wait pauses for d and reports whether it elapsed. A cancelled context ends
// the pause at once, so a stop or a cut-short poll is never held for it.
func (p *Plugin) wait(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// warnSingleCandidate logs once per provider that spreading cannot work: the
// host offers only the highest priority tier it can use, so a seat alone on
// that tier is the single candidate. A provider that starts offering more
// again is logged afresh the next time it collapses.
// The pick that observes the condition only records it, because a host call on
// the pick path has no timeout and would park the request's goroutine for
// good.
func (p *Plugin) warnSingleCandidate() {
	p.mu.Lock()
	pending := make([]string, 0, len(p.singleCandidates))
	for provider, count := range p.singleCandidates {
		switch {
		case count != 1:
			delete(p.singleLogged, provider)
		case !p.singleLogged[provider]:
			p.singleLogged[provider] = true
			pending = append(pending, provider)
		}
	}
	p.mu.Unlock()

	sort.Strings(pending)
	for _, provider := range pending {
		p.host.log("warn", "claude-seat-pacer: a single candidate was offered; spreading cannot work", map[string]any{
			"provider": provider,
			"hint":     "give the seats you want paced together the same priority",
		})
	}
}

// readLogin folds one credential file's login, and the host's refusal of its
// refresh token, into the seat's track: its access token's end, its last
// renewal, its organization and a digest of its device id. Nothing else in
// the file is decoded, and the file is never logged.
func (p *Plugin) readLogin(id string, r refusal, file json.RawMessage) {
	f, ok := parseLoginFile(file)
	if !ok {
		return
	}
	saved, savedDevice, hasSaved := p.quota.LoggedIn(id)
	p.mu.Lock()
	var last *loginTrack
	if prev, had := p.logins[id]; had {
		last = &prev
	}
	next, kept, ok := observeLogin(last, f, r, p.now())
	if ok {
		// A saved instant, loaded before this reading or after it, dates the
		// current login unless its device digest names another login.
		sameLogin := savedDevice == "" || next.device == "" || savedDevice == next.device
		if next.loggedInAt.IsZero() && hasSaved && sameLogin && !saved.After(next.lastRefresh) {
			next.loggedInAt = saved
		}
		p.logins[id] = next
	}
	p.mu.Unlock()
	if ok && !next.loggedInAt.IsZero() {
		p.quota.SetLoggedIn(id, next.loggedInAt, next.device)
	}
	if kept {
		p.host.log("warn", "claude-seat-pacer: a seat renewed a refresh token the host had refused, keeping its device id; the plugin sees a login only by a new one", map[string]any{
			"auth_id": id,
			"hint":    "report this to the plugin's issue tracker with the host's version",
		})
	}
}

// loginNews is the host log's line for each login state a seat enters.
var loginNews = map[string]struct{ level, msg string }{
	model.LoginOK:      {"info", "claude-seat-pacer: a seat's login renews again"},
	model.LoginAgeing:  {"info", "claude-seat-pacer: a seat's login is expected to end within days; log in again to its team"},
	model.LoginFailing: {"warn", "claude-seat-pacer: a seat's login renewal is failing; it stops serving when its access token runs out unless someone logs in again to its team"},
	model.LoginStalled: {"info", "claude-seat-pacer: a seat's login renewal is overdue while no usage read reaches Anthropic; the host looks cut off, not logged out"},
	model.LoginExpired: {"warn", "claude-seat-pacer: a seat's login has expired; it serves nothing until someone logs in again to its team"},
}

// reportLogins writes a host log line for each listed seat whose login state
// changed since the last line, and one for each login the plugin saw made. A
// seat first seen renewing normally gets no line.
func (p *Plugin) reportLogins(governed []HostAuthFileEntry) {
	type line struct {
		news   string
		fields map[string]any
	}
	var lines []line
	p.mu.Lock()
	logins := seatLogins(governed, p.logins, p.polls, p.now())
	for _, entry := range governed {
		id := authID(entry)
		l, ok := logins[id]
		if !ok {
			continue
		}
		track := p.logins[id]
		fields := map[string]any{"auth_id": id, "team": l.Team}
		if l.AccessExpiresAt != nil {
			fields["access_expires_at"] = l.AccessExpiresAt.UTC().Format(time.RFC3339)
		}
		made := track.reported != "" && track.loggedInAt.After(track.reportedLogin)
		if made {
			lines = append(lines, line{"made", map[string]any{"auth_id": id, "team": l.Team, "logged_in_at": track.loggedInAt.UTC().Format(time.RFC3339)}})
		}
		track.reportedLogin = track.loggedInAt
		// A seat entering ok gets a line only when it had stopped renewing and
		// no login seen made already says so.
		stopped := track.reported == model.LoginFailing || track.reported == model.LoginStalled || track.reported == model.LoginExpired
		if l.State != track.reported && (l.State != model.LoginOK || stopped && !made) {
			lines = append(lines, line{l.State, fields})
		}
		track.reported = l.State
		p.logins[id] = track
	}
	p.mu.Unlock()
	for _, ln := range lines {
		if ln.news == "made" {
			p.host.log("info", "claude-seat-pacer saw a seat logged in again", ln.fields)
			continue
		}
		news := loginNews[ln.news]
		p.host.log(news.level, news.msg, ln.fields)
	}
}

// fetchOne fetches one credential's usage with the access token in auth, its
// file as host.auth.get returned it, or records err, the read's failure. The
// credential JSON carries refresh tokens as well; only access_token is
// decoded, and neither the payload nor the token is ever logged. A credential
// without an access token is not OAuth and yields a zero snapshot.
func (p *Plugin) fetchOne(ctx context.Context, client *quota.Client, id string, entry HostAuthFileEntry, auth HostAuthGetResponse, err error) (model.AuthSnapshot, error) {
	label := authLabel(entry)
	if err != nil {
		return model.AuthSnapshot{
			AuthID:      id,
			AuthIndex:   entry.AuthIndex,
			Label:       label,
			ObservedAt:  p.now(),
			Source:      model.SourceUsageEndpoint,
			Err:         "credential unavailable from host",
			ErrCategory: string(quota.CategoryTransport),
		}, err
	}
	var token struct {
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(auth.JSON, &token) != nil || token.AccessToken == "" {
		return model.AuthSnapshot{}, nil
	}
	snap, err := client.Fetch(ctx, id, entry.AuthIndex, token.AccessToken)
	snap.Label = label
	// Staleness is judged against the plugin's clock, so the observation is
	// stamped with it rather than with the client's.
	snap.ObservedAt = p.now()
	if err != nil {
		p.host.log("warn", "claude-seat-pacer usage fetch failed", map[string]any{
			"auth_id":  id,
			"category": string(quota.Category(err)),
			"error":    err.Error(),
		})
	}
	return snap, err
}

// authID is the identifier that matches SchedulerAuthCandidate.ID and
// UsageRecord.AuthID. The host's disk fallback listing carries no id, only a
// file name, which is the same value for file-backed credentials.
func authID(entry HostAuthFileEntry) string {
	if entry.ID != "" {
		return entry.ID
	}
	return entry.Name
}

// authLabel is the operator-facing name for a credential: the credential's
// note, else the host label, else the account email, else the file name. The
// note is the one of these an operator writes, from the Management Center's
// auth-file card or the file's note key; the host fills the label from the
// account email, so a seat with no note is named by its address. None of
// these is a secret.
func authLabel(entry HostAuthFileEntry) string {
	switch {
	case strings.TrimSpace(entry.Note) != "":
		return strings.TrimSpace(entry.Note)
	case entry.Label != "":
		return entry.Label
	case entry.Email != "":
		return entry.Email
	default:
		return entry.Name
	}
}
