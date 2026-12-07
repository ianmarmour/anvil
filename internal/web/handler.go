// Package web serves the Anvil dashboard UI, admin REST API, Readings API,
// and YourOwnWeigh-compatible Apple Health Sync endpoints.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ianmarmour/anvil/internal/metrics"
	"github.com/ianmarmour/anvil/internal/store"
)

//go:embed static/index.html
var staticFS embed.FS

const (
	sessionCookieName = "anvil_session"
	adminSessionTTL   = 7 * 24 * time.Hour
)

// Store defines the persistence operations required by the web and REST handlers.
type Store interface {
	Ping(ctx context.Context) error
	AdminConfigured(ctx context.Context) (bool, error)
	SetAdminPassword(ctx context.Context, password string) error
	SetSyncPassword(ctx context.Context, password string) error
	VerifyAdminPassword(ctx context.Context, candidate string) (bool, error)
	VerifySyncPassword(ctx context.Context, candidate string) (bool, error)
	CreateAdminSession(ctx context.Context, ttl time.Duration) (string, error)
	ValidAdminSession(ctx context.Context, token string) (bool, error)
	DeleteAdminSession(ctx context.Context, token string) error

	Scales(ctx context.Context) ([]store.Scale, error)
	UpsertScale(ctx context.Context, sc store.Scale) (*store.Scale, error)
	UpdateScaleSettings(ctx context.Context, id int64, label, timeZone string, userIDs []int64) (*store.Scale, error)
	DeleteScale(ctx context.Context, id int64) error

	Users(ctx context.Context) ([]store.User, error)
	UserByRef(ctx context.Context, ref string) (*store.User, error)
	CreateUser(ctx context.Context, u store.User) (*store.User, error)
	UpdateUser(ctx context.Context, u store.User) (*store.User, error)
	DeleteUser(ctx context.Context, id int64) error

	Readings(ctx context.Context, f store.ReadingFilter) ([]store.Reading, error)
	SiblingReadings(ctx context.Context, scaleID, userID, meastime int64) ([]store.Reading, error)
	AssignReading(ctx context.Context, readingID, userID int64) error
	NextHealthSyncReading(ctx context.Context, userID int64, sinceUnix int64) (*store.Reading, error)
	AckHealthSyncReading(ctx context.Context, userID, readingID int64) error
	RequeueHealthSync(ctx context.Context, userID int64) (int64, error)
	RecentAudit(ctx context.Context, limit int) ([]store.AuditEntry, error)
}

// Handler routes UI, Admin REST, Readings API, and Apple Health Sync requests.
type Handler struct {
	store Store
	mux   *http.ServeMux
	log   *slog.Logger
	index []byte
}

// New creates a configured web HTTP handler.
func New(s Store, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	indexHTML, err := fs.ReadFile(staticFS, "static/index.html")
	if err != nil {
		panic(fmt.Errorf("load embedded index.html: %w", err))
	}
	h := &Handler{
		store: s,
		mux:   http.NewServeMux(),
		log:   logger,
		index: indexHTML,
	}
	h.routes()
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) routes() {
	h.mux.HandleFunc("GET /health", h.handleHealth)

	// YOW-compatible Readings & Apple Health Sync API (HTTP Basic: reader:<sync_password>)
	h.mux.HandleFunc("GET /api/users/{user}/readings", h.handleReadingsAPI(false))
	h.mux.HandleFunc("GET /api/users/{user}/weights", h.handleReadingsAPI(true))
	h.mux.HandleFunc("GET /api/users/{user}/health-sync/next", h.handleHealthSyncNext)
	h.mux.HandleFunc("POST /api/users/{user}/health-sync/ack", h.handleHealthSyncAck)

	// Admin auth & bootstrap
	h.mux.HandleFunc("GET /api/admin/status", h.handleAdminStatus)
	h.mux.HandleFunc("POST /api/admin/setup", h.handleAdminSetup)
	h.mux.HandleFunc("POST /api/admin/login", h.handleAdminLogin)
	h.mux.HandleFunc("POST /api/admin/logout", h.handleAdminLogout)

	// Admin resources (cookie session OR Basic Auth admin:<admin_password>)
	h.mux.HandleFunc("POST /api/admin/passwords", h.requireAdmin(h.handleUpdatePasswords))
	h.mux.HandleFunc("GET /api/admin/scales", h.requireAdmin(h.handleListScales))
	h.mux.HandleFunc("POST /api/admin/scales", h.requireAdmin(h.handleUpsertScale))
	h.mux.HandleFunc("PUT /api/admin/scales/{id}", h.requireAdmin(h.handleUpdateScale))
	h.mux.HandleFunc("DELETE /api/admin/scales/{id}", h.requireAdmin(h.handleDeleteScale))

	h.mux.HandleFunc("GET /api/admin/users", h.requireAdmin(h.handleListUsers))
	h.mux.HandleFunc("POST /api/admin/users", h.requireAdmin(h.handleCreateUser))
	h.mux.HandleFunc("PUT /api/admin/users/{id}", h.requireAdmin(h.handleUpdateUser))
	h.mux.HandleFunc("DELETE /api/admin/users/{id}", h.requireAdmin(h.handleDeleteUser))

	h.mux.HandleFunc("GET /api/admin/readings", h.requireAdmin(h.handleAdminReadings))
	h.mux.HandleFunc("POST /api/admin/readings/{id}/assign", h.requireAdmin(h.handleAssignReading))
	h.mux.HandleFunc("POST /api/admin/users/{id}/health-sync/requeue", h.requireAdmin(h.handleRequeueHealthSync))
	h.mux.HandleFunc("GET /api/admin/audit", h.requireAdmin(h.handleAudit))

	// Embedded Web Dashboard UI
	h.mux.HandleFunc("GET /", h.handleIndex)
}

func (h *Handler) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(h.index)
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := h.store.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "database": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "database": "ready"})
}

// --- Sync & Apple Health API ---

func (h *Handler) authorizeSync(r *http.Request) bool {
	user, pass, ok := r.BasicAuth()
	if !ok || user != "reader" || pass == "" {
		return false
	}
	valid, err := h.store.VerifySyncPassword(r.Context(), pass)
	return err == nil && valid
}

func writeBasicUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="Anvil Readings API"`)
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
}

func (h *Handler) handleReadingsAPI(weightOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.authorizeSync(r) {
			writeBasicUnauthorized(w)
			return
		}
		ctx := r.Context()
		u, err := h.store.UserByRef(ctx, r.PathValue("user"))
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "user not found"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "database error"})
			return
		}

		f := store.ReadingFilter{
			UserID:     &u.ID,
			WeightOnly: weightOnly,
			Limit:      100,
		}
		if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
			n, err := strconv.Atoi(rawLimit)
			if err != nil || n < 1 || n > 1000 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "limit must be 1–1000"})
				return
			}
			f.Limit = n
		}
		if since := r.URL.Query().Get("since"); since != "" {
			t, err := time.Parse("2006-01-02", since)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid since date (expected YYYY-MM-DD)"})
				return
			}
			f.SinceUnix = t.Unix()
		}
		if cur := r.URL.Query().Get("cursor"); cur != "" {
			parts := strings.Split(cur, ":")
			if len(parts) != 2 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid cursor"})
				return
			}
			ct, err1 := strconv.ParseInt(parts[0], 10, 64)
			cid, err2 := strconv.ParseInt(parts[1], 10, 64)
			if err1 != nil || err2 != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid cursor"})
				return
			}
			f.HasCursor = true
			f.CursorTime = ct
			f.CursorID = cid
		}

		// Request one extra row to determine whether next_cursor exists.
		want := f.Limit
		f.Limit = want + 1
		rows, err := h.store.Readings(ctx, f)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query readings failed"})
			return
		}
		var nextCursor *string
		if len(rows) > want {
			rows = rows[:want]
			last := rows[len(rows)-1]
			c := fmt.Sprintf("%d:%d", orderingTime(last), last.ID)
			nextCursor = &c
		}

		observed := make(map[int]bool)
		formatted := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			for _, m := range row.Measures {
				if tVal, ok := m["type"].(float64); ok {
					observed[int(tVal)] = true
				}
			}
			formatted = append(formatted, formatReading(row))
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"user": map[string]any{
				"id":         u.ID,
				"name":       u.Name,
				"short_name": u.ShortName,
			},
			"readings":          formatted,
			"available_metrics": metrics.FilterCatalog(observed),
			"next_cursor":       nextCursor,
		})
	}
}

func (h *Handler) handleHealthSyncNext(w http.ResponseWriter, r *http.Request) {
	if !h.authorizeSync(r) {
		writeBasicUnauthorized(w)
		return
	}
	ctx := r.Context()
	u, err := h.store.UserByRef(ctx, r.PathValue("user"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "database error"})
		return
	}

	sinceStr := r.URL.Query().Get("since")
	if sinceStr == "" {
		sinceStr = "1970-01-01"
	}
	sinceTime, err := time.Parse("2006-01-02", sinceStr)
	if err != nil || sinceTime.Format("2006-01-02") != sinceStr {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid since date"})
		return
	}

	row, err := h.store.NextHealthSyncReading(ctx, u.ID, sinceTime.Unix())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query failed"})
		return
	}

	var reading any
	if row != nil && row.WeightValue != nil && row.WeightUnit != nil {
		kg, err := metrics.Decimal(*row.WeightValue, *row.WeightUnit)
		if err == nil {
			combined := metrics.Named(row.Measures, row.WeightValue, row.WeightUnit)
			if siblings, sErr := h.store.SiblingReadings(ctx, row.ScaleID, u.ID, row.Meastime); sErr == nil {
				for _, sib := range siblings {
					if sib.ID == row.ID {
						continue
					}
					for k, v := range metrics.Named(sib.Measures, sib.WeightValue, sib.WeightUnit) {
						if _, exists := combined[k]; !exists {
							combined[k] = v
						}
					}
				}
			}

			rec := map[string]any{
				"id":           row.ID,
				"scale":        row.ScaleLabel,
				"weight_kg":    kg,
				"date":         time.Unix(orderingTime(*row), 0).UTC().Format(time.RFC3339),
				"time_quality": row.TimeQuality,
			}
			if pct, ok := combined["fat_ratio_pct"]; ok && pct > 0 {
				rec["body_fat_pct"] = math.Round(pct*10) / 10
			} else if fatKG, ok := combined["fat_mass_kg"]; ok && fatKG > 0 && kg > 0 {
				rec["body_fat_pct"] = math.Round((fatKG/kg)*1000) / 10
			}
			if ffm, ok := combined["fat_free_mass_kg"]; ok && ffm > 0 {
				rec["lean_body_mass_kg"] = ffm
			}
			if u.HeightCM > 0 && kg > 0 {
				hm := u.HeightCM / 100.0
				rec["bmi"] = math.Round((kg/(hm*hm))*10) / 10
			}
			if hr, ok := combined["heart_rate_bpm"]; ok && hr > 0 {
				rec["heart_rate_bpm"] = hr
			}
			for _, extra := range []string{
				"fat_mass_kg",
				"muscle_mass_kg",
				"water_mass_kg",
				"bone_mass_kg",
				"visceral_fat_index",
				"basal_metabolic_rate_kcal",
				"metabolic_age_years",
			} {
				if v, ok := combined[extra]; ok {
					rec[extra] = v
				}
			}
			reading = rec
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"user": map[string]any{
			"id":         u.ID,
			"name":       u.Name,
			"short_name": u.ShortName,
		},
		"reading": reading,
	})
}

func (h *Handler) handleHealthSyncAck(w http.ResponseWriter, r *http.Request) {
	if !h.authorizeSync(r) {
		writeBasicUnauthorized(w)
		return
	}
	ctx := r.Context()
	u, err := h.store.UserByRef(ctx, r.PathValue("user"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "database error"})
		return
	}
	readingID, err := strconv.ParseInt(r.URL.Query().Get("reading_id"), 10, 64)
	if err != nil || readingID < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid reading_id"})
		return
	}
	if err := h.store.AckHealthSyncReading(ctx, u.ID, readingID); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown reading"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "ack failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reading_id": readingID})
}

// --- Admin Auth & API ---

func (h *Handler) isAdminAuthorized(r *http.Request) bool {
	ctx := r.Context()
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		if ok, err := h.store.ValidAdminSession(ctx, c.Value); err == nil && ok {
			return true
		}
	}
	if user, pass, ok := r.BasicAuth(); ok && user == "admin" && pass != "" {
		if valid, err := h.store.VerifyAdminPassword(ctx, pass); err == nil && valid {
			return true
		}
	}
	return false
}

func (h *Handler) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.isAdminAuthorized(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
			return
		}
		next(w, r)
	}
}

func (h *Handler) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	configured, err := h.store.AdminConfigured(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "database error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":    configured,
		"authenticated": configured && h.isAdminAuthorized(r),
	})
}

func (h *Handler) handleAdminSetup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	configured, err := h.store.AdminConfigured(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "database error"})
		return
	}
	if configured {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "admin password already configured"})
		return
	}
	var req struct {
		Password     string `json:"password"`
		SyncPassword string `json:"sync_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Password) < 8 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "password must be at least 8 characters"})
		return
	}
	if err := h.store.SetAdminPassword(ctx, req.Password); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to save password"})
		return
	}
	if req.SyncPassword != "" {
		_ = h.store.SetSyncPassword(ctx, req.SyncPassword)
	}
	h.issueSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "password required"})
		return
	}
	ok, err := h.store.VerifyAdminPassword(ctx, req.Password)
	if err != nil || !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid password"})
		return
	}
	h.issueSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		_ = h.store.DeleteAdminSession(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) issueSessionCookie(w http.ResponseWriter, r *http.Request) {
	token, err := h.store.CreateAdminSession(r.Context(), adminSessionTTL)
	if err != nil {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(adminSessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
}

func (h *Handler) handleUpdatePasswords(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AdminPassword string `json:"admin_password"`
		SyncPassword  string `json:"sync_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	if req.AdminPassword != "" {
		if len(req.AdminPassword) < 8 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "admin password must be at least 8 characters"})
			return
		}
		if err := h.store.SetAdminPassword(r.Context(), req.AdminPassword); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "save admin password failed"})
			return
		}
	}
	if req.SyncPassword != "" {
		if len(req.SyncPassword) < 8 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "sync password must be at least 8 characters"})
			return
		}
		if err := h.store.SetSyncPassword(r.Context(), req.SyncPassword); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "save sync password failed"})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleListScales(w http.ResponseWriter, r *http.Request) {
	scales, err := h.store.Scales(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "list scales failed"})
		return
	}
	if scales == nil {
		scales = []store.Scale{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"scales": scales})
}

func (h *Handler) handleUpsertScale(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label             string `json:"label"`
		Model             string `json:"model"`
		MAC               string `json:"mac"`
		Secret            string `json:"secret"`
		FirmwareVersion   int    `json:"firmware_version"`
		BootloaderVersion int    `json:"bootloader_version"`
		TimeZone          string `json:"time_zone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	if store.CanonicalMAC(req.MAC) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "valid 12-hex MAC address required"})
		return
	}
	if len(strings.TrimSpace(req.Secret)) != 16 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "16-character hex device secret required"})
		return
	}
	sc, err := h.store.UpsertScale(r.Context(), store.Scale{
		Label:             req.Label,
		Model:             req.Model,
		MAC:               req.MAC,
		Secret:            strings.TrimSpace(req.Secret),
		FirmwareVersion:   req.FirmwareVersion,
		BootloaderVersion: req.BootloaderVersion,
		TimeZone:          req.TimeZone,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"scale": sc})
}

func (h *Handler) handleUpdateScale(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid scale id"})
		return
	}
	var req struct {
		Label    string  `json:"label"`
		TimeZone string  `json:"time_zone"`
		UserIDs  []int64 `json:"user_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	sc, err := h.store.UpdateScaleSettings(r.Context(), id, req.Label, req.TimeZone, req.UserIDs)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "scale not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"scale": sc})
}

func (h *Handler) handleDeleteScale(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid scale id"})
		return
	}
	if err := h.store.DeleteScale(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "scale not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "delete failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := h.store.Users(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "list users failed"})
		return
	}
	if users == nil {
		users = []store.User{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

func (h *Handler) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var u store.User
	if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	created, err := h.store.CreateUser(r.Context(), u)
	if errors.Is(err, store.ErrConflict) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "short_name already exists"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"user": created})
}

func (h *Handler) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid user id"})
		return
	}
	var u store.User
	if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	u.ID = id
	updated, err := h.store.UpdateUser(r.Context(), u)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "user not found"})
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "short_name already exists"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": updated})
}

func (h *Handler) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid user id"})
		return
	}
	if err := h.store.DeleteUser(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "user not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "delete user failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleAdminReadings(w http.ResponseWriter, r *http.Request) {
	f := store.ReadingFilter{Limit: 200}
	if uidStr := r.URL.Query().Get("user_id"); uidStr == "unassigned" {
		f.Unassigned = true
	} else if uidStr != "" {
		if id, err := strconv.ParseInt(uidStr, 10, 64); err == nil && id > 0 {
			f.UserID = &id
		}
	}
	rows, err := h.store.Readings(r.Context(), f)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query readings failed"})
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, formatReading(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"readings": out})
}

func (h *Handler) handleAssignReading(w http.ResponseWriter, r *http.Request) {
	readingID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || readingID < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid reading id"})
		return
	}
	var req struct {
		UserID int64 `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserID < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "valid user_id required"})
		return
	}
	if err := h.store.AssignReading(r.Context(), readingID, req.UserID); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "reading not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "assign failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleRequeueHealthSync(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid user id"})
		return
	}
	cleared, err := h.store.RequeueHealthSync(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "requeue failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": cleared})
}

func (h *Handler) handleAudit(w http.ResponseWriter, r *http.Request) {
	entries, err := h.store.RecentAudit(r.Context(), 100)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "query audit failed"})
		return
	}
	if entries == nil {
		entries = []store.AuditEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"audit": entries})
}

// --- Helpers ---

func orderingTime(r store.Reading) int64 {
	if r.TimeQuality == "trusted" {
		return r.Meastime
	}
	return r.FirstReceivedAt
}

func formatReading(row store.Reading) map[string]any {
	var weightKG any
	if row.WeightValue != nil && row.WeightUnit != nil {
		if dec, err := metrics.Decimal(*row.WeightValue, *row.WeightUnit); err == nil {
			weightKG = dec
		}
	}
	var timestamp any
	if row.TimeQuality == "trusted" {
		timestamp = time.Unix(row.Meastime, 0).UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"id":                          row.ID,
		"scale":                       row.ScaleLabel,
		"user_id":                     row.UserID,
		"meastime":                    row.Meastime,
		"timestamp":                   timestamp,
		"time_quality":                row.TimeQuality,
		"received_at":                 row.FirstReceivedAt,
		"ordering_time":               orderingTime(row),
		"attribution":                 row.Attribution,
		"candidate_ids":               row.CandidateIDs,
		"health_sync_acknowledged_at": row.HealthSyncAcknowledgedAt,
		"weight_kg":                   weightKG,
		"value":                       row.WeightValue,
		"unit":                        row.WeightUnit,
		"metrics":                     metrics.Named(row.Measures, row.WeightValue, row.WeightUnit),
		"measures":                    row.Measures,
		"group":                       row.Group,
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
