package web

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// familySource scores every seat with the model it was asked for as the
// score's reason, so a response shows which model scored which family.
type familySource struct {
	status model.Status
	asked  []string
}

func (s *familySource) Status(_ time.Time, modelID string) model.Status {
	s.asked = append(s.asked, modelID)
	st := s.status
	st.Model = modelID
	st.Auths = append([]model.AuthStatus(nil), s.status.Auths...)
	for i := range st.Auths {
		st.Auths[i].Score.AuthID = st.Auths[i].AuthID
		st.Auths[i].Score.Reason = modelID
	}
	return st
}

// scoringSource is a familySource that also scores a family without a whole
// status, recording each model it scored that way.
type scoringSource struct {
	familySource
	scored []string
}

func (s *scoringSource) Scores(now time.Time, modelID string) model.Status {
	s.scored = append(s.scored, modelID)
	st := s.familySource.Status(now, modelID)
	s.familySource.asked = s.familySource.asked[:len(s.familySource.asked)-1]
	st.Decisions, st.Bindings = nil, nil
	for i := range st.Auths {
		st.Auths[i].History = nil
	}
	return st
}

// previewScoringSource is a scoringSource that can preview drafts too.
type previewScoringSource struct {
	scoringSource
}

func (s *previewScoringSource) Preview(now time.Time, modelID string, draft model.PaceConfig) model.Status {
	st := s.familySource.Status(now, modelID)
	st.Config.Pace = draft
	return st
}

// TestPageStatusScoresFamiliesWithoutAWholeStatus covers a Source that
// scores a family on its own: the page's own model gets the whole status,
// every other family only its scores, with the same scores a whole status
// gives; a preview scores every family against the draft through Preview.
func TestPageStatusScoresFamiliesWithoutAWholeStatus(t *testing.T) {
	plain := pageFixture()
	want, _ := pageGet(t, plain, url.Values{"model": {"claude-standard"}, "family": {"claude-fable-5-2"}})

	src := &scoringSource{familySource: *pageFixture()}
	got, _ := pageGet(t, src, url.Values{"model": {"claude-standard"}, "family": {"claude-fable-5-2"}})
	if len(src.asked) != 1 || src.asked[0] != "claude-standard" || len(src.scored) != 1 || src.scored[0] != "claude-fable-5-2" {
		t.Errorf("whole statuses for %v and scores for %v, want claude-standard and claude-fable-5-2", src.asked, src.scored)
	}
	g, _ := json.Marshal(got.Families)
	w, _ := json.Marshal(want.Families)
	if string(g) != string(w) {
		t.Errorf("families = %s, want %s", g, w)
	}

	preview := &previewScoringSource{scoringSource{familySource: *pageFixture()}}
	pageGet(t, preview, url.Values{"model": {"claude-standard"}, "family": {"claude-fable-5-2"}, "preview": {`{"shape":"linear"}`}})
	if len(preview.scored) != 0 {
		t.Errorf("a preview scored %v without the draft", preview.scored)
	}
}

func historyAt(start time.Time, utils ...float64) []model.WindowHistory {
	samples := make([]model.Sample, len(utils))
	for i, u := range utils {
		samples[i] = model.Sample{At: start.Add(time.Duration(i) * time.Minute), Utilization: u}
	}
	return []model.WindowHistory{{Kind: model.WindowWeekly, Cycles: []model.Cycle{{ResetsAt: start.Add(48 * time.Hour), Samples: samples}}}}
}

func pageFixture() *familySource {
	base := time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC)
	return &familySource{status: model.Status{
		Now: base,
		Auths: []model.AuthStatus{
			{AuthID: "seat-a@example.com", History: historyAt(base, 0.1, 0.2), Spend: spendAt(base, 2.5)},
			{AuthID: "seat-b@example.com", History: historyAt(base, 0.5)},
		},
		Decisions: []model.Decision{
			{At: base.Add(3 * time.Second), Model: "claude-opus-5-5", Kind: "affinity-hit", ChosenAuthID: "seat-a@example.com"},
			{At: base.Add(2 * time.Second), Model: "claude-opus-5-5", Kind: "affinity-hit", ChosenAuthID: "seat-b@example.com"},
			{At: base.Add(1 * time.Second), Model: "claude-fable-5-2", Kind: "new", ChosenAuthID: "seat-a@example.com"},
		},
	}}
}

type pageAnswer struct {
	Auths []struct {
		AuthID      string                `json:"auth_id"`
		History     []model.WindowHistory `json:"history"`
		HistoryTag  string                `json:"history_tag"`
		HistorySame bool                  `json:"history_same"`
		Spend       []model.FamilySpend   `json:"spend"`
		Score       model.Score           `json:"score"`
	} `json:"auths"`
	Decisions      []model.Decision `json:"decisions"`
	DecisionsAfter string           `json:"decisions_after"`
	DecisionsTotal int              `json:"decisions_total"`
	Families       []pageFamily     `json:"families"`
}

func pageGet(t *testing.T, src Source, query url.Values) (pageAnswer, []byte) {
	t.Helper()
	rec := get(t, testHandler(src), "/api/status?"+query.Encode())
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var out pageAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out, rec.Body.Bytes()
}

func spendAt(at time.Time, usd float64) []model.FamilySpend {
	return []model.FamilySpend{{Family: model.FamilyOpus, Hours: []model.HourSpend{{float64(at.Unix()), usd}}}}
}

// Spend that lands in a finished hour resends the seat, whose recorded use
// has not moved.
func TestPageStatusResendsASeatWhoseSpendChanged(t *testing.T) {
	src := pageFixture()
	first, _ := pageGet(t, src, url.Values{"model": {"claude-standard"}})
	held := url.Values{"model": {"claude-standard"}, "have_history": {first.Auths[0].AuthID + "." + first.Auths[0].HistoryTag}}
	same, _ := pageGet(t, src, held)
	if !same.Auths[0].HistorySame || same.Auths[0].Spend != nil {
		t.Errorf("unchanged seat: same %v spend %v, want neither history nor spend sent", same.Auths[0].HistorySame, same.Auths[0].Spend)
	}
	src.status.Auths[0].Spend = spendAt(src.status.Now, 3)
	moved, _ := pageGet(t, src, held)
	if moved.Auths[0].HistorySame || len(moved.Auths[0].Spend) != 1 {
		t.Errorf("seat with new spend: same %v spend %v, want it sent", moved.Auths[0].HistorySame, moved.Auths[0].Spend)
	}
}

func TestPageStatusScoresAskedFamiliesInOneAnswer(t *testing.T) {
	src := pageFixture()
	got, _ := pageGet(t, src, url.Values{"model": {"claude-standard"}, "family": {"claude-fable-5-2", "claude-standard", "", "claude-fable-5-2"}})
	if len(got.Families) != 1 || got.Families[0].Model != "claude-fable-5-2" {
		t.Fatalf("families = %+v, want one for claude-fable-5-2", got.Families)
	}
	for i, s := range got.Families[0].Scores {
		if s.AuthID != got.Auths[i].AuthID {
			t.Errorf("family score %d names %q, want the published id %q", i, s.AuthID, got.Auths[i].AuthID)
		}
		if s.Reason != "claude-fable-5-2" {
			t.Errorf("family score %d reason %q, want it scored for claude-fable-5-2", i, s.Reason)
		}
	}
	if got.Auths[0].Score.Reason != "claude-standard" {
		t.Errorf("own score reason %q, want claude-standard", got.Auths[0].Score.Reason)
	}
	if want := []string{"claude-standard", "claude-fable-5-2"}; len(src.asked) != 2 || src.asked[0] != want[0] || src.asked[1] != want[1] {
		t.Errorf("statuses built for %v, want %v", src.asked, want)
	}
}

func TestPageStatusLeavesOutHeldHistoryAndDecisions(t *testing.T) {
	src := pageFixture()
	first, _ := pageGet(t, src, url.Values{"model": {"claude-standard"}})
	if first.DecisionsAfter != "" || len(first.Decisions) != 3 || first.DecisionsTotal != 3 {
		t.Fatalf("first answer decisions %d after %q total %d, want the whole log", len(first.Decisions), first.DecisionsAfter, first.DecisionsTotal)
	}
	for _, a := range first.Auths {
		if a.HistorySame || len(a.History) == 0 || a.HistoryTag == "" {
			t.Fatalf("first answer seat %s: same %v history %d tag %q, want it whole and tagged", a.AuthID, a.HistorySame, len(a.History), a.HistoryTag)
		}
	}

	// Seat b's history grows and one decision lands.
	base := src.status.Now
	src.status.Auths[1].History = historyAt(base, 0.5, 0.6)
	src.status.Decisions = append([]model.Decision{{At: base.Add(4 * time.Second), Model: "claude-opus-5-5", Kind: "new", ChosenAuthID: "seat-b@example.com"}}, src.status.Decisions...)

	have := first.Auths[0].AuthID + "." + first.Auths[0].HistoryTag + "," + first.Auths[1].AuthID + "." + first.Auths[1].HistoryTag
	after := first.Decisions[0].At.Format(time.RFC3339Nano)
	next, _ := pageGet(t, src, url.Values{"model": {"claude-standard"}, "have_history": {have}, "decisions_after": {after}})
	if !next.Auths[0].HistorySame || next.Auths[0].History != nil {
		t.Errorf("unchanged seat: same %v history %v, want it left out", next.Auths[0].HistorySame, next.Auths[0].History)
	}
	if next.Auths[1].HistorySame || len(next.Auths[1].History) == 0 || next.Auths[1].HistoryTag == first.Auths[1].HistoryTag {
		t.Errorf("changed seat: same %v history %d tag %q, want it sent under a new tag", next.Auths[1].HistorySame, len(next.Auths[1].History), next.Auths[1].HistoryTag)
	}
	if next.DecisionsAfter != after || len(next.Decisions) != 1 || next.DecisionsTotal != 4 {
		t.Errorf("decisions %d after %q total %d, want the one new entry after %q of 4", len(next.Decisions), next.DecisionsAfter, next.DecisionsTotal, after)
	}

	// Two decisions land at the instant of the page's newest one: the route
	// sends both, and only them, when the page says it holds one there.
	at := first.Decisions[0].At
	src.status.Decisions = append([]model.Decision{
		{At: at, Model: "claude-opus-5-5", Kind: "new", ChosenAuthID: "seat-a@example.com"},
		{At: at, Model: "claude-opus-5-5", Kind: "new", ChosenAuthID: "seat-b@example.com"},
	}, src.status.Decisions...)
	tied, _ := pageGet(t, src, url.Values{"model": {"claude-standard"}, "decisions_after": {after}, "decisions_held": {"1"}})
	if tied.DecisionsAfter != after || len(tied.Decisions) != 3 || tied.DecisionsTotal != 6 {
		t.Errorf("same-instant decisions: %d after %q total %d, want the 3 entries above the held one of 6", len(tied.Decisions), tied.DecisionsAfter, tied.DecisionsTotal)
	}
	if over, _ := pageGet(t, src, url.Values{"model": {"claude-standard"}, "decisions_after": {after}, "decisions_held": {"4"}}); over.DecisionsAfter != "" || len(over.Decisions) != 6 {
		t.Errorf("held past what the log has at the instant: %d decisions after %q, want the whole log", len(over.Decisions), over.DecisionsAfter)
	}

	// A cursor the log no longer holds gets the whole log.
	gone := base.Add(-time.Hour).Format(time.RFC3339Nano)
	whole, _ := pageGet(t, src, url.Values{"model": {"claude-standard"}, "decisions_after": {gone}})
	if whole.DecisionsAfter != "" || len(whole.Decisions) != 6 {
		t.Errorf("unknown cursor: %d decisions after %q, want the whole log", len(whole.Decisions), whole.DecisionsAfter)
	}
}

// TestPageMergesWhatTheRouteLeftOut runs the page's own heldQuery, mergeHeld
// and familyResults against the route: the merged answer to a request naming
// what the page held equals the whole answer.
func TestPageMergesWhatTheRouteLeftOut(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	src := pageFixture()
	_, priorBody := pageGet(t, src, url.Values{"model": {"claude-standard"}})

	base := src.status.Now
	src.status.Auths[1].History = historyAt(base, 0.5, 0.7)
	src.status.Decisions = append([]model.Decision{{At: base.Add(5 * time.Second), Model: "claude-opus-5-5", Kind: "new", ChosenAuthID: "seat-a@example.com"}}, src.status.Decisions[:2]...)

	dir := t.TempDir()
	run := func(script string) []byte {
		t.Helper()
		file := filepath.Join(dir, "merge.js")
		src := pageFunctions(t, "heldQuery", "mergeHeld", "familyResults") + script
		if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(node, file).CombinedOutput()
		if err != nil {
			t.Fatalf("node: %v\n%s", err, out)
		}
		return out
	}
	if err := os.WriteFile(filepath.Join(dir, "prior.json"), priorBody, 0o600); err != nil {
		t.Fatal(err)
	}
	query := string(run(`var prior = JSON.parse(require("fs").readFileSync(` + jsString(filepath.Join(dir, "prior.json")) + `, "utf8"));
process.stdout.write(heldQuery(prior));`))
	values, err := url.ParseQuery("model=claude-standard&family=claude-fable-5-2" + query)
	if err != nil {
		t.Fatal(err)
	}
	_, nextBody := pageGet(t, src, values)
	if err := os.WriteFile(filepath.Join(dir, "next.json"), nextBody, 0o600); err != nil {
		t.Fatal(err)
	}
	merged := run(`var fs = require("fs");
var prior = JSON.parse(fs.readFileSync(` + jsString(filepath.Join(dir, "prior.json")) + `, "utf8"));
var next = mergeHeld(JSON.parse(fs.readFileSync(` + jsString(filepath.Join(dir, "next.json")) + `, "utf8")), prior);
var fams = familyResults(next, { "claude-fable-5-2": "Fable" });
process.stdout.write(JSON.stringify({ auths: next.auths, decisions: next.decisions, fams: fams }));`)

	var got struct {
		Auths []struct {
			AuthID  string                `json:"auth_id"`
			History []model.WindowHistory `json:"history"`
			Spend   []model.FamilySpend   `json:"spend"`
		} `json:"auths"`
		Decisions []model.Decision `json:"decisions"`
		Fams      []struct {
			Fam  string `json:"fam"`
			Data struct {
				Auths []struct {
					AuthID string      `json:"auth_id"`
					Score  model.Score `json:"score"`
				} `json:"auths"`
			} `json:"data"`
		} `json:"fams"`
	}
	if err := json.Unmarshal(merged, &got); err != nil {
		t.Fatalf("merged %s: %v", merged, err)
	}
	want, _ := pageGet(t, src, url.Values{"model": {"claude-standard"}})
	for i, a := range want.Auths {
		g, _ := json.Marshal(got.Auths[i].History)
		w, _ := json.Marshal(a.History)
		if string(g) != string(w) {
			t.Errorf("seat %s merged history %s, want %s", a.AuthID, g, w)
		}
		g, _ = json.Marshal(got.Auths[i].Spend)
		w, _ = json.Marshal(a.Spend)
		if string(g) != string(w) {
			t.Errorf("seat %s merged spend %s, want %s", a.AuthID, g, w)
		}
	}
	g, _ := json.Marshal(got.Decisions)
	w, _ := json.Marshal(want.Decisions)
	if string(g) != string(w) {
		t.Errorf("merged decisions %s, want %s", g, w)
	}
	if len(got.Fams) != 1 || got.Fams[0].Fam != "Fable" || len(got.Fams[0].Data.Auths) != 2 || got.Fams[0].Data.Auths[0].Score.Reason != "claude-fable-5-2" {
		t.Errorf("family results %+v, want Fable's scores for both seats", got.Fams)
	}
}

// A kept decision's note naming a seat that only a left-out older entry
// names is still published under the key.
func TestPageStatusPublishesIdsOnlyLeftOutDecisionsName(t *testing.T) {
	src := pageFixture()
	base := src.status.Now
	gone := "seat-z@example.com-acme.json"
	src.status.Decisions = []model.Decision{
		{At: base.Add(2 * time.Second), Model: "claude-opus-5-5", Kind: "new", ChosenAuthID: "seat-a@example.com", Note: "retry after " + gone},
		{At: base.Add(time.Second), Model: "claude-opus-5-5", Kind: "new", ChosenAuthID: gone},
	}
	_, body := pageGet(t, src, url.Values{"model": {"claude-standard"}, "decisions_after": {base.Add(time.Second).Format(time.RFC3339Nano)}, "decisions_held": {"1"}})
	if strings.Contains(string(body), "acme") || strings.Contains(string(body), "seat-z") {
		t.Errorf("the answer names the left-out seat: %s", body)
	}
}

func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
