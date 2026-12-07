// Package scaleapi implements the Withings WBS13 Wi-Fi HTTP synchronization API.
package scaleapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ianmarmour/anvil/internal/store"
	"github.com/ianmarmour/anvil/internal/tz"
)

const (
	maxBodyBytes = 128 * 1024
	nonceTTL     = 120 * time.Second
	sessionTTL   = 3600 * time.Second
)

// Store defines the persistence operations required by the scale sync API.
type Store interface {
	IssueChallenge(ctx context.Context, ttl time.Duration) (string, error)
	ActiveChallenges(ctx context.Context, ttl time.Duration) ([]string, error)
	ScaleByMAC(ctx context.Context, mac string) (*store.Scale, error)
	OpenDeviceSession(ctx context.Context, scaleID int64, nonce string, reportedFW int, ttl time.Duration) (string, error)
	DeviceSessionScale(ctx context.Context, token string) (*store.Scale, error)
	CloseDeviceSession(ctx context.Context, token string) error
	RosterUsers(ctx context.Context, scaleID int64) ([]store.User, error)
	UserByID(ctx context.Context, id int64) (*store.User, error)
	StoreReadings(ctx context.Context, scaleID int64, items []store.ReadingInput) (int, int, error)
	StoreEvent(ctx context.Context, scaleID int64, eventType int, epoch int64, userID *int64, dataJSON, payloadHash string) error
	LogAudit(ctx context.Context, scaleID *int64, endpoint, outcome, detail string) error
}

// Handler serves Withings scale HTTP sync endpoints.
type Handler struct {
	store Store
	log   *slog.Logger
}

// New constructs a scale API HTTP handler.
func New(s Store, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{store: s, log: logger}
}

// Handles reports whether r targets a Withings scale sync endpoint.
func Handles(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	switch r.URL.Path {
	case "/once", "/cgi-bin/once",
		"/session", "/cgi-bin/session",
		"/measure", "/cgi-bin/measure",
		"/v2/screen", "/v2/summary", "/v2/weather",
		"/v2/event", "/v2/measure", "/v2/feature":
		return true
	default:
		return false
	}
}

type statusResponse struct {
	Status int    `json:"status"`
	Body   any    `json:"body,omitempty"`
	Error  string `json:"error,omitempty"`
}

type onceBody struct {
	Once string `json:"once"`
}

type sessionSYP struct {
	UTC int64 `json:"utc"`
}

type sessionIND struct {
	STP int `json:"stp"`
	FM  int `json:"fm"`
	WS  int `json:"ws"`
}

type sessionSP struct {
	Users []rosterUser `json:"users"`
}

type sessionBody struct {
	SessionID string     `json:"sessionid"`
	SYP       sessionSYP `json:"syp"`
	CTP       tz.Triplet `json:"ctp"`
	IND       sessionIND `json:"ind"`
	SP        sessionSP  `json:"sp"`
}

type screenContentBody struct {
	UserScreens []any `json:"user_screens"`
}

type screenEntry struct {
	ID    int `json:"id"`
	Src   int `json:"src"`
	EmbID int `json:"embid"`
	Rk    int `json:"rk"`
}

type userScreenList struct {
	UserID  int64         `json:"userid"`
	Screens []screenEntry `json:"screens"`
}

type screenListBody struct {
	Device []any            `json:"device"`
	User   []userScreenList `json:"user"`
}

type v2MeasureBody struct {
	Devices []any `json:"devices"`
}

type featureBody struct {
	DeviceFeatures []any `json:"device_features"`
	UserFeatures   []any `json:"user_features"`
}

// ServeHTTP dispatches scale protocol requests.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !Handles(r) {
		http.NotFound(w, r)
		return
	}
	params, status, err := parseParams(r)
	if err != nil {
		writeJSON(w, status, statusResponse{Status: status, Error: err.Error()})
		return
	}

	base := strings.TrimPrefix(r.URL.Path, "/cgi-bin")
	switch base {
	case "/once":
		h.handleOnce(w, r, params)
	case "/session":
		h.handleSession(w, r, params)
	case "/measure":
		h.handleMeasure(w, r, params)
	case "/v2/screen":
		h.handleScreen(w, r, params)
	case "/v2/summary":
		h.handleSimpleSessionQuery(w, r, params, "summary", "getforscale", []any{})
	case "/v2/weather":
		h.handleSimpleSessionQuery(w, r, params, "weather", "getforecast", struct{}{})
	case "/v2/measure":
		h.handleV2Measure(w, r, params)
	case "/v2/feature":
		h.handleSimpleSessionQuery(w, r, params, "feature", "getbydevice", featureBody{
			DeviceFeatures: []any{},
			UserFeatures:   []any{},
		})
	case "/v2/event":
		h.handleEvent(w, r, params)
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) handleOnce(w http.ResponseWriter, r *http.Request, params url.Values) {
	action := params.Get("action")
	if action == "probe" {
		writeJSON(w, http.StatusOK, statusResponse{Status: 0})
		return
	}
	if action != "get" {
		writeScaleError(w, http.StatusBadRequest, "unsupported action")
		return
	}
	nonce, err := h.store.IssueChallenge(r.Context(), nonceTTL)
	if err != nil {
		h.log.Error("issue challenge failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, statusResponse{Status: 500, Error: "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, statusResponse{
		Status: 0,
		Body:   onceBody{Once: nonce},
	})
}

func (h *Handler) handleSession(w http.ResponseWriter, r *http.Request, params url.Values) {
	switch params.Get("action") {
	case "new":
		h.handleSessionNew(w, r, params)
	case "delete":
		h.handleSessionDelete(w, r, params)
	default:
		writeScaleError(w, http.StatusBadRequest, "unsupported action")
	}
}

func (h *Handler) handleSessionNew(w http.ResponseWriter, r *http.Request, params url.Values) {
	ctx := r.Context()
	auth := params.Get("auth")
	submitted := strings.ToLower(params.Get("hash"))
	mac := store.CanonicalMAC(auth)
	if mac == "" || len(submitted) != 64 || params.Get("hashmethod") != "sha256" {
		writeScaleError(w, http.StatusForbidden, "session authentication failed")
		return
	}

	sc, err := h.store.ScaleByMAC(ctx, mac)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			h.log.Error("lookup scale failed", "err", err)
		}
		writeScaleError(w, http.StatusForbidden, "session authentication failed")
		return
	}

	nonces, err := h.store.ActiveChallenges(ctx, nonceTTL)
	if err != nil {
		h.log.Error("query challenges failed", "err", err)
		writeScaleError(w, http.StatusForbidden, "session authentication failed")
		return
	}

	var matchedNonce string
	for _, n := range nonces {
		expected := sha256Hex(auth + ":" + sc.Secret + ":" + n)
		if subtle.ConstantTimeCompare([]byte(expected), []byte(submitted)) == 1 {
			matchedNonce = n
			break
		}
	}
	if matchedNonce == "" {
		_ = h.store.LogAudit(ctx, &sc.ID, "session", "auth_failed", "hash mismatch")
		writeScaleError(w, http.StatusForbidden, "session authentication failed")
		return
	}

	now := time.Now()
	ctp, err := tz.Compute(sc.TimeZone, now)
	if err != nil {
		ctp, _ = tz.Compute("UTC", now)
	}

	reportedFW, _ := strconv.Atoi(params.Get("currentfw"))
	token, err := h.store.OpenDeviceSession(ctx, sc.ID, matchedNonce, reportedFW, sessionTTL)
	if err != nil {
		h.log.Error("open device session failed", "scale_id", sc.ID, "err", err)
		writeScaleError(w, http.StatusForbidden, "session authentication failed")
		return
	}

	roster, err := h.buildRoster(ctx, sc.ID, now)
	if err != nil {
		h.log.Error("build scale roster failed", "scale_id", sc.ID, "err", err)
		roster = []rosterUser{}
	}

	h.log.Info("scale session opened", "scale", sc.Label, "mac", sc.MAC, "users", len(roster))
	writeJSON(w, http.StatusOK, statusResponse{
		Status: 0,
		Body: sessionBody{
			SessionID: token,
			SYP:       sessionSYP{UTC: now.Unix()},
			CTP:       ctp,
			IND: sessionIND{
				STP: 0,
				FM:  sc.FeatureMask,
				WS:  sc.BetaWS,
			},
			SP: sessionSP{Users: roster},
		},
	})
}

func (h *Handler) handleSessionDelete(w http.ResponseWriter, r *http.Request, params url.Values) {
	token := params.Get("sessionid")
	if err := h.store.CloseDeviceSession(r.Context(), token); err != nil {
		writeScaleError(w, http.StatusForbidden, "invalid session")
		return
	}
	writeJSON(w, http.StatusOK, statusResponse{Status: 0})
}

func (h *Handler) handleScreen(w http.ResponseWriter, r *http.Request, params url.Values) {
	ctx := r.Context()
	sc, err := h.store.DeviceSessionScale(ctx, params.Get("sessionid"))
	if err != nil {
		writeScaleError(w, http.StatusForbidden, "invalid session")
		return
	}
	switch params.Get("action") {
	case "getcontentbydeviceid":
		_ = h.store.LogAudit(ctx, &sc.ID, "/v2/screen", "served", "content")
		writeJSON(w, http.StatusOK, statusResponse{
			Status: 0,
			Body:   screenContentBody{UserScreens: []any{}},
		})
	case "getbydeviceid":
		roster, _ := h.buildRoster(ctx, sc.ID, time.Now())
		userScreens := make([]userScreenList, 0, len(roster))
		for _, u := range roster {
			ids := parseScreenIDs(u.CS)
			screens := make([]screenEntry, 0, len(ids))
			for idx, id := range ids {
				screens = append(screens, screenEntry{
					ID:    id,
					Src:   1,
					EmbID: id,
					Rk:    idx + 1,
				})
			}
			// Struct ordering is critical: WBS13's streaming JSON parser requires
			// "userid" before "screens" so each screen entry binds to the user.
			userScreens = append(userScreens, userScreenList{
				UserID:  u.ID,
				Screens: screens,
			})
		}
		_ = h.store.LogAudit(ctx, &sc.ID, "/v2/screen", "served", "")
		writeJSON(w, http.StatusOK, statusResponse{
			Status: 0,
			Body: screenListBody{
				Device: []any{},
				User:   userScreens,
			},
		})
	default:
		writeScaleError(w, http.StatusBadRequest, "unsupported action")
	}
}

func (h *Handler) handleV2Measure(w http.ResponseWriter, r *http.Request, params url.Values) {
	ctx := r.Context()
	sc, err := h.store.DeviceSessionScale(ctx, params.Get("sessionid"))
	if err != nil {
		writeScaleError(w, http.StatusForbidden, "invalid session")
		return
	}
	if params.Get("action") != "getlastupdate" || params.Get("objects") != "devices" {
		writeScaleError(w, http.StatusBadRequest, "unsupported action")
		return
	}
	_ = h.store.LogAudit(ctx, &sc.ID, "/v2/measure", "served", "")
	writeJSON(w, http.StatusOK, statusResponse{
		Status: 0,
		Body:   v2MeasureBody{Devices: []any{}},
	})
}

func (h *Handler) handleSimpleSessionQuery(w http.ResponseWriter, r *http.Request, params url.Values, endpoint, wantAction string, body any) {
	ctx := r.Context()
	if params.Get("action") != wantAction {
		writeScaleError(w, http.StatusBadRequest, "unsupported action")
		return
	}
	sc, err := h.store.DeviceSessionScale(ctx, params.Get("sessionid"))
	if err != nil {
		writeScaleError(w, http.StatusForbidden, "invalid session")
		return
	}
	_ = h.store.LogAudit(ctx, &sc.ID, endpoint, "served", "")
	writeJSON(w, http.StatusOK, statusResponse{Status: 0, Body: body})
}

func (h *Handler) handleEvent(w http.ResponseWriter, r *http.Request, params url.Values) {
	ctx := r.Context()
	if params.Get("action") != "fire" {
		writeScaleError(w, http.StatusBadRequest, "unsupported action")
		return
	}
	evType, err1 := strconv.Atoi(params.Get("type"))
	epoch, err2 := strconv.ParseInt(params.Get("epoch"), 10, 64)
	if err1 != nil || err2 != nil || evType < 0 || epoch < 946684800 || epoch > 4102444800 {
		writeScaleError(w, http.StatusBadRequest, "invalid event payload")
		return
	}
	var userID *int64
	if rawUID := params.Get("userid"); rawUID != "" {
		uid, err := strconv.ParseInt(rawUID, 10, 64)
		if err != nil || uid < 1 {
			writeScaleError(w, http.StatusBadRequest, "invalid event payload")
			return
		}
		userID = &uid
	}
	dataStr := params.Get("data")
	if dataStr == "" {
		dataStr = "{}"
	}
	if len(dataStr) > 16000 || !json.Valid([]byte(dataStr)) {
		writeScaleError(w, http.StatusBadRequest, "invalid event payload")
		return
	}
	sc, err := h.store.DeviceSessionScale(ctx, params.Get("sessionid"))
	if err != nil {
		writeScaleError(w, http.StatusForbidden, "invalid session")
		return
	}
	digest := sha256Hex(fmt.Sprintf("%s|%d|%d|%v|%s", sc.MAC, evType, epoch, userID, dataStr))
	if err := h.store.StoreEvent(ctx, sc.ID, evType, epoch, userID, dataStr, digest); err != nil {
		h.log.Error("store event failed", "scale_id", sc.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, statusResponse{Status: 500, Error: "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, statusResponse{Status: 0})
}

func (h *Handler) handleMeasure(w http.ResponseWriter, r *http.Request, params url.Values) {
	ctx := r.Context()
	if params.Get("action") != "batchstore" {
		writeScaleError(w, http.StatusBadRequest, "unsupported action")
		return
	}
	sc, err := h.store.DeviceSessionScale(ctx, params.Get("sessionid"))
	if err != nil {
		writeScaleError(w, http.StatusForbidden, "invalid session")
		return
	}

	mac := store.CanonicalMAC(params.Get("macaddress"))
	if mac == "" || mac != sc.MAC {
		_ = h.store.LogAudit(ctx, &sc.ID, "measure", "rejected", "MAC/session mismatch")
		writeScaleError(w, http.StatusForbidden, "invalid session")
		return
	}

	devType, err1 := strconv.Atoi(params.Get("devtype"))
	category, err2 := strconv.Atoi(params.Get("category"))
	attribStatus, err3 := strconv.Atoi(defaultStr(params.Get("attribstatus"), "0"))
	if err1 != nil || err2 != nil || err3 != nil || devType != 1 || category != 1 {
		_ = h.store.LogAudit(ctx, &sc.ID, "measure", "invalid", "unexpected device/category")
		writeScaleError(w, http.StatusBadRequest, "invalid measurement payload")
		return
	}

	var candidates []int64
	for _, rawUID := range params["userid"] {
		uid, err := strconv.ParseInt(rawUID, 10, 64)
		if err != nil || uid < 1 {
			writeScaleError(w, http.StatusBadRequest, "invalid candidate IDs")
			return
		}
		candidates = append(candidates, uid)
	}
	if len(candidates) > 8 {
		writeScaleError(w, http.StatusBadRequest, "too many candidate IDs")
		return
	}

	var wrapper struct {
		MeasureGrps []map[string]any `json:"measuregrps"`
	}
	if err := json.Unmarshal([]byte(params.Get("measuregrps")), &wrapper); err != nil || len(wrapper.MeasureGrps) == 0 || len(wrapper.MeasureGrps) > 32 {
		_ = h.store.LogAudit(ctx, &sc.ID, "measure", "invalid", "malformed measuregrps")
		writeScaleError(w, http.StatusBadRequest, "invalid measurement payload")
		return
	}

	var userID *int64
	attribution := "unassigned"
	if len(candidates) == 1 {
		if _, err := h.store.UserByID(ctx, candidates[0]); err == nil {
			uid := candidates[0]
			userID = &uid
			attribution = "device"
		}
	} else if len(candidates) > 1 {
		attribution = "ambiguous"
	}

	nowUnix := time.Now().Unix()
	inputs := make([]store.ReadingInput, 0, len(wrapper.MeasureGrps))
	for idx, grp := range wrapper.MeasureGrps {
		meastime, ok := jsonInt64(grp["meastime"])
		if !ok || meastime < 0 || meastime > 0xffffffff {
			writeScaleError(w, http.StatusBadRequest, "invalid timestamp")
			return
		}
		rawMeasures, ok := grp["measures"].([]any)
		if !ok || len(rawMeasures) == 0 || len(rawMeasures) > 32 {
			writeScaleError(w, http.StatusBadRequest, "invalid measures")
			return
		}

		normalizedMeasures := make([]map[string]any, 0, len(rawMeasures))
		var weightVal *int64
		var weightUnit *int
		for _, rm := range rawMeasures {
			item, ok := rm.(map[string]any)
			if !ok {
				writeScaleError(w, http.StatusBadRequest, "invalid measure item")
				return
			}
			mType, okT := jsonInt64(item["type"])
			mVal, okV := jsonInt64(item["value"])
			mUnit, okU := jsonInt64(item["unit"])
			if !okT || !okV || !okU || mType < 1 || mType > 0xffff || mUnit < -12 || mUnit > 12 {
				writeScaleError(w, http.StatusBadRequest, "invalid measure fields")
				return
			}
			if mType == 1 {
				if mVal <= 0 {
					writeScaleError(w, http.StatusBadRequest, "invalid weight value")
					return
				}
				v := mVal
				u := int(mUnit)
				weightVal = &v
				weightUnit = &u
			}
			cp := make(map[string]any, len(item))
			for k, v := range item {
				cp[k] = v
			}
			cp["type"] = mType
			cp["value"] = mVal
			cp["unit"] = mUnit
			normalizedMeasures = append(normalizedMeasures, cp)
		}

		measuresBytes, _ := json.Marshal(normalizedMeasures)
		grpCopy := make(map[string]any, len(grp))
		for k, v := range grp {
			grpCopy[k] = v
		}
		grpCopy["meastime"] = meastime
		grpCopy["measures"] = normalizedMeasures
		groupBytes, _ := json.Marshal(grpCopy)

		hashPayload, _ := json.Marshal(map[string]any{
			"mac":           mac,
			"candidate_ids": candidates,
			"attribstatus":  attribStatus,
			"devtype":       devType,
			"category":      category,
			"index":         idx,
			"meastime":      meastime,
			"measures":      normalizedMeasures,
			"group":         grpCopy,
		})
		quality := "untrusted"
		if meastime >= 946684800 && meastime <= nowUnix+86400 {
			quality = "trusted"
		}
		inputs = append(inputs, store.ReadingInput{
			ScaleID:      sc.ID,
			UserID:       userID,
			Attribution:  attribution,
			CandidateIDs: candidates,
			AttribStatus: attribStatus,
			Meastime:     meastime,
			TimeQuality:  quality,
			WeightValue:  weightVal,
			WeightUnit:   weightUnit,
			MeasuresJSON: string(measuresBytes),
			GroupJSON:    string(groupBytes),
			PayloadHash:  sha256Hex(string(hashPayload)),
		})
	}

	newCnt, dupCnt, err := h.store.StoreReadings(ctx, sc.ID, inputs)
	if err != nil {
		h.log.Error("store readings failed", "scale_id", sc.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, statusResponse{Status: 500, Error: "storage error"})
		return
	}
	h.log.Info("stored scale measurements", "scale", sc.Label, "new", newCnt, "duplicates", dupCnt, "attribution", attribution)
	writeJSON(w, http.StatusOK, statusResponse{Status: 0})
}

type rosterUser struct {
	ID  int64   `json:"id"`
	SN  string  `json:"sn"`
	FN  string  `json:"fn"`
	HT  float64 `json:"ht"`
	AGT float64 `json:"agt"`
	SX  int     `json:"sx"`
	WT  float64 `json:"wt"`
	FM  int     `json:"fm"`
	CR  int64   `json:"cr"`
	ATT int     `json:"att"`
	CS  string  `json:"cs"`
}

func (h *Handler) buildRoster(ctx context.Context, scaleID int64, now time.Time) ([]rosterUser, error) {
	users, err := h.store.RosterUsers(ctx, scaleID)
	if err != nil {
		return nil, err
	}
	out := make([]rosterUser, 0, len(users))
	for _, u := range users {
		age := ageYears(u.BirthDate, now)
		cs := "2"
		if age >= 18 && age <= 99 && u.HeightCM >= 90 && u.HeightCM <= 249 && u.ReferenceWeightKG >= 29 && u.ReferenceWeightKG <= 270 {
			cs = "2,1,3"
		}
		fn := sanitizeASCII(u.Name, 16)
		if fn == "" {
			fn = u.ShortName
		}
		cr := u.CreatedAt
		if u.ReferenceWeightAt != nil {
			cr = *u.ReferenceWeightAt
		}
		out = append(out, rosterUser{
			ID:  u.ID,
			SN:  strings.ToUpper(u.ShortName),
			FN:  fn,
			HT:  math.Round(u.HeightCM) / 100.0,
			AGT: age,
			SX:  u.Sex,
			WT:  u.ReferenceWeightKG,
			FM:  3,
			CR:  cr,
			ATT: 0,
			CS:  cs,
		})
	}
	return out, nil
}

func ageYears(birthDate string, now time.Time) float64 {
	born, err := time.Parse("2006-01-02", birthDate)
	if err != nil {
		return 30.0
	}
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	days := today.Sub(born).Hours() / 24.0
	return math.Round((days/365.2425)*10) / 10
}

func sanitizeASCII(s string, maxLen int) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < maxLen; i++ {
		if s[i] >= 0x20 && s[i] <= 0x7e {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func parseScreenIDs(cs string) []int {
	if cs == "" {
		return []int{2}
	}
	var out []int
	for _, p := range strings.Split(cs, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return []int{2}
	}
	return out
}

func parseParams(r *http.Request) (url.Values, int, error) {
	if r.ContentLength > maxBodyBytes {
		return nil, http.StatusRequestEntityTooLarge, errors.New("body too large")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("read request body: %w", err)
	}
	if len(body) > maxBodyBytes {
		return nil, http.StatusRequestEntityTooLarge, errors.New("body too large")
	}
	merged := url.Values{}
	for k, vals := range r.URL.Query() {
		for _, v := range vals {
			merged.Add(k, v)
		}
	}
	if len(body) > 0 {
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("parse form body: %w", err)
		}
		for k, vals := range form {
			for _, v := range vals {
				merged.Add(k, v)
			}
		}
	}
	return merged, http.StatusOK, nil
}

func jsonInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if float64(int64(n)) == n {
			return int64(n), true
		}
	case string:
		if i, err := strconv.ParseInt(n, 10, 64); err == nil {
			return i, true
		}
	}
	return 0, false
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func defaultStr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func writeScaleError(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, statusResponse{Status: status, Error: reason})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
