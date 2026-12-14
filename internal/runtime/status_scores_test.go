package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// TestScoresMatchTheStatusScores holds Scores to Status: for the same model
// and instant every row carries the score Status gives it, a seat the host
// holds on a recorded refusal, a boosted seat and a seat at its ceiling
// included, and none carries the history, bindings or login Status adds.
func TestScoresMatchTheStatusScores(t *testing.T) {
	tp := newTestPlugin(t, testConfigYAML)
	staleHoldFixture(t, tp)
	tp.host.resetErr = errors.New("auth not found for auth_index idx-a")
	if err := tp.refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if _, err := tp.Boost("claude-a.json", model.BoostHour, "", testNow); err != nil {
		t.Fatalf("boost: %v", err)
	}
	if _, err := tp.SetCeiling("claude-b.json", "five_hour", 0.5, "", nil, testNow); err != nil {
		t.Fatalf("ceiling: %v", err)
	}

	for _, modelID := range []string{"", fableModel, "claude-sonnet-4-6", "claude-opus-5"} {
		full := tp.Status(testNow, modelID)
		scores := tp.Scores(testNow, modelID)
		if scores.Model != full.Model || !reflect.DeepEqual(scores.Config, full.Config) || !scores.Now.Equal(full.Now) {
			t.Errorf("%q: scores for %q with %+v, want %q with %+v", modelID, scores.Model, scores.Config.Pace, full.Model, full.Config.Pace)
		}
		if len(scores.Auths) != len(full.Auths) {
			t.Fatalf("%q: %d rows, want %d", modelID, len(scores.Auths), len(full.Auths))
		}
		held, boosted, capped := false, false, false
		for i, row := range scores.Auths {
			want := full.Auths[i]
			if row.AuthID != want.AuthID || !reflect.DeepEqual(row.Score, want.Score) {
				t.Errorf("%q row %d: %s scored %+v, want %s scored %+v", modelID, i, row.AuthID, row.Score, want.AuthID, want.Score)
			}
			if row.History != nil || row.Login != nil || row.Bindings != 0 {
				t.Errorf("%q row %s carries history, login or bindings", modelID, row.AuthID)
			}
			held = held || row.HostHeldUntil != nil && row.Score.Reason == model.ReasonNotCandidate
			boosted = boosted || row.Score.Boosted
			capped = capped || row.Ceiling != nil
		}
		if !held || !boosted || !capped {
			t.Errorf("%q: held %v, boosted %v, at a ceiling %v; want a seat of each", modelID, held, boosted, capped)
		}
		if scores.Decisions != nil || scores.Bindings != nil || scores.Warnings != nil {
			t.Errorf("%q: scores carry decisions, bindings or warnings", modelID)
		}
	}
}

// BenchmarkFamilyScores measures scoring one more request family for the
// status page over six seats the host holds in a cooldown, each holding nine
// days of minute readings on two windows.
func BenchmarkFamilyScores(b *testing.B) {
	p := New(Options{Now: func() time.Time { return testNow }, HistoryFile: filepath.Join(b.TempDir(), "history.json")})
	const minutes = 9 * 24 * 60
	for s := range 6 {
		id := "claude-" + strconv.Itoa(s) + ".json"
		p.auths = append(p.auths, HostAuthFileEntry{ID: id, AuthIndex: "idx-" + id, Name: id, Provider: "claude", Status: "active", Unavailable: true, NextRetryAfter: testNow.Add(time.Hour)})
		for i := range minutes {
			at := testNow.Add(time.Duration(i-minutes) * time.Minute)
			p.quota.MergeHeaders(id, []model.Window{
				{Kind: model.WindowWeekly, Utilization: float64(i) / (2 * minutes), ResetsAt: testNow.Add(2 * 24 * time.Hour)},
				{Kind: model.WindowSession, Utilization: float64(i%300) / 300, ResetsAt: at.Truncate(5 * time.Hour).Add(5 * time.Hour)},
			}, at)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		p.Scores(testNow, "claude-sonnet-4-6")
	}
}
