package runtime

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/quota"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/session"
)

// Options configures a Plugin. Name, Version, Author and Repository are the
// registration metadata the host refuses to load without.
type Options struct {
	Name         string
	Version      string
	Author       string
	Repository   string
	ConfigFields []ConfigField

	// Host performs host callbacks. Nil leaves every callback failing, which
	// is what a test that must not reach a host supplies.
	Host HostFunc
	// NewBindingStore builds the affinity table. Nil selects session.NewStore;
	// tests supply a fake.
	NewBindingStore NewBindingStore
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// HistoryFile is where the utilization history is kept between runs when
	// quota.persist-history is on. Empty selects the default beside the
	// host's plugin directory. Its directory also holds the bindings file.
	HistoryFile string
	// APISocket is where web.socket binds the local API socket. Empty selects
	// api.sock beside the history file.
	APISocket string
}

// Plugin owns every piece of runtime state and answers every host method.
//
// Concurrency: the host calls scheduler.pick, request.intercept_before and
// usage.handle concurrently with each other and with lifecycle methods and
// management requests. Config is an atomic pointer swapped whole; the quota
// store, binding store, boost store and decision log lock internally;
// everything else mutable sits behind mu, held only for field access and
// never across a host callback.
type Plugin struct {
	opts Options
	host host
	now  func() time.Time

	cfg       atomic.Pointer[model.Config]
	quota     *quota.Store
	decisions *decisionLog
	boosts    *boostStore
	resource  atomic.Pointer[resourceHandler]

	// handle dispatches one method; tests replace it to exercise the guard.
	handle func(method string, payload []byte) ([]byte, error)
	// seatSpans is quota.Store.Spans for the poll's cooldown checks; tests
	// replace it to count the exports.
	seatSpans func(authID string, now time.Time) []model.WindowHistory

	mu          sync.Mutex
	bindings    BindingStore
	bindingsTTL time.Duration
	bindingsMax int
	startedAt   time.Time
	hostSchema  uint32
	lastModel   string
	cache       map[string]model.CacheStats
	spend       map[string]spendLedger
	spendFrom   time.Time
	auths       []HostAuthFileEntry
	polls       map[string]pollState
	// handedOver marks a build whose shutdown must not save its bindings: one
	// the host has quiesced for a replacement, or one already shut down. The
	// host shuts a replaced build down after the build that replaced it, and
	// a host that loads a library again reuses its memory, so such a save
	// would overwrite the live table with a stale one. A configure clears it.
	handedOver bool
	// bindingsGen numbers each binding table newBindingsLocked builds, from
	// 1. bindingsSavedGen is the table the bindings file last took from this
	// build, bindingsSavedChanges its Changes reading that write serialized,
	// and bindingsSavedAt when the last restore or periodic save ran, whether
	// or not its write succeeded.
	bindingsGen          uint64
	bindingsSavedGen     uint64
	bindingsSavedChanges uint64
	bindingsSavedAt      time.Time
	// logins is each Claude seat's login as the polls saw it.
	logins   map[string]loginTrack
	listErr  string
	fetchErr string
	// configWarnings are the warnings decodeConfig raised over the live
	// config.
	configWarnings []string
	// polledAt is when the last poll finished and nextPollAt when the loop
	// wakes for the next one, so the status view can count down to a sync it
	// does not schedule. Both are zero until the first poll returns.
	polledAt   time.Time
	nextPollAt time.Time
	// singleCandidates is the candidate count each provider was last offered,
	// and singleLogged the providers already warned about.
	singleCandidates map[string]int
	singleLogged     map[string]bool
	// holds are the stale host cooldowns the last poll left standing, and
	// holdResets the reset asked for on each credential. resetUnsupported
	// marks a host without host.routing.reset_cooldown.
	holds            map[string]staleHold
	holdResets       map[string]staleHold
	resetUnsupported bool
	// rechecked is when the status page last had each seat read again.
	rechecked    map[string]time.Time
	mgmtBase     string
	resourceBase string

	lifeMu sync.Mutex
	poller *poller
	pollMu sync.Mutex
	// rechecking is set while a seat recheck holds pollMu.
	rechecking atomic.Bool
	// claimMu runs one reset claim at a time, across its host callbacks.
	claimMu sync.Mutex
	// claimsSent holds the request ids of the claims sent, under claimMu.
	claimsSent map[string]bool
	// fetchStagger spaces one credential's usage read from the next; tests
	// zero it so a poll costs no wall clock.
	fetchStagger time.Duration
	// startDelay is the wait before the first poll; tests push it out so a
	// poll cannot race their assertions.
	startDelay time.Duration
	// rearm carries rearmPoller's signal to the poll loop.
	rearm chan struct{}
	// historyLoaded marks the one-time read of the history file, and
	// historySaved the store version the file last held. historyRefused marks
	// a file of a newer version, which this run neither reads nor writes.
	historyLoaded  bool
	historyRefused bool
	historySaved   uint64

	// localAPIMu serializes starting and stopping the socket. localAPI is
	// the running server, nil while the socket is closed, and localAPIErr, under
	// mu, why the last start failed.
	localAPIMu  sync.Mutex
	localAPI    *localAPIServer
	localAPIErr string
}

// resourceHandler wraps an http.Handler so it fits an atomic.Pointer.
type resourceHandler struct {
	h http.Handler
}

// pollState is the last poll outcome for one credential, for the status view.
type pollState struct {
	err      string
	category string
	// throttled marks a 429 the poll took for the endpoint throttling the
	// caller rather than refusing this seat alone.
	throttled bool
}

// New returns an unregistered plugin. Nothing runs until plugin.register
// arrives; until then Config is the defaults with Enabled false.
func New(opts Options) *Plugin {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewBindingStore == nil {
		opts.NewBindingStore = func(ttl time.Duration, maxSessions int) BindingStore {
			return session.NewStore(ttl, maxSessions)
		}
	}
	p := &Plugin{
		opts:             opts,
		host:             newHost(opts.Host),
		now:              opts.Now,
		quota:            quota.NewStore(),
		boosts:           newBoostStore(),
		cache:            make(map[string]model.CacheStats),
		spend:            make(map[string]spendLedger),
		polls:            make(map[string]pollState),
		logins:           make(map[string]loginTrack),
		singleCandidates: make(map[string]int),
		singleLogged:     make(map[string]bool),
		holdResets:       make(map[string]staleHold),
		claimsSent:       make(map[string]bool),
		fetchStagger:     fetchStagger,
		startDelay:       startupGrace,
		rearm:            make(chan struct{}, 1),
	}
	if p.opts.HistoryFile == "" {
		p.opts.HistoryFile = defaultHistoryFile()
	}
	initial := model.Defaults()
	initial.Enabled = false
	p.cfg.Store(&initial)
	p.decisions = newDecisionLog(initial.Web.HistoryLimit)
	p.handle = p.dispatch
	p.seatSpans = p.quota.Spans
	return p
}

// SetResourceHandler installs the status app. Its page is served on the
// plugin's resource route, which the host serves with no key, and its data on
// routePageStatus, behind the management key; neither carries a credential.
func (p *Plugin) SetResourceHandler(h http.Handler) {
	if h == nil {
		p.resource.Store(nil)
		return
	}
	p.resource.Store(&resourceHandler{h: h})
}

// config returns the live configuration.
func (p *Plugin) config() model.Config {
	return *p.cfg.Load()
}

// Call answers one host method with a response envelope. ok is false when the
// envelope is an error. It never panics: recover() does not cross the C
// boundary, so a panic the plugin lets escape terminates the proxy instead of
// reaching the host's guard, and the recover sits here and again in the cgo
// shim.
func (p *Plugin) Call(method string, payload []byte) (raw []byte, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			raw, ok = Degrade(method, codePluginPanic, fmt.Sprintf("recovered: %v", r))
			// The guard covers scheduler.pick, which the host gives no
			// timeout, so the line goes out on a tracked goroutine rather
			// than holding the request behind the host's logger.
			p.host.spawn(func() {
				p.host.log("error", "claude-seat-pacer recovered from a panic", map[string]any{
					"method": method,
					"panic":  fmt.Sprintf("%v", r),
				})
			})
		}
	}()
	raw, err := p.handle(method, payload)
	if err != nil {
		return Degrade(method, codePluginError, err.Error())
	}
	return raw, !isFailure(raw)
}

// Degrade is the answer for a method the plugin could not serve. It is per
// method because an error envelope costs more than a decline on every hook the
// host routes traffic through: scheduler.pick hard-fails the request with no
// fallback to another scheduler plugin or the host's own selector, an
// interceptor error makes the host drop the whole response so the bridge
// headers are never cleared, and management.handle turns into a 502. The
// default is an error envelope, which
// the host handles for the lifecycle methods and answers for
// management.register by skipping the plugin's routes entirely, status page
// included (internal/pluginhost/management.go:50-52).
//
// The cgo shim calls it too, for a call that fails before the runtime sees it.
// The bool reports whether the envelope is a success the host acts on.
func Degrade(method, code, message string) ([]byte, bool) {
	var result any
	switch method {
	case MethodSchedulerPick:
		result = SchedulerPickResponse{Handled: false}
	case MethodRequestInterceptBefore:
		// A failed interceptor still owes the pick a clean slate: without the
		// clear a client's own bridge headers reach it.
		result = clearBridge()
	case MethodRequestInterceptAfter, MethodUsageHandle:
		result = emptyResult
	case MethodManagementHandle:
		// The message may name plugin internals and the resource route is
		// served with no key, so the body says only that the call failed.
		result = jsonResponse(http.StatusInternalServerError, map[string]string{"error": "plugin request failed"})
	default:
		return errorEnvelope(code, message), false
	}
	raw, err := okEnvelope(result)
	if err != nil {
		return errorEnvelope(code, message), false
	}
	return raw, true
}

func (p *Plugin) dispatch(method string, payload []byte) ([]byte, error) {
	switch method {
	case MethodPluginRegister, MethodPluginReconfigure:
		return p.configure(payload, method == MethodPluginRegister)
	case MethodPluginQuiesce:
		p.mu.Lock()
		p.handedOver = true
		p.mu.Unlock()
		p.stopPoller()
		p.saveBindings()
		p.retryBoostSave()
		p.stopHandedOverLocalAPI()
		return okEnvelope(emptyResult)
	case MethodPluginShutdown:
		p.Shutdown()
		return okEnvelope(emptyResult)
	case MethodRequestInterceptBefore:
		return p.interceptBefore(payload)
	case MethodRequestInterceptAfter:
		return okEnvelope(emptyResult)
	case MethodSchedulerPick:
		return p.pickEnvelope(payload)
	case MethodUsageHandle:
		return p.usageEnvelope(payload)
	case MethodManagementRegister:
		return p.managementRegister(payload)
	case MethodManagementHandle:
		return p.managementHandle(payload)
	default:
		return errorEnvelope(codeUnknownMethod, "unknown method: "+method), nil
	}
}

// configure answers plugin.register and plugin.reconfigure. Both carry the
// same payload and the host re-issues reconfigure on every config reload and
// several times during startup, so the work here is a config swap and a
// no-op poller start. A register, or a build's first configure, also restores
// the saved bindings and boosts and restarts the spend ledger; any other
// configure restores the boosts again while the last restore could not read
// their file, and otherwise writes a boosts table whose last save failed.
// Both methods mark the build live, so a quiesced build saves its bindings
// again at its next stop once the host reconfigures it, which is how the host
// rolls back a replacement that failed to load.
func (p *Plugin) configure(payload []byte, register bool) ([]byte, error) {
	var req LifecycleRequest
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &req); err != nil {
			// An undecodable request is answered like an empty config block:
			// the plugin registers inert rather than failing to load.
			p.host.log("warn", "claude-seat-pacer could not decode the lifecycle request", map[string]any{"error": err.Error()})
			req = LifecycleRequest{}
		}
	}
	cfg, configWarnings, err := decodeConfig(req.ConfigYAML)
	if err != nil {
		p.host.log("warn", "claude-seat-pacer config is invalid; plugin is inert", map[string]any{"error": err.Error()})
	}
	// A host whose register call failed still counts the build registered and
	// sends it only reconfigures, so the first configure restores and restarts
	// the spend ledger either way.
	p.mu.Lock()
	first := p.bindings == nil
	p.mu.Unlock()
	p.applyConfig(cfg, configWarnings)
	if register || first {
		p.restoreBindings(cfg)
		p.restoreBoosts(p.now())
		p.restartSpend()
	} else {
		p.resumeBoosts()
	}

	p.mu.Lock()
	p.handedOver = false
	p.hostSchema = req.SchemaVersion
	if p.startedAt.IsZero() {
		p.startedAt = p.now()
	}
	p.mu.Unlock()

	p.startPoller()
	p.syncLocalAPI()
	return okEnvelope(RegisterResult{
		SchemaVersion: DeclaredSchema(req.SchemaVersion),
		Metadata:      p.metadata(),
		Capabilities: map[string]bool{
			CapabilityRequestInterceptor:              true,
			CapabilityRequestInterceptorOmitBodyAfter: true,
			CapabilityScheduler:                       true,
			CapabilityUsagePlugin:                     true,
			CapabilityManagementAPI:                   true,
		},
	})
}

func (p *Plugin) metadata() Metadata {
	fields := p.opts.ConfigFields
	if fields == nil {
		fields = []ConfigField{}
	}
	return Metadata{
		Name:             p.opts.Name,
		Version:          p.opts.Version,
		Author:           p.opts.Author,
		GitHubRepository: p.opts.Repository,
		ConfigFields:     fields,
	}
}

// applyConfig publishes a config with its warnings and resizes the state that
// depends on it. The config and its warnings change under mu together, which
// is how Status reads them as a pair. The binding table is rebuilt only when
// its TTL or cap changes, because a rebuild discards every live binding and
// costs each conversation a cache miss.
func (p *Plugin) applyConfig(cfg model.Config, warnings []string) {
	p.decisions.resize(cfg.Web.HistoryLimit)

	p.mu.Lock()
	defer p.mu.Unlock()
	p.cfg.Store(&cfg)
	p.configWarnings = warnings
	if p.bindings == nil || p.bindingsTTL != cfg.Affinity.TTL || p.bindingsMax != cfg.Affinity.MaxSessions {
		p.newBindingsLocked(cfg)
	}
}

// newBindingsLocked replaces the binding table with an empty one sized by cfg
// and returns it. The caller holds mu.
func (p *Plugin) newBindingsLocked(cfg model.Config) BindingStore {
	p.bindings = p.opts.NewBindingStore(cfg.Affinity.TTL, cfg.Affinity.MaxSessions)
	p.bindingsGen++
	p.bindingsTTL = cfg.Affinity.TTL
	p.bindingsMax = cfg.Affinity.MaxSessions
	return p.bindings
}

// bindingStore returns the live binding table.
func (p *Plugin) bindingStore() BindingStore {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.bindings == nil {
		return p.newBindingsLocked(*p.cfg.Load())
	}
	return p.bindings
}

// record appends a decision and remembers the model it routed, which is the
// model the status view defaults to.
func (p *Plugin) record(d model.Decision) {
	p.decisions.add(d)
	if d.Kind != model.DecisionDeclined && d.Model != "" {
		p.mu.Lock()
		p.lastModel = d.Model
		p.mu.Unlock()
	}
}

// metadataString reads a string-valued metadata key, tolerating absence and
// other types.
func metadataString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	value, _ := meta[key].(string)
	return value
}
