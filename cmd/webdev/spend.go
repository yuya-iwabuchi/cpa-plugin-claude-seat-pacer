package main

import (
	"slices"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/runtime"
)

// spendFile is a spend file as the plugin writes it.
type spendFile struct {
	From  time.Time                      `json:"from"`
	Seats map[string][]model.FamilySpend `json:"seats"`
}

func (f *fixture) replaySpend(path string) error {
	f.spend = &spendFile{}
	return readJSON(path, f.spend)
}

// fixtureUSD is what a synthetic seat's whole weekly window costs, and
// hostShares the part of each seat's use this host serves, in seat order.
const fixtureUSD = 2800.0

var hostShares = []float64{1, 1, 0.55, 1, 0.2, 1, 0.8}

// addSpend sets each row's spend: the replayed file's, or, where none was
// given, a share of the row's own recorded weekly rises.
func (f *fixture) addSpend(rows []model.AuthStatus, now time.Time) (*time.Time, []model.SpendRate) {
	hour := now.Truncate(time.Hour).Unix()
	from := now.Add(-60 * 24 * time.Hour)
	if f.spend != nil {
		from = f.spend.From
	}
	for i := range rows {
		var spend []model.FamilySpend
		if f.spend != nil {
			spend = f.spend.Seats[rows[i].AuthID]
		} else {
			spend = spendOf(rows[i].History, hostShares[i%len(hostShares)])
		}
		rows[i].Spend, rows[i].SpendNow = nil, nil
		for _, fam := range spend {
			at := slices.IndexFunc(fam.Hours, func(h model.HourSpend) bool { return int64(h[0]) >= hour })
			if at < 0 {
				at = len(fam.Hours)
			}
			if at > 0 {
				rows[i].Spend = append(rows[i].Spend, model.FamilySpend{Family: fam.Family, Hours: fam.Hours[:at]})
			}
			if at < len(fam.Hours) && int64(fam.Hours[at][0]) == hour {
				rows[i].SpendNow = append(rows[i].SpendNow, model.FamilySpend{Family: fam.Family, Hours: fam.Hours[at : at+1]})
			}
		}
	}
	return &from, runtime.LearnSpendRates(rows, from)
}

// spendOf is the spend that would have moved the weekly windows by share of
// what hs records: a scoped window's rise as its family's, and the rest of
// the all-models window's as Opus.
func spendOf(hs []model.WindowHistory, share float64) []model.FamilySpend {
	byFamily := map[string]map[int64]float64{model.FamilyOpus: {}}
	for _, h := range hs {
		family, whole := model.FamilyOpus, fixtureUSD
		if h.Kind == model.WindowSession {
			continue
		}
		if h.Kind == model.WindowWeeklyScoped {
			family, whole = model.FamilyOf(h.Scope), fixtureUSD/4
			byFamily[family] = map[int64]float64{}
		}
		for i, c := range h.Cycles {
			level := 0.0
			for j, s := range c.Samples {
				if s.Utilization > level && i+j > 0 {
					byFamily[family][s.At.Truncate(time.Hour).Unix()] += (s.Utilization - level) * whole * share
				}
				level = s.Utilization
			}
		}
	}
	for family, hours := range byFamily {
		if family == model.FamilyOpus {
			continue
		}
		for h, usd := range hours {
			byFamily[model.FamilyOpus][h] = max(0, byFamily[model.FamilyOpus][h]-usd)
		}
	}
	var out []model.FamilySpend
	for family, hours := range byFamily {
		var list []model.HourSpend
		for h, usd := range hours {
			if usd > 0 {
				list = append(list, model.HourSpend{float64(h), usd})
			}
		}
		slices.SortFunc(list, func(a, b model.HourSpend) int { return int(a[0] - b[0]) })
		if len(list) > 0 {
			out = append(out, model.FamilySpend{Family: family, Hours: list})
		}
	}
	slices.SortFunc(out, func(a, b model.FamilySpend) int { return len(a.Family) - len(b.Family) })
	return out
}
