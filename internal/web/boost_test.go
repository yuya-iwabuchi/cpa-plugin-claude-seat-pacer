package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/runtime"
)

// boostSource is a stubSource that takes boosts, reading their family as the
// plugin does.
type boostSource struct {
	stubSource
	boosted map[string]string
	// families is the family each credential's last boost covers.
	families map[string]string
	cleared  []string
}

func (s *boostSource) Boost(authID, span, family string, now time.Time) (model.Boost, error) {
	if span == "bad" {
		return model.Boost{}, errors.New("unknown boost span")
	}
	family, err := runtime.BoostFamily(family)
	if err != nil {
		return model.Boost{}, err
	}
	s.boosted[authID] = span
	if s.families == nil {
		s.families = map[string]string{}
	}
	s.families[authID] = family
	return model.Boost{AuthID: authID, Span: span, SetAt: now, Family: family}, nil
}

func (s *boostSource) Unboost(authID string, want *time.Time, _ time.Time) (bool, error) {
	if want != nil && want.Equal(staleEnd) {
		return false, model.ErrBoostEndChanged
	}
	s.cleared = append(s.cleared, authID)
	return true, nil
}

func post(h http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, target, nil))
	return rec
}

// The page names a seat by its published id, and the route boosts the
// credential that id stands for, answering in published ids only.
func TestBoostRouteResolvesThePublishedID(t *testing.T) {
	t.Parallel()
	src := &boostSource{stubSource: stubSource{status: idStatus()}, boosted: map[string]string{}}
	h := testHandler(src)

	rec := post(h, "/api/boost?seat="+testID(seatAID)+"&span=4h")
	if rec.Code != http.StatusOK || src.boosted[seatAID] != "4h" {
		t.Fatalf("boost: code %d, boosted %v, body %s", rec.Code, src.boosted, rec.Body)
	}
	if strings.Contains(rec.Body.String(), seatAID) {
		t.Errorf("boost response %s names the credential id", rec.Body)
	}
	var got struct {
		Seat  string       `json:"seat"`
		Boost *model.Boost `json:"boost"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Seat != testID(seatAID) || got.Boost == nil || got.Boost.AuthID != testID(seatAID) {
		t.Errorf("boost response = %s (%v), want the seat and its boost under the published id", rec.Body, err)
	}

	if rec := post(h, "/api/boost?seat="+testID(seatBID)+"&span=off"); rec.Code != http.StatusOK || len(src.cleared) != 1 || src.cleared[0] != seatBID {
		t.Errorf("clear: code %d, cleared %v", rec.Code, src.cleared)
	}
	for _, tc := range []struct {
		target string
		code   int
	}{
		{"/api/boost?seat=" + seatAID + "&span=1h", http.StatusNotFound},
		{"/api/boost?span=1h", http.StatusNotFound},
		{"/api/boost?seat=" + testID(seatAID) + "&span=bad", http.StatusBadRequest},
	} {
		if rec := post(h, tc.target); rec.Code != tc.code {
			t.Errorf("POST %s: code %d, want %d", tc.target, rec.Code, tc.code)
		}
	}
	if rec := get(t, h, "/api/boost?seat="+testID(seatAID)+"&span=1h"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: code %d, want 405", rec.Code)
	}
	if rec := post(testHandler(&stubSource{status: idStatus()}), "/api/boost?seat="+testID(seatAID)+"&span=1h"); rec.Code != http.StatusNotImplemented {
		t.Errorf("a source that takes no boosts: code %d, want 501", rec.Code)
	}
}

// The route passes &family= to the Source: absent or empty boosts the seat
// for every model, a family the plugin names, in any case, boosts it for that
// family alone, and any other family is refused with 400 and boosts nothing.
func TestBoostRouteTakesAFamily(t *testing.T) {
	t.Parallel()
	seat := "/api/boost?seat=" + testID(seatAID) + "&span=1h"
	for _, tc := range []struct {
		name, query string
		code        int
		want        string
	}{
		{"absent", "", http.StatusOK, ""},
		{"empty", "&family=", http.StatusOK, ""},
		{"as spelled", "&family=Fable", http.StatusOK, model.FamilyFable},
		{"case folded", "&family=fable", http.StatusOK, model.FamilyFable},
		{"unknown", "&family=Gpt", http.StatusBadRequest, ""},
		{"part of a name", "&family=Fab", http.StatusBadRequest, ""},
	} {
		src := &boostSource{stubSource: stubSource{status: idStatus()}, boosted: map[string]string{}}
		rec := post(testHandler(src), seat+tc.query)
		if rec.Code != tc.code {
			t.Errorf("%s: code %d, want %d, body %s", tc.name, rec.Code, tc.code, rec.Body)
			continue
		}
		if tc.code != http.StatusOK {
			if len(src.boosted) != 0 {
				t.Errorf("%s: boosted %v, want nothing", tc.name, src.boosted)
			}
			continue
		}
		var got struct {
			Boost *model.Boost `json:"boost"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Boost == nil || got.Boost.Family != tc.want || src.families[seatAID] != tc.want {
			t.Errorf("%s: response %s (%v), source family %q; want family %q", tc.name, rec.Body, err, src.families[seatAID], tc.want)
		}
	}
	src := &boostSource{stubSource: stubSource{status: idStatus()}, boosted: map[string]string{}}
	rec := post(testHandler(src), "/api/boost?seat="+testID(seatAID)+"&span=off&until=none&family=Fable")
	if rec.Code != http.StatusBadRequest || len(src.cleared) != 0 {
		t.Errorf("off with a family: code %d, cleared %v; want 400 and nothing cleared", rec.Code, src.cleared)
	}
}
