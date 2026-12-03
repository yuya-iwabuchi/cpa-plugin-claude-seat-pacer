package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// ceilingSource is a stubSource that takes ceilings.
type ceilingSource struct {
	stubSource
	set     map[string]float64
	cleared []string
}

func (s *ceilingSource) SetCeiling(authID string, level float64, now time.Time) (model.Ceiling, error) {
	s.set[authID] = level
	return model.Ceiling{AuthID: authID, Level: level, SetAt: now}, nil
}

func (s *ceilingSource) ClearCeiling(authID string, _ time.Time) bool {
	s.cleared = append(s.cleared, authID)
	return true
}

// The page names a seat by its published id, and the route sets the ceiling
// on the credential that id stands for, answering in published ids only.
func TestCeilingRouteResolvesThePublishedID(t *testing.T) {
	t.Parallel()
	src := &ceilingSource{stubSource: stubSource{status: idStatus()}, set: map[string]float64{}}
	h := testHandler(src)

	rec := post(h, "/api/ceiling?seat="+testID(seatAID)+"&level=85")
	if rec.Code != http.StatusOK || src.set[seatAID] != 0.85 {
		t.Fatalf("set: code %d, set %v, body %s", rec.Code, src.set, rec.Body)
	}
	if strings.Contains(rec.Body.String(), seatAID) {
		t.Errorf("ceiling response %s names the credential id", rec.Body)
	}
	var got struct {
		Seat    string         `json:"seat"`
		Ceiling *model.Ceiling `json:"ceiling"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Seat != testID(seatAID) || got.Ceiling == nil ||
		got.Ceiling.AuthID != testID(seatAID) || got.Ceiling.Level != 0.85 {
		t.Errorf("ceiling response = %s (%v), want the seat and its ceiling under the published id", rec.Body, err)
	}

	if rec := post(h, "/api/ceiling?seat="+testID(seatBID)+"&level=off"); rec.Code != http.StatusOK || len(src.cleared) != 1 || src.cleared[0] != seatBID {
		t.Errorf("clear: code %d, cleared %v", rec.Code, src.cleared)
	}
	for _, tc := range []struct {
		target string
		code   int
	}{
		{"/api/ceiling?seat=" + seatAID + "&level=90", http.StatusNotFound},
		{"/api/ceiling?level=90", http.StatusNotFound},
		{"/api/ceiling?seat=" + testID(seatAID) + "&level=9", http.StatusBadRequest},
		{"/api/ceiling?seat=" + testID(seatAID) + "&level=100", http.StatusBadRequest},
		{"/api/ceiling?seat=" + testID(seatAID) + "&level=0.9", http.StatusBadRequest},
		{"/api/ceiling?seat=" + testID(seatAID), http.StatusBadRequest},
	} {
		if rec := post(h, tc.target); rec.Code != tc.code {
			t.Errorf("POST %s: code %d, want %d", tc.target, rec.Code, tc.code)
		}
	}
	if len(src.set) != 1 {
		t.Errorf("a refused level reached the source: %v", src.set)
	}
	if rec := get(t, h, "/api/ceiling?seat="+testID(seatAID)+"&level=90"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: code %d, want 405", rec.Code)
	}
	if rec := post(testHandler(&stubSource{status: idStatus()}), "/api/ceiling?seat="+testID(seatAID)+"&level=90"); rec.Code != http.StatusNotImplemented {
		t.Errorf("a source that takes no ceilings: code %d, want 501", rec.Code)
	}
}
