package runtime_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// TestE2EHeldTopTierThroughRealHost runs a real CLIProxyAPI with one Claude
// seat on priority 10 and two on 9, sets the top seat's ceiling through the
// management route, and checks that the plugin paces the lower tier itself:
// a new and a bound conversation go to the seat furthest behind its plan, and
// the bound one stays there and goes back up once the ceiling is cleared.
//
//	CPA_SOURCE_DIR=/path/to/CLIProxyAPI GOTOOLCHAIN=auto go test ./internal/runtime -run TestE2EHeldTopTier -v
func TestE2EHeldTopTierThroughRealHost(t *testing.T) {
	hostSource := requireHostSource(t)

	const (
		pluginID = "claude-seat-pacer"
		modelID  = "claude-sonnet-4-6"
		top      = "claude-top.json"
		behind   = "claude-behind.json"
	)
	dir := t.TempDir()
	now := time.Now().UTC()
	fixture := &anthropicFixture{
		weeklyReset:  now.Add(3 * 24 * time.Hour).Truncate(time.Hour),
		sessionReset: now.Add(3 * time.Hour).Truncate(time.Minute),
		seats: map[string]*fixtureSeat{
			"e2e-token-top":    {weekly: 50},
			"e2e-token-ahead":  {weekly: 60},
			"e2e-token-behind": {weekly: 5},
		},
	}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	credentials := make(map[string]string, 3)
	for seat, priority := range map[string]int{"top": 10, "ahead": 9, "behind": 9} {
		credentials["claude-"+seat+".json"] = fmt.Sprintf(`{"type":"claude","email":"e2e-%s@example.com","access_token":"e2e-token-%s","refresh_token":"e2e-refresh","expired":"2099-01-01T00:00:00Z","priority":%d}`, seat, seat, priority)
	}
	host := startHost(t, hostOptions{
		hostSource:       hostSource,
		dir:              dir,
		pluginID:         pluginID,
		pluginPackage:    ".",
		pluginBuildDir:   filepath.Join("..", ".."),
		credentials:      credentials,
		proxyURL:         server.URL,
		serverBuildFlags: claudeBaseURLOverlay(t, hostSource, dir),
		serverEnv:        []string{"CPA_E2E_CLAUDE_BASE_URL=" + server.URL},
		pluginSettings: fmt.Sprintf(`      quota:
        poll-interval: 30s
        request-timeout: 2s
        persist-history: false
        usage-url: %q
`, server.URL+"/api/oauth/usage"),
		modelID:       modelID,
		clientTimeout: 15 * time.Second,
	})
	api := hostAPI{t: t, host: host, pluginID: pluginID}
	api.refresh()

	route := func(session, wantSeat, wantKind string) {
		t.Helper()
		if code := api.send(modelID, session); code != http.StatusOK {
			t.Errorf("%s = %d, want 200", session, code)
		}
		log := api.status().Decisions
		if len(log) == 0 {
			t.Fatalf("%s left no decision", session)
		}
		if d := log[0]; d.ChosenAuthID != wantSeat || d.Kind != wantKind {
			t.Errorf("%s: decision = %+v, want %s on %s", session, d, wantKind, wantSeat)
		}
	}

	var page model.Status
	if err := json.Unmarshal(api.managementDo(http.MethodGet, "/plugins/"+pluginID+"/page-status"), &page); err != nil {
		t.Fatal(err)
	}
	topID := ""
	for _, a := range page.Auths {
		if a.Priority == 10 {
			topID = a.AuthID
		}
	}
	if topID == "" {
		t.Fatalf("no seat on priority 10: %+v", page.Auths)
	}
	ceiling := "/plugins/" + pluginID + "/page-ceiling?window=seven_day&seat=" + url.QueryEscape(topID)

	route("aaaaaaaa-0000-4000-8000-000000000001", top, model.DecisionColdPick)
	api.managementDo(http.MethodPost, ceiling+"&level=40&span=cleared")
	route("aaaaaaaa-0000-4000-8000-000000000002", behind, model.DecisionColdPick)
	route("aaaaaaaa-0000-4000-8000-000000000001", behind, model.DecisionFailover)
	route("aaaaaaaa-0000-4000-8000-000000000001", behind, model.DecisionAffinityHit)
	api.managementDo(http.MethodPost, ceiling+"&level=off")
	route("aaaaaaaa-0000-4000-8000-000000000001", top, model.DecisionFailover)

	got := fixture.messagesByToken()
	if got["top"] != 2 || got["behind"] != 3 || got["ahead"] != 0 {
		t.Errorf("requests by seat = %v, want 2 on top, 3 on behind and none on ahead", got)
	}
}
