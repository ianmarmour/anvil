// Package store implements pure-Go SQLite persistence for scales, household
// users, device sessions, measurement readings, Apple Health receipts, and logs.
package store

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("record not found")
	ErrConflict = errors.New("record conflict")
)

// Store wraps the SQLite database connection pool.
type Store struct {
	db *sql.DB
}

// Scale represents an enrolled Withings scale.
type Scale struct {
	ID                int64   `json:"id"`
	Label             string  `json:"label"`
	Model             string  `json:"model"`
	MAC               string  `json:"mac"`
	Secret            string  `json:"-"`
	FirmwareVersion   int     `json:"firmware_version"`
	BootloaderVersion int     `json:"bootloader_version"`
	TimeZone          string  `json:"time_zone"`
	FeatureMask       int     `json:"feature_mask"`
	BetaWS            int     `json:"beta_ws"`
	LastSessionAt     *int64  `json:"last_session_at"`
	CreatedAt         int64   `json:"created_at"`
	UserIDs           []int64 `json:"user_ids,omitempty"`
}

// User represents a household member synchronized onto the scale roster.
type User struct {
	ID                int64   `json:"id"`
	Name              string  `json:"name"`
	ShortName         string  `json:"short_name"`
	HeightCM          float64 `json:"height_cm"`
	BirthDate         string  `json:"birth_date"` // YYYY-MM-DD
	Sex               int     `json:"sex"`        // 0 = male, 1 = female (Withings wire sx)
	ReferenceWeightKG float64 `json:"reference_weight_kg"`
	ReferenceWeightAt *int64  `json:"reference_weight_at"`
	Active            bool    `json:"active"`
	CreatedAt         int64   `json:"created_at"`
}

// Reading represents a stored Withings measurement group.
type Reading struct {
	ID                       int64            `json:"id"`
	ScaleID                  int64            `json:"scale_id"`
	ScaleLabel               string           `json:"scale"`
	UserID                   *int64           `json:"user_id"`
	Attribution              string           `json:"attribution"`
	CandidateIDs             []int64          `json:"candidate_ids"`
	AttribStatus             int              `json:"attribstatus"`
	Meastime                 int64            `json:"meastime"`
	TimeQuality              string           `json:"time_quality"`
	WeightValue              *int64           `json:"value"`
	WeightUnit               *int             `json:"unit"`
	MeasuresJSON             string           `json:"-"`
	GroupJSON                string           `json:"-"`
	PayloadHash              string           `json:"-"`
	Attempts                 int              `json:"attempts"`
	FirstReceivedAt          int64            `json:"received_at"`
	LastReceivedAt           int64            `json:"last_received_at"`
	HealthSyncAcknowledgedAt *int64           `json:"health_sync_acknowledged_at"`
	Measures                 []map[string]any `json:"measures,omitempty"`
	Group                    map[string]any   `json:"group,omitempty"`
}

// ReadingInput holds one parsed measurement group ready for atomic insertion.
type ReadingInput struct {
	ScaleID      int64
	UserID       *int64
	Attribution  string
	CandidateIDs []int64
	AttribStatus int
	Meastime     int64
	TimeQuality  string
	WeightValue  *int64
	WeightUnit   *int
	MeasuresJSON string
	GroupJSON    string
	PayloadHash  string
}

// AuditEntry represents a row in sync_audit.
type AuditEntry struct {
	ID         int64  `json:"id"`
	ScaleID    *int64 `json:"scale_id"`
	ScaleLabel string `json:"scale_label,omitempty"`
	Endpoint   string `json:"endpoint"`
	Outcome    string `json:"outcome"`
	Detail     string `json:"detail,omitempty"`
	ReceivedAt int64  `json:"received_at"`
}

// ReadingFilter constrains reading queries.
type ReadingFilter struct {
	UserID     *int64
	Unassigned bool
	WeightOnly bool
	SinceUnix  int64
	CursorTime int64
	CursorID   int64
	HasCursor  bool
	Limit      int
}

// Open opens (or creates) the SQLite database at path and applies migrations.
func Open(ctx context.Context, path string) (*Store, error) {
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	// SQLite handles concurrent readers best with WAL and single writer serialization.
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.init(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database handle.
func (s *Store) Close() error {
	return s.db.Close()
}

// Ping verifies database availability for health checks.
func (s *Store) Ping(ctx context.Context) error {
	var one int
	if err := s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}
	return nil
}

func (s *Store) init(ctx context.Context) error {
	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	for _, p := range pragmas {
		if _, err := s.db.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("apply pragma %q: %w", p, err)
		}
	}

	const schema = `
CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS admin_sessions (
	token TEXT PRIMARY KEY,
	expires_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS scales (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	label TEXT NOT NULL,
	model TEXT NOT NULL DEFAULT 'WBS13',
	mac TEXT NOT NULL UNIQUE,
	secret TEXT NOT NULL,
	firmware_version INTEGER NOT NULL DEFAULT 103,
	bootloader_version INTEGER NOT NULL DEFAULT 2,
	time_zone TEXT NOT NULL DEFAULT 'UTC',
	feature_mask INTEGER NOT NULL DEFAULT 0,
	beta_ws INTEGER NOT NULL DEFAULT 0,
	last_session_at INTEGER,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	short_name TEXT NOT NULL UNIQUE,
	height_cm REAL NOT NULL,
	birth_date TEXT NOT NULL,
	sex INTEGER NOT NULL DEFAULT 0,
	reference_weight_kg REAL NOT NULL DEFAULT 75.0,
	reference_weight_at INTEGER,
	active INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS scale_users (
	scale_id INTEGER NOT NULL REFERENCES scales(id) ON DELETE CASCADE,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	rank INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (scale_id, user_id)
);

CREATE TABLE IF NOT EXISTS challenges (
	nonce TEXT PRIMARY KEY,
	issued_at INTEGER NOT NULL,
	consumed_at INTEGER
);

CREATE TABLE IF NOT EXISTS device_sessions (
	token TEXT PRIMARY KEY,
	scale_id INTEGER NOT NULL REFERENCES scales(id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL,
	deleted_at INTEGER
);

CREATE TABLE IF NOT EXISTS readings (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	scale_id INTEGER NOT NULL REFERENCES scales(id) ON DELETE CASCADE,
	user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
	attribution TEXT NOT NULL,
	candidate_ids TEXT NOT NULL DEFAULT '[]',
	attribstatus INTEGER NOT NULL DEFAULT 0,
	meastime INTEGER NOT NULL,
	time_quality TEXT NOT NULL,
	weight_value INTEGER,
	weight_unit INTEGER,
	measures_json TEXT NOT NULL,
	group_json TEXT NOT NULL,
	payload_hash TEXT NOT NULL UNIQUE,
	attempts INTEGER NOT NULL DEFAULT 1,
	first_received_at INTEGER NOT NULL,
	last_received_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_readings_user_order ON readings(user_id, first_received_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_readings_scale ON readings(scale_id, first_received_at DESC);

CREATE TABLE IF NOT EXISTS health_sync_receipts (
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	reading_id INTEGER NOT NULL REFERENCES readings(id) ON DELETE CASCADE,
	synced_at INTEGER NOT NULL,
	PRIMARY KEY (user_id, reading_id)
);

CREATE TABLE IF NOT EXISTS events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	scale_id INTEGER NOT NULL REFERENCES scales(id) ON DELETE CASCADE,
	event_type INTEGER NOT NULL,
	epoch INTEGER NOT NULL,
	user_id INTEGER,
	data_json TEXT NOT NULL,
	payload_hash TEXT NOT NULL UNIQUE,
	attempts INTEGER NOT NULL DEFAULT 1,
	received_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sync_audit (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	scale_id INTEGER REFERENCES scales(id) ON DELETE SET NULL,
	endpoint TEXT NOT NULL,
	outcome TEXT NOT NULL,
	detail TEXT,
	received_at INTEGER NOT NULL
);
`
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	return nil
}

// --- Settings & Password Auth ---

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, 120_000, 32)
	if err != nil {
		return "", fmt.Errorf("derive password key: %w", err)
	}
	return fmt.Sprintf("pbkdf2$120000$%s$%s", hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

func verifyPassword(encoded, candidate string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2" {
		return false
	}
	iters, err := strconv.Atoi(parts[1])
	if err != nil || iters < 10_000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, candidate, salt, iters, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// Setting returns a setting value or empty string if unset.
func (s *Store) Setting(ctx context.Context, key string) (string, error) {
	var val string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("query setting %q: %w", key, err)
	}
	return val, nil
}

// SetSetting upserts a key/value setting.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
		key, value)
	if err != nil {
		return fmt.Errorf("set setting %q: %w", key, err)
	}
	return nil
}

// AdminConfigured reports whether an admin password has been set.
func (s *Store) AdminConfigured(ctx context.Context) (bool, error) {
	v, err := s.Setting(ctx, "admin_password_hash")
	if err != nil {
		return false, err
	}
	return v != "", nil
}

// SetAdminPassword hashes and stores the admin password.
func (s *Store) SetAdminPassword(ctx context.Context, password string) error {
	h, err := hashPassword(password)
	if err != nil {
		return err
	}
	return s.SetSetting(ctx, "admin_password_hash", h)
}

// SetSyncPassword hashes and stores a separate Sync / Readings API password.
func (s *Store) SetSyncPassword(ctx context.Context, password string) error {
	if password == "" {
		_, err := s.db.ExecContext(ctx, "DELETE FROM settings WHERE key='sync_password_hash'")
		return err
	}
	h, err := hashPassword(password)
	if err != nil {
		return err
	}
	return s.SetSetting(ctx, "sync_password_hash", h)
}

// VerifyAdminPassword checks the candidate against the stored admin password hash.
func (s *Store) VerifyAdminPassword(ctx context.Context, candidate string) (bool, error) {
	h, err := s.Setting(ctx, "admin_password_hash")
	if err != nil || h == "" {
		return false, err
	}
	return verifyPassword(h, candidate), nil
}

// VerifySyncPassword checks the candidate against the dedicated sync password hash,
// falling back to the admin password hash when no separate sync password is set.
func (s *Store) VerifySyncPassword(ctx context.Context, candidate string) (bool, error) {
	h, err := s.Setting(ctx, "sync_password_hash")
	if err != nil {
		return false, err
	}
	if h == "" {
		return s.VerifyAdminPassword(ctx, candidate)
	}
	return verifyPassword(h, candidate), nil
}

// CreateAdminSession issues a new browser session cookie token.
func (s *Store) CreateAdminSession(ctx context.Context, ttl time.Duration) (string, error) {
	token, err := randomHex(32)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	_, _ = s.db.ExecContext(ctx, "DELETE FROM admin_sessions WHERE expires_at < ?", now)
	if _, err := s.db.ExecContext(ctx,
		"INSERT INTO admin_sessions(token, expires_at) VALUES(?, ?)",
		token, now+int64(ttl.Seconds())); err != nil {
		return "", fmt.Errorf("create admin session: %w", err)
	}
	return token, nil
}

// ValidAdminSession verifies an admin session token is active.
func (s *Store) ValidAdminSession(ctx context.Context, token string) (bool, error) {
	if token == "" {
		return false, nil
	}
	var expires int64
	err := s.db.QueryRowContext(ctx, "SELECT expires_at FROM admin_sessions WHERE token=?", token).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check admin session: %w", err)
	}
	return expires > time.Now().Unix(), nil
}

// DeleteAdminSession revokes a browser session token.
func (s *Store) DeleteAdminSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM admin_sessions WHERE token=?", token)
	return err
}

// --- Scales ---

// UpsertScale enrolls a new scale or updates an existing scale by canonical MAC.
func (s *Store) UpsertScale(ctx context.Context, sc Scale) (*Scale, error) {
	mac := CanonicalMAC(sc.MAC)
	if mac == "" {
		return nil, errors.New("invalid scale MAC address")
	}
	if sc.Model == "" {
		sc.Model = "WBS13"
	}
	if sc.Label == "" {
		sc.Label = "Body Smart"
	}
	if sc.TimeZone == "" {
		sc.TimeZone = "UTC"
	}
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO scales(label, model, mac, secret, firmware_version, bootloader_version, time_zone, feature_mask, beta_ws, created_at)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(mac) DO UPDATE SET
	label=excluded.label,
	model=excluded.model,
	secret=CASE WHEN excluded.secret != '' THEN excluded.secret ELSE scales.secret END,
	firmware_version=CASE WHEN excluded.firmware_version > 0 THEN excluded.firmware_version ELSE scales.firmware_version END,
	bootloader_version=CASE WHEN excluded.bootloader_version > 0 THEN excluded.bootloader_version ELSE scales.bootloader_version END,
	time_zone=excluded.time_zone`,
		sc.Label, sc.Model, mac, sc.Secret, sc.FirmwareVersion, sc.BootloaderVersion, sc.TimeZone, sc.FeatureMask, sc.BetaWS, now)
	if err != nil {
		return nil, fmt.Errorf("upsert scale: %w", err)
	}
	return s.ScaleByMAC(ctx, mac)
}

// ScaleByMAC loads a scale by its MAC address.
func (s *Store) ScaleByMAC(ctx context.Context, mac string) (*Scale, error) {
	canon := CanonicalMAC(mac)
	if canon == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
SELECT id, label, model, mac, secret, firmware_version, bootloader_version, time_zone, feature_mask, beta_ws, last_session_at, created_at
FROM scales WHERE mac=?`, canon)
	sc, err := scanScale(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query scale by mac: %w", err)
	}
	sc.UserIDs, _ = s.scaleUserIDs(ctx, sc.ID)
	return sc, nil
}

// ScaleByID loads a scale by primary key.
func (s *Store) ScaleByID(ctx context.Context, id int64) (*Scale, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, label, model, mac, secret, firmware_version, bootloader_version, time_zone, feature_mask, beta_ws, last_session_at, created_at
FROM scales WHERE id=?`, id)
	sc, err := scanScale(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query scale %d: %w", id, err)
	}
	sc.UserIDs, _ = s.scaleUserIDs(ctx, sc.ID)
	return sc, nil
}

// Scales returns all enrolled scales.
func (s *Store) Scales(ctx context.Context) ([]Scale, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, label, model, mac, secret, firmware_version, bootloader_version, time_zone, feature_mask, beta_ws, last_session_at, created_at
FROM scales ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list scales: %w", err)
	}
	defer rows.Close()
	var out []Scale
	for rows.Next() {
		sc, err := scanScale(rows)
		if err != nil {
			return nil, fmt.Errorf("scan scale: %w", err)
		}
		out = append(out, *sc)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].UserIDs, _ = s.scaleUserIDs(ctx, out[i].ID)
	}
	return out, nil
}

// UpdateScaleSettings updates label, timezone, and assigned user IDs for a scale.
func (s *Store) UpdateScaleSettings(ctx context.Context, id int64, label, timeZone string, userIDs []int64) (*Scale, error) {
	if len(userIDs) > 8 {
		return nil, errors.New("a scale supports at most 8 users")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin update scale tx: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, "UPDATE scales SET label=?, time_zone=? WHERE id=?", label, timeZone, id)
	if err != nil {
		return nil, fmt.Errorf("update scale %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}

	if userIDs != nil {
		if _, err := tx.ExecContext(ctx, "DELETE FROM scale_users WHERE scale_id=?", id); err != nil {
			return nil, fmt.Errorf("clear scale roster: %w", err)
		}
		for rank, uid := range userIDs {
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO scale_users(scale_id, user_id, rank) VALUES(?, ?, ?)", id, uid, rank); err != nil {
				return nil, fmt.Errorf("assign user %d to scale %d: %w", uid, id, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit update scale: %w", err)
	}
	return s.ScaleByID(ctx, id)
}

// DeleteScale removes an enrolled scale.
func (s *Store) DeleteScale(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM scales WHERE id=?", id)
	if err != nil {
		return fmt.Errorf("delete scale %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) scaleUserIDs(ctx context.Context, scaleID int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT user_id FROM scale_users WHERE scale_id=? ORDER BY rank ASC, user_id ASC", scaleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// RosterUsers returns the active household users assigned to scaleID (up to 8).
// If no explicit mapping exists in scale_users yet, all active users (up to 8) are returned
// so single-household setups work immediately out of the box.
func (s *Store) RosterUsers(ctx context.Context, scaleID int64) ([]User, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM scale_users WHERE scale_id=?", scaleID).Scan(&count); err != nil {
		return nil, fmt.Errorf("count scale roster: %w", err)
	}
	var rows *sql.Rows
	var err error
	if count > 0 {
		rows, err = s.db.QueryContext(ctx, `
SELECT u.id, u.name, u.short_name, u.height_cm, u.birth_date, u.sex, u.reference_weight_kg, u.reference_weight_at, u.active, u.created_at
FROM users u
JOIN scale_users su ON su.user_id = u.id
WHERE su.scale_id = ? AND u.active = 1
ORDER BY su.rank ASC, u.id ASC
LIMIT 8`, scaleID)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT id, name, short_name, height_cm, birth_date, sex, reference_weight_kg, reference_weight_at, active, created_at
FROM users
WHERE active = 1
ORDER BY id ASC
LIMIT 8`)
	}
	if err != nil {
		return nil, fmt.Errorf("query roster users: %w", err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// --- Users ---

// CreateUser adds a household user.
func (s *Store) CreateUser(ctx context.Context, u User) (*User, error) {
	short := strings.ToUpper(strings.TrimSpace(u.ShortName))
	if len(short) != 3 {
		return nil, errors.New("short_name must be exactly 3 ASCII letters (e.g. IAN)")
	}
	name := strings.TrimSpace(u.Name)
	if name == "" {
		name = short
	}
	if u.HeightCM < 50 || u.HeightCM > 250 {
		return nil, errors.New("height_cm must be between 50 and 250")
	}
	if u.ReferenceWeightKG <= 0 {
		u.ReferenceWeightKG = 75.0
	}
	now := time.Now().Unix()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO users(name, short_name, height_cm, birth_date, sex, reference_weight_kg, active, created_at)
VALUES(?, ?, ?, ?, ?, ?, 1, ?)`,
		name, short, u.HeightCM, u.BirthDate, u.Sex, u.ReferenceWeightKG, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrConflict
		}
		return nil, fmt.Errorf("create user: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.UserByID(ctx, id)
}

// UpdateUser updates an existing household user.
func (s *Store) UpdateUser(ctx context.Context, u User) (*User, error) {
	short := strings.ToUpper(strings.TrimSpace(u.ShortName))
	if len(short) != 3 {
		return nil, errors.New("short_name must be exactly 3 letters")
	}
	active := 0
	if u.Active {
		active = 1
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE users SET name=?, short_name=?, height_cm=?, birth_date=?, sex=?, reference_weight_kg=?, active=?
WHERE id=?`,
		strings.TrimSpace(u.Name), short, u.HeightCM, u.BirthDate, u.Sex, u.ReferenceWeightKG, active, u.ID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrConflict
		}
		return nil, fmt.Errorf("update user %d: %w", u.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return s.UserByID(ctx, u.ID)
}

// DeleteUser removes a household user.
func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM users WHERE id=?", id)
	if err != nil {
		return fmt.Errorf("delete user %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Users returns all household users.
func (s *Store) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, name, short_name, height_cm, birth_date, sex, reference_weight_kg, reference_weight_at, active, created_at
FROM users ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// UserByID loads a user by numeric ID.
func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, name, short_name, height_cm, birth_date, sex, reference_weight_kg, reference_weight_at, active, created_at
FROM users WHERE id=?`, id)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query user %d: %w", id, err)
	}
	return u, nil
}

// UserByRef resolves either a numeric user ID or a 3-letter short_name (case-insensitive).
func (s *Store) UserByRef(ctx context.Context, ref string) (*User, error) {
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil && id > 0 {
		return s.UserByID(ctx, id)
	}
	row := s.db.QueryRowContext(ctx, `
SELECT id, name, short_name, height_cm, birth_date, sex, reference_weight_kg, reference_weight_at, active, created_at
FROM users WHERE UPPER(short_name)=UPPER(?)`, ref)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query user ref %q: %w", ref, err)
	}
	return u, nil
}

// --- Challenges & Device Sessions ---

// IssueChallenge creates a fresh 24-hex-character nonce valid for ttl.
func (s *Store) IssueChallenge(ctx context.Context, ttl time.Duration) (string, error) {
	now := time.Now().Unix()
	cutoff := now - int64(ttl.Seconds())
	_, _ = s.db.ExecContext(ctx, "DELETE FROM challenges WHERE issued_at < ? OR consumed_at IS NOT NULL", cutoff)

	nonce, err := randomHex(12)
	if err != nil {
		return "", err
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO challenges(nonce, issued_at) VALUES(?, ?)", nonce, now); err != nil {
		return "", fmt.Errorf("insert challenge: %w", err)
	}
	return nonce, nil
}

// ActiveChallenges returns all unconsumed, unexpired nonces (newest first).
func (s *Store) ActiveChallenges(ctx context.Context, ttl time.Duration) ([]string, error) {
	cutoff := time.Now().Unix() - int64(ttl.Seconds())
	rows, err := s.db.QueryContext(ctx,
		"SELECT nonce FROM challenges WHERE consumed_at IS NULL AND issued_at >= ? ORDER BY issued_at DESC LIMIT 1024",
		cutoff)
	if err != nil {
		return nil, fmt.Errorf("list active challenges: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// OpenDeviceSession atomically consumes nonce, records a device session token,
// updates scale metadata, and writes a sync_audit entry.
func (s *Store) OpenDeviceSession(ctx context.Context, scaleID int64, nonce string, reportedFW int, ttl time.Duration) (string, error) {
	token, err := randomHex(12)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin session tx: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx,
		"UPDATE challenges SET consumed_at=? WHERE nonce=? AND consumed_at IS NULL",
		now, nonce)
	if err != nil {
		return "", fmt.Errorf("consume nonce: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", errors.New("nonce already consumed or missing")
	}

	if _, err := tx.ExecContext(ctx,
		"INSERT INTO device_sessions(token, scale_id, expires_at) VALUES(?, ?, ?)",
		token, scaleID, now+int64(ttl.Seconds())); err != nil {
		return "", fmt.Errorf("insert device session: %w", err)
	}
	if reportedFW > 0 {
		_, _ = tx.ExecContext(ctx, "UPDATE scales SET last_session_at=?, firmware_version=? WHERE id=?", now, reportedFW, scaleID)
	} else {
		_, _ = tx.ExecContext(ctx, "UPDATE scales SET last_session_at=? WHERE id=?", now, scaleID)
	}
	_, _ = tx.ExecContext(ctx,
		"INSERT INTO sync_audit(scale_id, endpoint, outcome, received_at) VALUES(?, 'session', 'opened', ?)",
		scaleID, now)

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit device session: %w", err)
	}
	return token, nil
}

// DeviceSessionScale validates an active session token and returns its scale.
func (s *Store) DeviceSessionScale(ctx context.Context, token string) (*Scale, error) {
	if len(token) != 24 {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
SELECT sc.id, sc.label, sc.model, sc.mac, sc.secret, sc.firmware_version, sc.bootloader_version, sc.time_zone, sc.feature_mask, sc.beta_ws, sc.last_session_at, sc.created_at
FROM device_sessions ds
JOIN scales sc ON sc.id = ds.scale_id
WHERE ds.token = ? AND ds.deleted_at IS NULL AND ds.expires_at > ?`,
		token, time.Now().Unix())
	sc, err := scanScale(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lookup device session: %w", err)
	}
	return sc, nil
}

// CloseDeviceSession marks a device session deleted (idempotent for retries).
func (s *Store) CloseDeviceSession(ctx context.Context, token string) error {
	var scaleID int64
	var deletedAt sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		"SELECT scale_id, deleted_at FROM device_sessions WHERE token=? AND expires_at > ?",
		token, time.Now().Unix()).Scan(&scaleID, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("query session to close: %w", err)
	}
	now := time.Now().Unix()
	if !deletedAt.Valid {
		_, _ = s.db.ExecContext(ctx, "UPDATE device_sessions SET deleted_at=? WHERE token=? AND deleted_at IS NULL", now, token)
		_ = s.LogAudit(ctx, &scaleID, "session", "closed", "")
	} else {
		_ = s.LogAudit(ctx, &scaleID, "session", "close retry", "")
	}
	return nil
}

// --- Readings, Events & Audit ---

// StoreReadings atomically persists a batch of measurement groups, deduplicating
// by payload_hash, updating reference weight for recognized users, and logging audit.
func (s *Store) StoreReadings(ctx context.Context, scaleID int64, items []ReadingInput) (newCount, dupCount int, err error) {
	now := time.Now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin readings tx: %w", err)
	}
	defer tx.Rollback()

	var refreshUserID *int64
	for _, it := range items {
		var existing int
		qErr := tx.QueryRowContext(ctx, "SELECT 1 FROM readings WHERE payload_hash=?", it.PayloadHash).Scan(&existing)
		if qErr == nil {
			dupCount++
		} else {
			newCount++
		}
		candJSON, _ := json.Marshal(it.CandidateIDs)
		if len(it.CandidateIDs) == 0 {
			candJSON = []byte("[]")
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO readings(
	scale_id, user_id, attribution, candidate_ids, attribstatus, meastime, time_quality,
	weight_value, weight_unit, measures_json, group_json, payload_hash, first_received_at, last_received_at
) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(payload_hash) DO UPDATE SET
	attempts = attempts + 1,
	last_received_at = excluded.last_received_at`,
			it.ScaleID, it.UserID, it.Attribution, string(candJSON), it.AttribStatus,
			it.Meastime, it.TimeQuality, it.WeightValue, it.WeightUnit,
			it.MeasuresJSON, it.GroupJSON, it.PayloadHash, now, now); err != nil {
			return 0, 0, fmt.Errorf("insert reading: %w", err)
		}
		if it.UserID != nil && it.WeightValue != nil && it.WeightUnit != nil {
			refreshUserID = it.UserID
		}
	}

	if refreshUserID != nil {
		if err := refreshRecognitionWeightTx(ctx, tx, *refreshUserID); err != nil {
			return 0, 0, err
		}
	}

	detail := fmt.Sprintf("new=%d;duplicates=%d", newCount, dupCount)
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO sync_audit(scale_id, endpoint, outcome, detail, received_at) VALUES(?, 'measure', 'committed', ?, ?)",
		scaleID, detail, now); err != nil {
		return 0, 0, fmt.Errorf("log measure audit: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit readings tx: %w", err)
	}
	return newCount, dupCount, nil
}

func refreshRecognitionWeightTx(ctx context.Context, tx *sql.Tx, userID int64) error {
	var wVal int64
	var wUnit int
	var orderTime int64
	err := tx.QueryRowContext(ctx, `
SELECT weight_value, weight_unit,
	CASE WHEN time_quality='trusted' THEN meastime ELSE first_received_at END AS ord
FROM readings
WHERE user_id=? AND weight_value IS NOT NULL
ORDER BY ord DESC, id DESC
LIMIT 1`, userID).Scan(&wVal, &wUnit, &orderTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("query latest weight for user %d: %w", userID, err)
	}
	kg, err := strconv.ParseFloat(fmt.Sprintf("%de%d", wVal, wUnit), 64)
	if err != nil || kg <= 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx,
		"UPDATE users SET reference_weight_kg=?, reference_weight_at=? WHERE id=?",
		kg, orderTime, userID)
	return err
}

// AssignReading attributes a reading (and any sibling groups at the same timestamp
// from the same scale, e.g. heart-rate group) to a household user.
func (s *Store) AssignReading(ctx context.Context, readingID int64, userID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin assign reading tx: %w", err)
	}
	defer tx.Rollback()

	var scaleID, meastime int64
	if err := tx.QueryRowContext(ctx, "SELECT scale_id, meastime FROM readings WHERE id=?", readingID).Scan(&scaleID, &meastime); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE readings SET user_id=?, attribution='manual' WHERE id=? OR (scale_id=? AND meastime=? AND user_id IS NULL)",
		userID, readingID, scaleID, meastime); err != nil {
		return fmt.Errorf("assign reading: %w", err)
	}
	if err := refreshRecognitionWeightTx(ctx, tx, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// Readings queries measurement groups newest-first with cursor pagination.
func (s *Store) Readings(ctx context.Context, f ReadingFilter) ([]Reading, error) {
	limit := f.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}

	var where []string
	var args []any
	if f.UserID != nil {
		where = append(where, "r.user_id = ?")
		args = append(args, *f.UserID)
	} else if f.Unassigned {
		where = append(where, "r.user_id IS NULL")
	}
	if f.WeightOnly {
		where = append(where, "r.weight_value IS NOT NULL")
	}
	if f.SinceUnix > 0 {
		where = append(where, "(CASE WHEN r.time_quality='trusted' THEN r.meastime ELSE r.first_received_at END) >= ?")
		args = append(args, f.SinceUnix)
	}
	if f.HasCursor {
		where = append(where, "((CASE WHEN r.time_quality='trusted' THEN r.meastime ELSE r.first_received_at END) < ? OR ((CASE WHEN r.time_quality='trusted' THEN r.meastime ELSE r.first_received_at END) = ? AND r.id < ?))")
		args = append(args, f.CursorTime, f.CursorTime, f.CursorID)
	}

	query := `
SELECT r.id, r.scale_id, s.label, r.user_id, r.attribution, r.candidate_ids, r.attribstatus,
	r.meastime, r.time_quality, r.weight_value, r.weight_unit, r.measures_json, r.group_json,
	r.payload_hash, r.attempts, r.first_received_at, r.last_received_at, h.synced_at
FROM readings r
JOIN scales s ON s.id = r.scale_id
LEFT JOIN health_sync_receipts h ON h.user_id = r.user_id AND h.reading_id = r.id`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += `
ORDER BY (CASE WHEN r.time_quality='trusted' THEN r.meastime ELSE r.first_received_at END) DESC, r.id DESC
LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query readings: %w", err)
	}
	defer rows.Close()

	var out []Reading
	for rows.Next() {
		r, err := scanReading(rows)
		if err != nil {
			return nil, fmt.Errorf("scan reading: %w", err)
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// NextHealthSyncReading returns the oldest unacknowledged weight reading for userID.
func (s *Store) NextHealthSyncReading(ctx context.Context, userID int64, sinceUnix int64) (*Reading, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT r.id, r.scale_id, s.label, r.user_id, r.attribution, r.candidate_ids, r.attribstatus,
	r.meastime, r.time_quality, r.weight_value, r.weight_unit, r.measures_json, r.group_json,
	r.payload_hash, r.attempts, r.first_received_at, r.last_received_at, h.synced_at
FROM readings r
JOIN scales s ON s.id = r.scale_id
LEFT JOIN health_sync_receipts h ON h.user_id = ? AND h.reading_id = r.id
WHERE r.user_id = ? AND r.weight_value IS NOT NULL AND h.reading_id IS NULL AND r.first_received_at >= ?
ORDER BY r.id ASC
LIMIT 1`, userID, userID, sinceUnix)
	r, err := scanReading(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query next health sync reading: %w", err)
	}
	return r, nil
}

// SiblingReadings returns all readings from the same scale, user, and measurement
// timestamp (for example, the WBS13 heart-rate group paired with a weight+BIA group).
func (s *Store) SiblingReadings(ctx context.Context, scaleID, userID, meastime int64) ([]Reading, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT r.id, r.scale_id, s.label, r.user_id, r.attribution, r.candidate_ids, r.attribstatus,
	r.meastime, r.time_quality, r.weight_value, r.weight_unit, r.measures_json, r.group_json,
	r.payload_hash, r.attempts, r.first_received_at, r.last_received_at, h.synced_at
FROM readings r
JOIN scales s ON s.id = r.scale_id
LEFT JOIN health_sync_receipts h ON h.user_id = r.user_id AND h.reading_id = r.id
WHERE r.scale_id = ? AND r.user_id = ? AND r.meastime = ?
ORDER BY r.id ASC`, scaleID, userID, meastime)
	if err != nil {
		return nil, fmt.Errorf("query sibling readings: %w", err)
	}
	defer rows.Close()

	var out []Reading
	for rows.Next() {
		r, err := scanReading(rows)
		if err != nil {
			return nil, fmt.Errorf("scan sibling reading: %w", err)
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// AckHealthSyncReading records that readingID (and any same-timestamp sibling groups
// such as heart rate) was imported into Apple Health for userID.
func (s *Store) AckHealthSyncReading(ctx context.Context, userID, readingID int64) error {
	var scaleID, meastime int64
	err := s.db.QueryRowContext(ctx,
		"SELECT scale_id, meastime FROM readings WHERE id=? AND user_id=? AND weight_value IS NOT NULL",
		readingID, userID).Scan(&scaleID, &meastime)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("verify reading for ack: %w", err)
	}
	now := time.Now().Unix()
	if _, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO health_sync_receipts(user_id, reading_id, synced_at)
SELECT ?, id, ? FROM readings WHERE scale_id = ? AND user_id = ? AND meastime = ?`,
		userID, now, scaleID, userID, meastime); err != nil {
		return fmt.Errorf("record health sync receipt: %w", err)
	}
	return nil
}

// RequeueHealthSync clears Apple Health receipts for a user so readings can be re-imported.
func (s *Store) RequeueHealthSync(ctx context.Context, userID int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM health_sync_receipts WHERE user_id=?", userID)
	if err != nil {
		return 0, fmt.Errorf("requeue health sync: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// StoreEvent deduplicates and stores a /v2/event fire request.
func (s *Store) StoreEvent(ctx context.Context, scaleID int64, eventType int, epoch int64, userID *int64, dataJSON, payloadHash string) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO events(scale_id, event_type, epoch, user_id, data_json, payload_hash, received_at)
VALUES(?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(payload_hash) DO UPDATE SET attempts = attempts + 1`,
		scaleID, eventType, epoch, userID, dataJSON, payloadHash, now)
	if err != nil {
		return fmt.Errorf("store event: %w", err)
	}
	return s.LogAudit(ctx, &scaleID, "event", "committed", "")
}

// LogAudit appends a sync_audit entry.
func (s *Store) LogAudit(ctx context.Context, scaleID *int64, endpoint, outcome, detail string) error {
	var det any
	if detail != "" {
		det = detail
	}
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO sync_audit(scale_id, endpoint, outcome, detail, received_at) VALUES(?, ?, ?, ?, ?)",
		scaleID, endpoint, outcome, det, time.Now().Unix())
	return err
}

// RecentAudit returns the newest sync_audit entries.
func (s *Store) RecentAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT a.id, a.scale_id, COALESCE(s.label, ''), a.endpoint, a.outcome, COALESCE(a.detail, ''), a.received_at
FROM sync_audit a
LEFT JOIN scales s ON s.id = a.scale_id
ORDER BY a.id DESC
LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("query audit log: %w", err)
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var sid sql.NullInt64
		if err := rows.Scan(&e.ID, &sid, &e.ScaleLabel, &e.Endpoint, &e.Outcome, &e.Detail, &e.ReceivedAt); err != nil {
			return nil, err
		}
		if sid.Valid {
			v := sid.Int64
			e.ScaleID = &v
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- Helpers ---

// CanonicalMAC normalizes a MAC address to 12 uppercase hex chars, or returns "" if invalid.
func CanonicalMAC(raw string) string {
	s := strings.ToUpper(strings.NewReplacer(":", "", "-", "", " ", "").Replace(strings.TrimSpace(raw)))
	if len(s) != 12 {
		return ""
	}
	for i := 0; i < 12; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'F')) {
			return ""
		}
	}
	return s
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanScale(row scanner) (*Scale, error) {
	var sc Scale
	var lastSess sql.NullInt64
	if err := row.Scan(
		&sc.ID, &sc.Label, &sc.Model, &sc.MAC, &sc.Secret,
		&sc.FirmwareVersion, &sc.BootloaderVersion, &sc.TimeZone,
		&sc.FeatureMask, &sc.BetaWS, &lastSess, &sc.CreatedAt,
	); err != nil {
		return nil, err
	}
	if lastSess.Valid {
		v := lastSess.Int64
		sc.LastSessionAt = &v
	}
	return &sc, nil
}

func scanUser(row scanner) (*User, error) {
	var u User
	var refAt sql.NullInt64
	var active int
	if err := row.Scan(
		&u.ID, &u.Name, &u.ShortName, &u.HeightCM, &u.BirthDate,
		&u.Sex, &u.ReferenceWeightKG, &refAt, &active, &u.CreatedAt,
	); err != nil {
		return nil, err
	}
	u.Active = active == 1
	if refAt.Valid {
		v := refAt.Int64
		u.ReferenceWeightAt = &v
	}
	return &u, nil
}

func scanReading(row scanner) (*Reading, error) {
	var r Reading
	var uid sql.NullInt64
	var candJSON string
	var wVal sql.NullInt64
	var wUnit sql.NullInt64
	var ackAt sql.NullInt64
	if err := row.Scan(
		&r.ID, &r.ScaleID, &r.ScaleLabel, &uid, &r.Attribution, &candJSON, &r.AttribStatus,
		&r.Meastime, &r.TimeQuality, &wVal, &wUnit, &r.MeasuresJSON, &r.GroupJSON,
		&r.PayloadHash, &r.Attempts, &r.FirstReceivedAt, &r.LastReceivedAt, &ackAt,
	); err != nil {
		return nil, err
	}
	if uid.Valid {
		v := uid.Int64
		r.UserID = &v
	}
	if wVal.Valid {
		v := wVal.Int64
		r.WeightValue = &v
	}
	if wUnit.Valid {
		v := int(wUnit.Int64)
		r.WeightUnit = &v
	}
	if ackAt.Valid {
		v := ackAt.Int64
		r.HealthSyncAcknowledgedAt = &v
	}
	_ = json.Unmarshal([]byte(candJSON), &r.CandidateIDs)
	if r.CandidateIDs == nil {
		r.CandidateIDs = []int64{}
	}
	_ = json.Unmarshal([]byte(r.MeasuresJSON), &r.Measures)
	_ = json.Unmarshal([]byte(r.GroupJSON), &r.Group)
	return &r, nil
}
