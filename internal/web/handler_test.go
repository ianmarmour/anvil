package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ianmarmour/anvil/internal/store"
)

func TestReadingsAndAppleHealthSyncFlow(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if err := st.SetAdminPassword(ctx, "super-secret-pass"); err != nil {
		t.Fatalf("SetAdminPassword: %v", err)
	}
	u, err := st.CreateUser(ctx, store.User{
		Name:              "Ian",
		ShortName:         "IAN",
		HeightCM:          180,
		BirthDate:         "1990-01-01",
		Sex:               0,
		ReferenceWeightKG: 80,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	sc, err := st.UpsertScale(ctx, store.Scale{
		Label:  "Body Smart",
		Model:  "WBS13",
		MAC:    "A47EFA67DF9E",
		Secret: "0123456789abcdef",
	})
	if err != nil {
		t.Fatalf("UpsertScale: %v", err)
	}

	wVal := int64(82340)
	wUnit := -3
	ts := time.Now().Unix()
	_, _, err = st.StoreReadings(ctx, sc.ID, []store.ReadingInput{
		{
			ScaleID:      sc.ID,
			UserID:       &u.ID,
			Attribution:  "device",
			CandidateIDs: []int64{u.ID},
			Meastime:     ts,
			TimeQuality:  "trusted",
			WeightValue:  &wVal,
			WeightUnit:   &wUnit,
			MeasuresJSON: `[{"type":1,"value":82340,"unit":-3},{"type":5,"value":6784,"unit":-2},{"type":8,"value":14500,"unit":-3}]`,
			GroupJSON:    fmt.Sprintf(`{"meastime":%d,"measures":[{"type":1,"value":82340,"unit":-3},{"type":5,"value":6784,"unit":-2},{"type":8,"value":14500,"unit":-3}]}`, ts),
			PayloadHash:  "hash-weight",
		},
		{
			ScaleID:      sc.ID,
			UserID:       &u.ID,
			Attribution:  "device",
			CandidateIDs: []int64{u.ID},
			Meastime:     ts,
			TimeQuality:  "trusted",
			MeasuresJSON: `[{"type":11,"value":64,"unit":0}]`,
			GroupJSON:    fmt.Sprintf(`{"meastime":%d,"measures":[{"type":11,"value":64,"unit":0}]}`, ts),
			PayloadHash:  "hash-hr",
		},
	})
	if err != nil {
		t.Fatalf("StoreReadings: %v", err)
	}

	h := New(st, nil)

	// 1. Unauthorized must return 401
	req := httptest.NewRequest(http.MethodGet, "/api/users/IAN/health-sync/next?since=2026-01-01", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", rec.Code)
	}

	// 2. GET /api/users/IAN/health-sync/next returns numeric weight_kg and skips HR-only group
	req = httptest.NewRequest(http.MethodGet, "/api/users/IAN/health-sync/next?since=2026-01-01", nil)
	req.SetBasicAuth("reader", "super-secret-pass")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var nextResp struct {
		Reading *struct {
			ID             int64   `json:"id"`
			WeightKG       float64 `json:"weight_kg"`
			BodyFatPct     float64 `json:"body_fat_pct"`
			LeanBodyMassKG float64 `json:"lean_body_mass_kg"`
			BMI            float64 `json:"bmi"`
			HeartRateBPM   float64 `json:"heart_rate_bpm"`
			Date           string  `json:"date"`
		} `json:"reading"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &nextResp); err != nil {
		t.Fatalf("decode next response: %v", err)
	}
	if nextResp.Reading == nil || nextResp.Reading.WeightKG != 82.34 {
		t.Fatalf("unexpected health-sync next reading: %+v", nextResp.Reading)
	}
	if nextResp.Reading.BodyFatPct != 17.6 || nextResp.Reading.LeanBodyMassKG != 67.84 || nextResp.Reading.BMI != 25.4 || nextResp.Reading.HeartRateBPM != 64 {
		t.Fatalf("expected merged BIA + HR metrics in health-sync next, got %+v", nextResp.Reading)
	}

	// 3. POST /api/users/IAN/health-sync/ack
	req = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/users/IAN/health-sync/ack?reading_id=%d", nextResp.Reading.ID), nil)
	req.SetBasicAuth("reader", "super-secret-pass")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on ack, got %d", rec.Code)
	}

	// 4. Subsequent next returns reading: null
	req = httptest.NewRequest(http.MethodGet, "/api/users/IAN/health-sync/next?since=2026-01-01", nil)
	req.SetBasicAuth("reader", "super-secret-pass")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &nextResp); err != nil {
		t.Fatalf("decode empty next response: %v", err)
	}
	if nextResp.Reading != nil {
		t.Fatalf("expected nil reading after ack, got %+v", nextResp.Reading)
	}

	// 5. GET /api/users/IAN/readings returns both groups (weight+fat and HR)
	req = httptest.NewRequest(http.MethodGet, "/api/users/IAN/readings?since=2026-01-01&limit=10", nil)
	req.SetBasicAuth("reader", "super-secret-pass")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on readings, got %d", rec.Code)
	}
	var readResp struct {
		Readings []map[string]any `json:"readings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &readResp); err != nil {
		t.Fatalf("decode readings: %v", err)
	}
	if len(readResp.Readings) != 2 {
		t.Fatalf("expected 2 readings, got %d", len(readResp.Readings))
	}
}
