package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/quota"
)

// hostSpendFileName is the file, beside the history file, that carries the
// host's spend from one run to the next. Its name does not end in .json for
// the reason bindingsFileName's does not.
const hostSpendFileName = "spend.state"

// hostSpendFileVersion is the format of the spend file.
const hostSpendFileVersion = 1

const (
	// hostSpendKeep is how long an hour's spend is kept.
	hostSpendKeep = 90 * 24 * time.Hour
	// hostSpendSaveInterval is the least time between two periodic saves.
	hostSpendSaveInterval = 5 * time.Minute
	// maxHourUSD is past any hour's real spend: a file naming more is
	// damaged there.
	maxHourUSD = 1e6
)

// hostSpendFile is the on-disk form of the ledger. It carries credential ids
// and dollar figures: no token, and nothing of a request.
type hostSpendFile struct {
	Version int                            `json:"version"`
	From    time.Time                      `json:"from"`
	Auths   map[string][]model.FamilySpend `json:"seats"`
}

// hostLedger is what the plugin saw spent at list price on each Claude
// credential, by the hour's start in Unix seconds and model family. Its lock
// is its own, never taken by the pick or under the plugin's mu: an export
// walks every hour kept.
type hostLedger struct {
	mu      sync.Mutex
	from    time.Time
	auths   map[string]map[int64]map[string]float64
	changed bool
	savedAt time.Time
	// loaded marks a ledger that holds what the spend file did, which a save
	// may then replace.
	loaded bool
}

func newHostLedger(from time.Time) *hostLedger {
	l := &hostLedger{}
	l.restart(from)
	return l
}

// restart empties the ledger and starts it at from.
func (l *hostLedger) restart(from time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.from, l.savedAt = from, from
	l.auths = make(map[string]map[int64]map[string]float64)
	l.changed, l.loaded = false, false
}

func (l *hostLedger) add(authID, family string, usd float64, at time.Time) {
	if usd <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.addLocked(authID, family, usd, at)
	l.changed = true
}

func (l *hostLedger) addLocked(authID, family string, usd float64, at time.Time) {
	hours := l.auths[authID]
	if hours == nil {
		hours = make(map[int64]map[string]float64)
		l.auths[authID] = hours
	}
	h := spendHour(at)
	if hours[h] == nil {
		hours[h] = make(map[string]float64)
	}
	hours[h][family] += usd
}

// prune drops the hours past hostSpendKeep and any after the current hour,
// which a clock set back leaves. The caller holds l.mu.
func (l *hostLedger) prune(now time.Time) {
	cut, last := spendHour(now.Add(-hostSpendKeep)), spendHour(now)
	for id, hours := range l.auths {
		for h := range hours {
			if h < cut || h > last {
				delete(hours, h)
			}
		}
		if len(hours) == 0 {
			delete(l.auths, id)
		}
	}
	if oldest := time.Unix(cut, 0); l.from.Before(oldest) {
		l.from = oldest
	}
}

// export copies the credential's spend in the hours keep admits, by family
// and then hour, each to a hundredth of a cent. The caller holds l.mu.
func (l *hostLedger) export(authID string, keep func(hour int64) bool) []model.FamilySpend {
	byFamily := make(map[string][]model.HourSpend)
	for h, families := range l.auths[authID] {
		if !keep(h) {
			continue
		}
		for f, usd := range families {
			byFamily[f] = append(byFamily[f], model.HourSpend{float64(h), math.Round(usd*1e4) / 1e4})
		}
	}
	out := make([]model.FamilySpend, 0, len(byFamily))
	for f, hours := range byFamily {
		slices.SortFunc(hours, func(a, b model.HourSpend) int { return int(a[0] - b[0]) })
		out = append(out, model.FamilySpend{Family: f, Hours: hours})
	}
	slices.SortFunc(out, func(a, b model.FamilySpend) int {
		if a.Family < b.Family {
			return -1
		}
		return 1
	})
	return out
}

func (p *Plugin) hostSpendPath() string {
	return filepath.Join(filepath.Dir(p.opts.HistoryFile), hostSpendFileName)
}

func (p *Plugin) persistsHostSpend(cfg model.Config) bool {
	return cfg.Quota.PersistHistory && p.opts.HistoryFile != ""
}

// restartHostSpend starts the ledger afresh, holding what the spend file does.
// It runs where restartSpend does.
func (p *Plugin) restartHostSpend(cfg model.Config) {
	p.hostSpend.restart(p.now())
	if p.persistsHostSpend(cfg) {
		p.loadHostSpend()
	}
}

// loadHostSpend adds what the spend file holds to the ledger, and reports
// whether a save may now replace the file. A file that does not parse, or is
// of another version, is moved aside; one that can be neither read nor moved
// is left alone and tried again at the next save.
func (p *Plugin) loadHostSpend() bool {
	now := p.now()
	f, err := readHostSpend(p.hostSpendPath(), now)
	if err != nil {
		p.host.log("warn", "claude-seat-pacer could not restore this host's spend", map[string]any{"error": err.Error()})
	}
	if f == nil {
		return false
	}
	p.hostSpend.merge(*f, now)
	return true
}

// readHostSpend reads the spend file. It returns an empty one when there is
// none or a bad one was moved aside, and nil when a file it could not read is
// still in place.
func readHostSpend(path string, now time.Time) (*hostSpendFile, error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &hostSpendFile{}, nil
	}
	if err != nil {
		return nil, err
	}
	var f hostSpendFile
	err = json.Unmarshal(body, &f)
	if err == nil && f.Version != hostSpendFileVersion {
		err = fmt.Errorf("spend file names version %d", f.Version)
	}
	if err != nil {
		aside, moveErr := quota.MoveAside(path, now)
		if moveErr != nil {
			return nil, errors.Join(err, moveErr)
		}
		return &hostSpendFile{}, fmt.Errorf("%w; moved to %s", err, aside)
	}
	return &f, nil
}

func (l *hostLedger) merge(f hostSpendFile, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, families := range f.Auths {
		for _, fam := range families {
			for _, h := range fam.Hours {
				if h[1] > 0 && h[1] <= maxHourUSD {
					l.addLocked(id, fam.Family, h[1], time.Unix(int64(h[0]), 0))
				}
			}
		}
	}
	if !f.From.IsZero() && f.From.Before(l.from) {
		l.from = f.From
	}
	l.prune(now)
	l.loaded = true
}

// saveHostSpend writes the ledger to the spend file when it changed since the
// last write, and drops what is past keeping either way. It runs where
// saveBindings does, and from checkpointHostSpend. A ledger that has not read
// the file, as when persistence was off at the start, reads it first.
func (p *Plugin) saveHostSpend() {
	now, led := p.now(), p.hostSpend
	led.mu.Lock()
	led.prune(now)
	changed, loaded := led.changed, led.loaded
	led.mu.Unlock()
	if !changed || !p.persistsHostSpend(p.config()) {
		return
	}
	if !loaded && !p.loadHostSpend() {
		led.mu.Lock()
		led.savedAt = now
		led.mu.Unlock()
		return
	}
	led.mu.Lock()
	f := hostSpendFile{Version: hostSpendFileVersion, From: led.from, Auths: make(map[string][]model.FamilySpend, len(led.auths))}
	for id := range led.auths {
		f.Auths[id] = led.export(id, func(int64) bool { return true })
	}
	led.changed, led.savedAt = false, now
	led.mu.Unlock()

	body, err := json.Marshal(f)
	if err == nil {
		err = quota.WriteFile(p.hostSpendPath(), body)
	}
	if err != nil {
		led.mu.Lock()
		led.changed = true
		led.mu.Unlock()
		p.host.log("warn", "claude-seat-pacer could not save this host's spend", map[string]any{"error": err.Error()})
	}
}

// checkpointHostSpend is saveHostSpend from the poll loop, at most once every
// hostSpendSaveInterval and never once the build is handed over, for the
// reasons checkpointBindings gives.
func (p *Plugin) checkpointHostSpend(now time.Time) {
	p.mu.Lock()
	handedOver := p.handedOver
	p.mu.Unlock()
	p.hostSpend.mu.Lock()
	since := now.Sub(p.hostSpend.savedAt)
	due := since >= hostSpendSaveInterval || since < 0
	p.hostSpend.mu.Unlock()
	if due && !handedOver {
		p.saveHostSpend()
	}
}

// publishHostSpend sets each row's spend and returns when the ledger starts
// and the rates the rows teach.
func (p *Plugin) publishHostSpend(rows []model.AuthStatus, now time.Time) (*time.Time, []model.SpendRate) {
	hour, oldest := spendHour(now), spendHour(now.Add(-hostSpendKeep))
	led := p.hostSpend
	led.mu.Lock()
	from := led.from
	for i := range rows {
		rows[i].Spend = led.export(rows[i].AuthID, func(h int64) bool { return h >= oldest && h < hour })
		rows[i].SpendNow = led.export(rows[i].AuthID, func(h int64) bool { return h == hour })
	}
	led.mu.Unlock()
	return &from, LearnSpendRates(rows, from)
}

const (
	daySeconds = 24 * 60 * 60
	// rateReach is how many days either side of a day teach its rate.
	rateReach = 3
	// minSeatDays is the fewest seat-days a rate is learned from, and
	// minSeatDayRise the least of the window a seat-day must have used: a
	// reading is a whole percent.
	minSeatDays    = 3
	minSeatDayRise = 0.05
	// rateQuantile is where the rate sits among the seat-days' own, by spend.
	// Use from another host or a direct sign-in only ever raises a seat-day's
	// use per dollar, so the low side holds the days this host had alone.
	rateQuantile = 0.25
)

// LearnSpendRates learns what a dollar uses of each weekly window on each UTC
// day, from every row's recorded rises and its spend, on record since from:
// the day from falls in holds only part of its spend and teaches nothing.
// Every seat is taken to hold the same quota.
func LearnSpendRates(rows []model.AuthStatus, from time.Time) []model.SpendRate {
	type key struct {
		kind  model.WindowKind
		scope string
	}
	type seatDay struct{ rate, usd float64 }
	taught := make(map[key]map[int64][]seatDay)
	var order []key
	for _, row := range rows {
		for _, h := range row.History {
			if h.Kind == model.WindowSession {
				continue
			}
			rises := dayRises(h)
			spend := daySpend(slices.Concat(row.Spend, row.SpendNow), model.Window{Kind: h.Kind, Scope: h.Scope})
			k := key{h.Kind, h.Scope}
			if taught[k] == nil {
				taught[k] = make(map[int64][]seatDay)
				order = append(order, k)
			}
			for day, usd := range spend {
				if rise := rises[day]; usd > 0 && rise >= minSeatDayRise && day*daySeconds >= from.Unix() {
					taught[k][day] = append(taught[k][day], seatDay{rise / usd, usd})
				}
			}
		}
	}
	var out []model.SpendRate
	for _, k := range order {
		days := make(map[int64]bool)
		for day := range taught[k] {
			for d := day - rateReach; d <= day+rateReach; d++ {
				days[d] = true
			}
		}
		rate := model.SpendRate{Kind: k.kind, Scope: k.scope}
		for d := range days {
			var near []seatDay
			total := 0.0
			for x := d - rateReach; x <= d+rateReach; x++ {
				for _, s := range taught[k][x] {
					near = append(near, s)
					total += s.usd
				}
			}
			if len(near) < minSeatDays {
				continue
			}
			slices.SortFunc(near, func(a, b seatDay) int {
				if a.rate < b.rate {
					return -1
				}
				return 1
			})
			sum, i := near[0].usd, 0
			for ; sum < rateQuantile*total && i < len(near)-1; i++ {
				sum += near[i+1].usd
			}
			rate.Days = append(rate.Days, model.DayRate{float64(d * daySeconds), near[i].rate})
		}
		if len(rate.Days) == 0 {
			continue
		}
		slices.SortFunc(rate.Days, func(a, b model.DayRate) int { return int(a[0] - b[0]) })
		out = append(out, rate)
	}
	return out
}

// dayRises is how much of the window was used on each UTC day, by day number,
// for the days whose whole use is on record: not the day of the first reading,
// nor one with an estimated reading, nor one on which the window read full, past
// which spend raises nothing.
func dayRises(h model.WindowHistory) map[int64]float64 {
	out := make(map[int64]float64)
	partial := make(map[int64]bool)
	started := false
	for _, c := range h.Cycles {
		level := 0.0
		for _, s := range c.Samples {
			if !s.Usable() {
				continue
			}
			if !started || s.Utilization >= 1 || c.SampleEstimated(s) {
				partial[s.At.Unix()/daySeconds] = true
			}
			if started && s.Utilization > level {
				out[s.At.Unix()/daySeconds] += s.Utilization - level
			}
			started, level = true, s.Utilization
		}
	}
	for day := range partial {
		delete(out, day)
	}
	return out
}

// daySpend is what was spent on each UTC day on the families w bears on.
func daySpend(spend []model.FamilySpend, w model.Window) map[int64]float64 {
	out := make(map[int64]float64)
	for _, f := range spend {
		if !w.BearsOn(f.Family) {
			continue
		}
		for _, h := range f.Hours {
			out[int64(h[0])/daySeconds] += h[1]
		}
	}
	return out
}
