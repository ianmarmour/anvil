package scaleapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ianmarmour/anvil/internal/store"
)

func postForm(t *testing.T, h http.Handler, path string, values url.Values) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode JSON from %s (%d): %v (raw=%s)", path, rec.Code, err, rec.Body.String())
	}
	return rec.Code, body
}

func TestWBS13FullSyncFlow(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	user, err := st.CreateUser(ctx, store.User{
		Name:              "Ian",
		ShortName:         "IAN",
		HeightCM:          180,
		BirthDate:         "1990-05-15",
		Sex:               0,
		ReferenceWeightKG: 80.0,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	const rawMAC = "a4:7e:fa:67:df:9e"
	const secret = "0123456789abcdef"
	_, err = st.UpsertScale(ctx, store.Scale{
		Label:             "Body Smart",
		Model:             "WBS13",
		MAC:               rawMAC,
		Secret:            secret,
		FirmwareVersion:   103,
		BootloaderVersion: 2,
		TimeZone:          "America/Los_Angeles",
	})
	if err != nil {
		t.Fatalf("UpsertScale: %v", err)
	}

	h := New(st, nil)

	// 1. /once probe & get
	code, resp := postForm(t, h, "/once", url.Values{"action": {"probe"}})
	if code != 200 || resp["status"].(float64) != 0 {
		t.Fatalf("/once probe failed: %d %+v", code, resp)
	}
	code, resp = postForm(t, h, "/once", url.Values{"action": {"get"}})
	if code != 200 {
		t.Fatalf("/once get failed: %d %+v", code, resp)
	}
	nonce := resp["body"].(map[string]any)["once"].(string)

	// 2. /session new
	hash := sha256Hex(rawMAC + ":" + secret + ":" + nonce)
	sessReq := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(url.Values{
		"action":     {"new"},
		"auth":       {rawMAC},
		"hash":       {hash},
		"hashmethod": {"sha256"},
		"currentfw":  {"103"},
	}.Encode()))
	sessReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	sessRec := httptest.NewRecorder()
	h.ServeHTTP(sessRec, sessReq)
	code = sessRec.Code
	rawSess := strings.TrimSpace(sessRec.Body.String())
	if err := json.Unmarshal(sessRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode /session JSON: %v (raw=%s)", err, rawSess)
	}
	if code != 200 || resp["status"].(float64) != 0 {
		t.Fatalf("/session new failed: %d %+v", code, resp)
	}
	if !strings.HasPrefix(rawSess, `{"status":0,"body":{"sessionid":`) {
		t.Fatalf("/session wire JSON order mismatch: %s", rawSess)
	}
	sBody := resp["body"].(map[string]any)
	sid := sBody["sessionid"].(string)
	users := sBody["sp"].(map[string]any)["users"].([]any)
	if len(users) != 1 || users[0].(map[string]any)["cs"].(string) != "2,1,3" {
		t.Fatalf("unexpected roster in session reply: %+v", users)
	}

	// 3. /v2/screen, /v2/summary, /v2/measure, /v2/feature
	for _, tc := range []struct {
		path string
		form url.Values
	}{
		{"/v2/summary", url.Values{"action": {"getforscale"}, "sessionid": {sid}}},
		{"/v2/screen", url.Values{"action": {"getbydeviceid"}, "sessionid": {sid}}},
		{"/v2/measure", url.Values{"action": {"getlastupdate"}, "objects": {"devices"}, "sessionid": {sid}}},
		{"/v2/feature", url.Values{"action": {"getbydevice"}, "sessionid": {sid}}},
	} {
		code, resp = postForm(t, h, tc.path, tc.form)
		if code != 200 || resp["status"].(float64) != 0 {
			t.Fatalf("%s failed: %d %+v", tc.path, code, resp)
		}
	}

	// Verify exact JSON field order on /v2/screen: WBS13's streaming parser
	// drops screens if "screens" precedes "userid" in the wire JSON.
	screenReq := httptest.NewRequest(http.MethodPost, "/v2/screen", strings.NewReader(url.Values{
		"action":    {"getbydeviceid"},
		"sessionid": {sid},
	}.Encode()))
	screenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	screenRec := httptest.NewRecorder()
	h.ServeHTTP(screenRec, screenReq)
	rawScreen := strings.TrimSpace(screenRec.Body.String())
	wantScreen := `{"status":0,"body":{"device":[],"user":[{"userid":1,"screens":[{"id":2,"src":1,"embid":2,"rk":1},{"id":1,"src":1,"embid":1,"rk":2},{"id":3,"src":1,"embid":3,"rk":3}]}]}}`
	if rawScreen != wantScreen {
		t.Fatalf("/v2/screen wire JSON order mismatch:\ngot:  %s\nwant: %s", rawScreen, wantScreen)
	}

	// 4. /measure batchstore (WBS13 two-group payload: weight+BIA and separate HR)
	ts := time.Now().Unix()
	measureGrps, _ := json.Marshal(map[string]any{
		"measuregrps": []map[string]any{
			{
				"meastime": ts,
				"algo":     3,
				"measures": []map[string]any{
					{"type": 1, "value": 81250, "unit": -3},
					{"type": 8, "value": 15200, "unit": -3, "position": 6},
					{"type": 76, "value": 62500, "unit": -3, "position": 6},
				},
			},
			{
				"meastime": ts,
				"measures": []map[string]any{
					{"type": 11, "value": 62, "unit": 0},
				},
			},
		},
	})
	measureForm := url.Values{
		"action":       {"batchstore"},
		"sessionid":    {sid},
		"macaddress":   {rawMAC},
		"userid":       {strconv.FormatInt(user.ID, 10)},
		"devtype":      {"1"},
		"category":     {"1"},
		"attribstatus": {"0"},
		"measuregrps":  {string(measureGrps)},
	}
	code, resp = postForm(t, h, "/measure", measureForm)
	if code != 200 || resp["status"].(float64) != 0 {
		t.Fatalf("/measure failed: %d %+v", code, resp)
	}
	// Duplicate retry must be idempotent.
	code, resp = postForm(t, h, "/measure", measureForm)
	if code != 200 || resp["status"].(float64) != 0 {
		t.Fatalf("/measure retry failed: %d %+v", code, resp)
	}

	// 5. /session delete
	code, resp = postForm(t, h, "/session", url.Values{"action": {"delete"}, "sessionid": {sid}})
	if code != 200 || resp["status"].(float64) != 0 {
		t.Fatalf("/session delete failed: %d %+v", code, resp)
	}

	// Verify both groups stored, deduplicated, and reference weight updated.
	readings, err := st.Readings(ctx, store.ReadingFilter{UserID: &user.ID})
	if err != nil {
		t.Fatalf("Readings: %v", err)
	}
	if len(readings) != 2 {
		t.Fatalf("expected 2 stored groups (weight+BIA and HR), got %d", len(readings))
	}
	updatedUser, err := st.UserByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if updatedUser.ReferenceWeightKG != 81.25 {
		t.Fatalf("expected reference weight updated to 81.25, got %v", updatedUser.ReferenceWeightKG)
	}
}
