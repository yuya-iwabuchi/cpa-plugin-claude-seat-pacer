package runtime

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// opusSpend is a request costing usd at list price, sent at.
func opusSpend(authID string, usd float64, at time.Time) UsageRecord {
	return UsageRecord{Provider: "claude", AuthID: authID, Model: "claude-opus-5-6", RequestedAt: at, Detail: UsageDetail{OutputTokens: int64(usd / 20 * 1e6)}}
}

func TestHostSpendSurvivesTheBuild(t *testing.T) {
	for name, stop := range map[string]func(t *testing.T, tp *testPlugin){
		"quiesce":  func(t *testing.T, tp *testPlugin) { tp.callOK(t, MethodPluginQuiesce, nil, nil) },
		"shutdown": func(t *testing.T, tp *testPlugin) { tp.Shutdown() },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "history.json")
			old := pluginAt(t, path, testConfigYAML)
			old.usage(opusSpend("claude-a.json", 2, testNow.Add(-3*time.Hour)))
			old.usage(opusSpend("claude-a.json", 1, testNow.Add(-3*time.Hour)))
			old.usage(opusSpend("claude-a.json", 8, testNow.Add(-hostSpendKeep-2*time.Hour)))
			old.usage(UsageRecord{Provider: "claude", AuthID: "claude-a.json", Model: "claude-fable-5-2", RequestedAt: testNow.Add(-3 * time.Hour), Detail: UsageDetail{OutputTokens: 1e6}})
			old.usage(UsageRecord{Provider: "codex", AuthID: "codex@example.com", Model: "gpt-6.3", RequestedAt: testNow, Detail: UsageDetail{OutputTokens: 1e6}})
			stop(t, old)
			saved, err := os.ReadFile(filepath.Join(filepath.Dir(path), hostSpendFileName))
			if err != nil || strings.Contains(string(saved), "codex") || strings.Count(string(saved), "[[") != 2 {
				t.Errorf("saved %s, %v, want seat-a's one hour in two families alone", saved, err)
			}

			later := testNow.Add(time.Hour)
			next := pluginAtTime(t, path, testConfigYAML, later)
			pollFixture(t, next)
			next.pollAndSchedule(t.Context())
			next.usage(opusSpend("claude-a.json", 4, later))
			st := next.Status(later, "claude-opus-5-6")
			if st.SpendFrom == nil || !st.SpendFrom.Equal(testNow) {
				t.Errorf("spend starts %v, want when the first build started it, %v", st.SpendFrom, testNow)
			}
			var row model.AuthStatus
			for _, a := range st.Auths {
				if a.AuthID == "claude-a.json" {
					row = a
				} else if len(a.Spend)+len(a.SpendNow) != 0 {
					t.Errorf("%s, with no traffic, carries %+v %+v", a.AuthID, a.Spend, a.SpendNow)
				}
			}
			past := float64(spendHour(testNow.Add(-3 * time.Hour)))
			if got := row.Spend; len(got) != 2 || got[0].Family != model.FamilyFable || got[1].Family != model.FamilyOpus ||
				len(got[1].Hours) != 1 || got[1].Hours[0] != (model.HourSpend{past, 3}) || got[0].Hours[0] != (model.HourSpend{past, 40}) {
				t.Errorf("finished hours = %+v, want $40 Fable and $3 Opus in one hour", got)
			}
			if got := row.SpendNow; len(got) != 1 || len(got[0].Hours) != 1 || got[0].Hours[0][1] != 4 {
				t.Errorf("hour under way = %+v, want $4", got)
			}
		})
	}
}

// Turning persistence on in a running build adds to the file an earlier one
// left, rather than replacing it.
func TestHostSpendReadsTheFileWhenPersistenceTurnsOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	old := pluginAt(t, path, testConfigYAML)
	old.usage(opusSpend("seat-a", 100, testNow.Add(-72*time.Hour)))
	old.Shutdown()
	p := pluginAt(t, path, testConfigYAML+"\nquota:\n  persist-history: false\n")
	p.usage(opusSpend("seat-a", 1, testNow))
	p.register(t, MethodPluginReconfigure, testConfigYAML)
	p.checkpointHostSpend(testNow.Add(hostSpendSaveInterval))
	p.Shutdown()
	rows := []model.AuthStatus{{AuthID: "seat-a"}}
	pluginAt(t, path, testConfigYAML).publishHostSpend(rows, testNow)
	if got := rows[0].Spend; len(got) != 1 || got[0].Hours[0][1] != 100 {
		t.Errorf("earlier spend = %+v, want $100 kept", got)
	}
	if got := rows[0].SpendNow; len(got) != 1 || got[0].Hours[0][1] != 1 {
		t.Errorf("this build's spend = %+v, want $1", got)
	}
}

func TestHostSpendDropsWhatIsPastKeepingWithPersistenceOff(t *testing.T) {
	p := pluginAt(t, filepath.Join(t.TempDir(), "history.json"), testConfigYAML+"\nquota:\n  persist-history: false\n")
	p.hostSpend.restart(testNow.Add(-2 * hostSpendKeep))
	p.usage(opusSpend("seat-a", 1, testNow.Add(-hostSpendKeep-2*time.Hour)))
	p.checkpointHostSpend(testNow)
	if len(p.hostSpend.auths) != 0 {
		t.Errorf("kept %v", p.hostSpend.auths)
	}
	if want := time.Unix(spendHour(testNow.Add(-hostSpendKeep)), 0); !p.hostSpend.from.Equal(want) {
		t.Errorf("spend starts %v, want %v", p.hostSpend.from, want)
	}
}

func TestADamagedSpendAmountIsSkipped(t *testing.T) {
	dir := t.TempDir()
	body := `{"version":1,"seats":{"seat-a":[{"family":"Opus","hours":[[` + strconv.FormatInt(spendHour(testNow), 10) + `,1e308]]},null]}}`
	if err := os.WriteFile(filepath.Join(dir, hostSpendFileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p := pluginAt(t, filepath.Join(dir, "history.json"), testConfigYAML)
	if len(p.hostSpend.auths) != 0 {
		t.Errorf("read %v", p.hostSpend.auths)
	}
}

func TestHostSpendSavesWhileTheBuildRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	file := filepath.Join(filepath.Dir(path), hostSpendFileName)
	p := pluginAt(t, path, testConfigYAML)
	p.usage(opusSpend("seat-a", 2, testNow))
	p.pollAndSchedule(t.Context())
	p.checkpointHostSpend(testNow.Add(hostSpendSaveInterval - time.Second))
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("saved before the interval: %v", err)
	}
	p.hostSpend.savedAt, p.nextPollAt = testNow.Add(-hostSpendSaveInterval), time.Time{}
	p.pollAndSchedule(t.Context())
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("not saved at the interval: %v", err)
	}
	// Once handed over, the file belongs to the build that follows.
	p.usage(opusSpend("seat-a", 2, testNow))
	p.callOK(t, MethodPluginQuiesce, nil, nil)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	p.usage(opusSpend("seat-a", 2, testNow))
	p.checkpointHostSpend(testNow.Add(time.Hour))
	p.Shutdown()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("a handed-over build wrote the spend file: %v", err)
	}
}

func TestHostSpendStaysOffDiskWithPersistenceOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	p := pluginAt(t, path, testConfigYAML+"\nquota:\n  persist-history: false\n")
	if p.config().Quota.PersistHistory {
		t.Fatal("persist-history did not turn off")
	}
	p.usage(opusSpend("seat-a", 2, testNow))
	p.callOK(t, MethodPluginQuiesce, nil, nil)
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), hostSpendFileName)); !os.IsNotExist(err) {
		t.Errorf("spend file written with persistence off: %v", err)
	}
}

func TestAnUnreadableSpendFileIsSetAside(t *testing.T) {
	for name, body := range map[string]string{"damaged": "{", "newer": `{"version":2}`} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, hostSpendFileName)
			if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			p := pluginAt(t, filepath.Join(dir, "history.json"), testConfigYAML)
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			kept := false
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), hostSpendFileName+".corrupt-") {
					got, err := os.ReadFile(filepath.Join(dir, e.Name()))
					kept = err == nil && string(got) == body
				}
			}
			if !kept {
				t.Errorf("no copy of the file kept: %v", entries)
			}
			p.usage(opusSpend("seat-a", 2, testNow))
			p.callOK(t, MethodPluginQuiesce, nil, nil)
			if _, err := os.Stat(file); err != nil {
				t.Errorf("no fresh file started: %v", err)
			}
		})
	}
}

// A file the plugin cannot read for now keeps what it holds, and the spend
// since joins it once it can be read.
func TestASpendFileThatCannotBeReadIsNotReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	file := filepath.Join(filepath.Dir(path), hostSpendFileName)
	old := pluginAt(t, path, testConfigYAML)
	old.usage(opusSpend("seat-a", 100, testNow.Add(-72*time.Hour)))
	old.Shutdown()
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(file); err == nil {
		t.Skip("this user can read a file with no permissions")
	}
	p := pluginAt(t, path, testConfigYAML)
	p.usage(opusSpend("seat-a", 1, testNow))
	p.checkpointHostSpend(testNow.Add(hostSpendSaveInterval))
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(file); err != nil || string(after) != string(before) {
		t.Fatalf("file replaced while unreadable: %s, %v", after, err)
	}
	p.Shutdown()
	rows := []model.AuthStatus{{AuthID: "seat-a"}}
	pluginAt(t, path, testConfigYAML).publishHostSpend(rows, testNow)
	if got := rows[0].Spend; len(got) != 1 || got[0].Hours[0][1] != 100 {
		t.Errorf("earlier spend = %+v, want $100 kept", got)
	}
	if got := rows[0].SpendNow; len(got) != 1 || got[0].Hours[0][1] != 1 {
		t.Errorf("spend since = %+v, want $1", got)
	}
}

// teach is a pool of seats over whole UTC days: every seat's weekly window
// rises each day by usd[seat][day] at rate, plus elsewhere[seat][day].
func teach(rate func(day int) float64, usd, elsewhere [][]float64) []model.AuthStatus {
	start := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	var rows []model.AuthStatus
	for seat := range usd {
		h := model.WindowHistory{Kind: model.WindowWeekly, Cycles: []model.Cycle{{Samples: []model.Sample{{At: start.Add(-time.Hour)}}}}}
		fam := model.FamilySpend{Family: model.FamilyOpus}
		for day, d := range usd[seat] {
			at := start.Add(time.Duration(day)*24*time.Hour + 12*time.Hour)
			rise := d * rate(day)
			if elsewhere != nil {
				rise += elsewhere[seat][day]
			}
			h.Cycles = append(h.Cycles, model.Cycle{Samples: []model.Sample{{At: at, Utilization: rise}}})
			fam.Hours = append(fam.Hours, model.HourSpend{float64(at.Unix()), d})
		}
		rows = append(rows, model.AuthStatus{History: []model.WindowHistory{h}, Spend: []model.FamilySpend{fam}})
	}
	return rows
}

func pool(seats, days int, v func(seat, day int) float64) [][]float64 {
	out := make([][]float64, seats)
	for s := range out {
		for d := range days {
			out[s] = append(out[s], v(s, d))
		}
	}
	return out
}

func rateOn(t *testing.T, rates []model.SpendRate, day int) float64 {
	t.Helper()
	if len(rates) != 1 || rates[0].Kind != model.WindowWeekly {
		t.Fatalf("rates = %+v, want one for the weekly window", rates)
	}
	want := float64(time.Date(2026, 9, 7+day, 0, 0, 0, 0, time.UTC).Unix())
	for _, d := range rates[0].Days {
		if d[0] == want {
			return d[1]
		}
	}
	t.Fatalf("no rate for day %d in %+v", day, rates[0].Days)
	return 0
}

func TestSpendRateIgnoresUseFromElsewhere(t *testing.T) {
	steady := func(int) float64 { return 0.001 }
	usd := pool(4, 10, func(s, d int) float64 { return 200 })
	// Half the seat-days also carry use this host never saw.
	other := pool(4, 10, func(s, d int) float64 { return float64((s+d)%2) * 0.3 })
	rates := LearnSpendRates(teach(steady, usd, other), time.Time{})
	for day := range 10 {
		if got := rateOn(t, rates, day); math.Abs(got-0.001) > 1e-9 {
			t.Errorf("day %d rate = %v, want 0.001", day, got)
		}
	}
}

func TestSpendRateFollowsAChangedLimit(t *testing.T) {
	usd := pool(4, 20, func(s, d int) float64 { return 200 })
	halved := func(day int) float64 {
		if day >= 10 {
			return 0.0005
		}
		return 0.001
	}
	rates := LearnSpendRates(teach(halved, usd, nil), time.Time{})
	for day, want := range map[int]float64{0: 0.001, 7: 0.001, 10: 0.0005, 19: 0.0005} {
		if got := rateOn(t, rates, day); math.Abs(got-want) > 1e-9 {
			t.Errorf("day %d rate = %v, want %v", day, got, want)
		}
	}
}

func TestSpendRateNeedsEnoughSeatDays(t *testing.T) {
	steady := func(int) float64 { return 0.001 }
	if got := LearnSpendRates(teach(steady, [][]float64{{200, 200}}, nil), time.Time{}); got != nil {
		t.Errorf("two seat-days taught %+v", got)
	}
	// A day's rise under 5 points is mostly rounding.
	if got := LearnSpendRates(teach(steady, pool(4, 10, func(int, int) float64 { return 40 }), nil), time.Time{}); got != nil {
		t.Errorf("4-point days taught %+v", got)
	}
}

// The day the ledger starts pairs a whole day's rise with part of its spend.
func TestSpendRateLeavesOutTheLedgersFirstDay(t *testing.T) {
	first := func(s, d int) float64 {
		if d == 0 {
			return 200
		}
		return 0
	}
	rows := teach(func(int) float64 { return 0.001 }, pool(4, 3, first), nil)
	start := time.Unix(int64(rows[0].Spend[0].Hours[0][0]), 0).UTC().Truncate(24 * time.Hour)
	if got := LearnSpendRates(rows, start); got == nil {
		t.Error("a whole first day taught nothing")
	}
	if got := LearnSpendRates(rows, start.Add(time.Hour)); got != nil {
		t.Errorf("a part first day taught %+v", got)
	}
}

// A day whose use is not all on record, and one on which the window filled,
// carry spend that raised nothing or was not read.
func TestSpendRateLeavesOutWhatItCannotRead(t *testing.T) {
	usd := pool(4, 10, func(int, int) float64 { return 200 })
	steady := func(int) float64 { return 0.001 }
	for name, spoil := range map[string]func(h *model.WindowHistory){
		"history starts mid-day": func(h *model.WindowHistory) {
			h.Cycles = h.Cycles[4:]
			c := &h.Cycles[0]
			c.Samples = append([]model.Sample{{At: c.Samples[0].At.Add(-time.Hour), Utilization: 0.1}}, c.Samples...)
		},
		"window full": func(h *model.WindowHistory) {
			s := h.Cycles[4].Samples[0]
			h.Cycles[4].Samples = []model.Sample{{At: s.At, Utilization: 0.92}, {At: s.At.Add(time.Hour), Utilization: 1}}
			h.Cycles[3].Samples = append(h.Cycles[3].Samples, model.Sample{At: s.At.Add(-time.Minute), Utilization: 0.9})
		},
		"estimated": func(h *model.WindowHistory) {
			h.Cycles[4].Samples[0].Utilization = 0.06
			h.Cycles[4].Estimated = true
		},
		"partly estimated": func(h *model.WindowHistory) {
			s := h.Cycles[4].Samples[0]
			h.Cycles = slices.Insert(h.Cycles, 4, model.Cycle{Estimated: true, Samples: []model.Sample{{At: s.At.Add(-time.Hour), Utilization: 0.12}}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			rows := teach(steady, usd, nil)
			for i := range rows {
				spoil(&rows[i].History[0])
			}
			for day, rate := range dayRises(rows[0].History[0]) {
				if day == time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC).Unix()/daySeconds {
					t.Errorf("the spoiled day counts %v", rate)
				}
			}
		})
	}
}
