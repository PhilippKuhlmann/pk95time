// Package store keeps the configuration, the sources, client counters and statistics in SQLite.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned for an unknown id.
var ErrNotFound = errors.New("not found")

const dsnOptions = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)" +
	"&_pragma=synchronous(NORMAL)&_txlock=immediate"

const schemaVersion = 1

const schema = `
CREATE TABLE IF NOT EXISTS kv (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sources (
	id INTEGER PRIMARY KEY,
	kind TEXT NOT NULL,
	preset TEXT NOT NULL DEFAULT '',
	address TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	nts INTEGER NOT NULL DEFAULT 0,
	iburst INTEGER NOT NULL DEFAULT 1,
	prefer INTEGER NOT NULL DEFAULT 0,
	max_sources INTEGER NOT NULL DEFAULT 0,
	min_poll INTEGER NOT NULL DEFAULT 6,
	max_poll INTEGER NOT NULL DEFAULT 10,
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS clients (
	address TEXT PRIMARY KEY,
	family TEXT NOT NULL,
	requests_total INTEGER NOT NULL DEFAULT 0,
	dropped_total INTEGER NOT NULL DEFAULT 0,
	interval_log INTEGER NOT NULL DEFAULT 127,
	first_seen_at INTEGER NOT NULL,
	last_seen_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS client_hits (
	bucket INTEGER NOT NULL,
	address TEXT NOT NULL,
	requests INTEGER NOT NULL,
	dropped INTEGER NOT NULL,
	PRIMARY KEY (bucket, address)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS client_hits_hourly (
	bucket INTEGER NOT NULL,
	address TEXT NOT NULL,
	requests INTEGER NOT NULL,
	dropped INTEGER NOT NULL,
	PRIMARY KEY (bucket, address)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS samples (
	at INTEGER PRIMARY KEY,
	offset_ms REAL NOT NULL,
	rms_offset_ms REAL NOT NULL,
	frequency_ppm REAL NOT NULL,
	stratum INTEGER NOT NULL,
	state_rank INTEGER NOT NULL
);
`

// Store is the database.
type Store struct {
	db *sql.DB
}

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?"+dsnOptions)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Ping checks the database.
func (s *Store) Ping() error {
	var one int
	return s.db.QueryRow("SELECT 1").Scan(&one)
}

// Checkpoint writes the WAL into the main file (backup prepare).
func (s *Store) Checkpoint() error {
	_, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

// ---------------------------------------------------------------- key/value (JSON)

// GetJSON reads key into v. false: the key does not exist.
func (s *Store) GetJSON(key string, v any) (bool, error) {
	var raw string
	err := s.db.QueryRow("SELECT value FROM kv WHERE key = ?", key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(raw), v)
}

// PutJSON stores v under key.
func (s *Store) PutJSON(key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("INSERT INTO kv(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		key, string(b))
	return err
}

// DeleteKey removes key; a missing key is no error.
func (s *Store) DeleteKey(key string) error {
	_, err := s.db.Exec("DELETE FROM kv WHERE key = ?", key)
	return err
}

// ---------------------------------------------------------------- sources

// Source is a configured time source (without live data).
type Source struct {
	ID         int64  `json:"id"`
	Kind       string `json:"kind"` // pool | server | preset
	Preset     string `json:"preset"`
	Address    string `json:"address"`
	Name       string `json:"name"`
	NTS        bool   `json:"nts"`
	IBurst     bool   `json:"iburst"`
	Prefer     bool   `json:"prefer"`
	MaxSources int    `json:"max_sources"`
	MinPoll    int    `json:"min_poll"`
	MaxPoll    int    `json:"max_poll"`
	Enabled    bool   `json:"enabled"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

const sourceCols = "id, kind, preset, address, name, nts, iburst, prefer, max_sources, min_poll, max_poll, enabled, created_at, updated_at"

func scanSource(row interface{ Scan(...any) error }) (Source, error) {
	var x Source
	err := row.Scan(&x.ID, &x.Kind, &x.Preset, &x.Address, &x.Name, &x.NTS, &x.IBurst, &x.Prefer, &x.MaxSources,
		&x.MinPoll, &x.MaxPoll, &x.Enabled, &x.CreatedAt, &x.UpdatedAt)
	return x, err
}

// ListSources returns all sources ordered by id.
func (s *Store) ListSources() ([]Source, error) {
	rows, err := s.db.Query("SELECT " + sourceCols + " FROM sources ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Source{}
	for rows.Next() {
		x, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// GetSource returns one source.
func (s *Store) GetSource(id int64) (Source, error) {
	x, err := scanSource(s.db.QueryRow("SELECT "+sourceCols+" FROM sources WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Source{}, ErrNotFound
	}
	return x, err
}

// CreateSource inserts x and returns it with its id.
func (s *Store) CreateSource(x Source) (Source, error) {
	res, err := s.db.Exec(`INSERT INTO sources(kind, preset, address, name, nts, iburst, prefer, max_sources,
		min_poll, max_poll, enabled, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		x.Kind, x.Preset, x.Address, x.Name, x.NTS, x.IBurst, x.Prefer, x.MaxSources, x.MinPoll, x.MaxPoll,
		x.Enabled, x.CreatedAt, x.UpdatedAt)
	if err != nil {
		return Source{}, err
	}
	x.ID, err = res.LastInsertId()
	return x, err
}

// UpdateSource writes the changeable fields of x.
func (s *Store) UpdateSource(x Source) error {
	res, err := s.db.Exec(`UPDATE sources SET address = ?, name = ?, nts = ?, iburst = ?, prefer = ?,
		max_sources = ?, min_poll = ?, max_poll = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		x.Address, x.Name, x.NTS, x.IBurst, x.Prefer, x.MaxSources, x.MinPoll, x.MaxPoll, x.Enabled, x.UpdatedAt, x.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSource removes a source.
func (s *Store) DeleteSource(id int64) error {
	res, err := s.db.Exec("DELETE FROM sources WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------- clients

// ClientDelta is what one poll of `chronyc clients -r` reports for one address.
type ClientDelta struct {
	Address     string
	Family      string
	Requests    int64
	Dropped     int64
	IntervalLog int   // log2 seconds, 127 = unknown
	LastSeenAt  int64 // ms
}

const (
	fiveMin = int64(5 * 60 * 1000)
	hourMS  = int64(60 * 60 * 1000)
	dayMS   = 24 * hourMS
)

// RecordClients adds the counters of one poll at now (ms).
func (s *Store) RecordClients(now int64, deltas []ClientDelta) error {
	if len(deltas) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	b5, bh := now-now%fiveMin, now-now%hourMS
	for _, d := range deltas {
		if d.Requests == 0 && d.Dropped == 0 {
			// Only seen before the last reset: keep the interval and last contact fresh.
			if _, err := tx.Exec(`UPDATE clients SET last_seen_at = MAX(last_seen_at, ?),
				interval_log = CASE WHEN ? < 127 THEN ? ELSE interval_log END WHERE address = ?`,
				d.LastSeenAt, d.IntervalLog, d.IntervalLog, d.Address); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(`INSERT INTO clients(address, family, requests_total, dropped_total, interval_log,
			first_seen_at, last_seen_at) VALUES(?,?,?,?,?,?,?)
			ON CONFLICT(address) DO UPDATE SET requests_total = requests_total + excluded.requests_total,
			dropped_total = dropped_total + excluded.dropped_total,
			interval_log = CASE WHEN excluded.interval_log < 127 THEN excluded.interval_log ELSE interval_log END,
			last_seen_at = MAX(last_seen_at, excluded.last_seen_at)`,
			d.Address, d.Family, d.Requests, d.Dropped, d.IntervalLog, d.LastSeenAt, d.LastSeenAt); err != nil {
			return err
		}
		for _, q := range []struct {
			table  string
			bucket int64
		}{{"client_hits", b5}, {"client_hits_hourly", bh}} {
			if _, err := tx.Exec(`INSERT INTO `+q.table+`(bucket, address, requests, dropped) VALUES(?,?,?,?)
				ON CONFLICT(bucket, address) DO UPDATE SET requests = requests + excluded.requests,
				dropped = dropped + excluded.dropped`, q.bucket, d.Address, d.Requests, d.Dropped); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Client is one row of GET /api/clients.
type Client struct {
	Address       string `json:"address"`
	Name          string `json:"name"`
	Family        string `json:"family"`
	Requests      int64  `json:"requests"`
	Dropped       int64  `json:"dropped"`
	IntervalS     int64  `json:"interval_s"`
	RequestsTotal int64  `json:"requests_total"`
	DroppedTotal  int64  `json:"dropped_total"`
	FirstSeenAt   int64  `json:"first_seen_at"`
	LastSeenAt    int64  `json:"last_seen_at"`
	LastSeenS     int64  `json:"last_seen_s"`
}

// hitsTable picks the 5-minute table for windows up to 47 hours (it keeps 48 h).
func hitsTable(windowMS int64) string {
	if windowMS <= 47*hourMS {
		return "client_hits"
	}
	return "client_hits_hourly"
}

// ListClients returns the clients seen since now-window, most recent first. search filters the
// address (names are resolved by the caller).
func (s *Store) ListClients(now, window int64) ([]Client, error) {
	since := now - window
	table := hitsTable(window)
	bucketSince := since - since%fiveMin
	if table == "client_hits_hourly" {
		bucketSince = since - since%hourMS
	}
	rows, err := s.db.Query(`SELECT c.address, c.family, COALESCE(h.req, 0), COALESCE(h.drp, 0), c.interval_log,
		c.requests_total, c.dropped_total, c.first_seen_at, c.last_seen_at
		FROM clients c LEFT JOIN (SELECT address, SUM(requests) AS req, SUM(dropped) AS drp FROM `+table+`
			WHERE bucket >= ? GROUP BY address) h ON h.address = c.address
		WHERE c.last_seen_at >= ? ORDER BY c.last_seen_at DESC, c.address`, bucketSince, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Client{}
	for rows.Next() {
		var c Client
		var il int
		if err := rows.Scan(&c.Address, &c.Family, &c.Requests, &c.Dropped, &il, &c.RequestsTotal, &c.DroppedTotal,
			&c.FirstSeenAt, &c.LastSeenAt); err != nil {
			return nil, err
		}
		if il >= 0 && il < 40 {
			c.IntervalS = int64(1) << il
		}
		c.LastSeenS = max((now-c.LastSeenAt)/1000, 0)
		out = append(out, c)
	}
	return out, rows.Err()
}

// ClientTotals are the dashboard figures for a window.
type ClientTotals struct {
	Active   int64 `json:"active_24h"`
	Requests int64 `json:"requests_24h"`
	Dropped  int64 `json:"dropped_24h"`
}

// ClientWindowTotals sums the 5-minute table over the last window (at most 47 h).
func (s *Store) ClientWindowTotals(now, window int64) (ClientTotals, error) {
	since := now - window
	var t ClientTotals
	err := s.db.QueryRow(`SELECT COUNT(DISTINCT address), COALESCE(SUM(requests), 0), COALESCE(SUM(dropped), 0)
		FROM client_hits WHERE bucket >= ?`, since-since%fiveMin).Scan(&t.Active, &t.Requests, &t.Dropped)
	return t, err
}

// ClearClients deletes all stored client counters.
func (s *Store) ClearClients() error {
	for _, q := range []string{"DELETE FROM clients", "DELETE FROM client_hits", "DELETE FROM client_hits_hourly"} {
		if _, err := s.db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- samples and statistics

// Sample is one minute of the clock state.
type Sample struct {
	At           int64
	OffsetMS     float64
	RMSOffsetMS  float64
	FrequencyPPM float64
	Stratum      int
	StateRank    int // see StateRank
}

// AddSample stores one sample.
func (s *Store) AddSample(x Sample) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO samples(at, offset_ms, rms_offset_ms, frequency_ppm, stratum, state_rank)
		VALUES(?,?,?,?,?,?)`, x.At, x.OffsetMS, x.RMSOffsetMS, x.FrequencyPPM, x.Stratum, x.StateRank)
	return err
}

// Prune deletes samples, hourly hits and clients older than days, and 5-minute hits older than 48 h.
func (s *Store) Prune(now int64, days int) error {
	cut := now - int64(days)*dayMS
	for _, q := range []struct {
		sql string
		arg int64
	}{
		{"DELETE FROM samples WHERE at < ?", cut},
		{"DELETE FROM client_hits_hourly WHERE bucket < ?", cut},
		{"DELETE FROM client_hits WHERE bucket < ?", now - 48*hourMS},
		{"DELETE FROM clients WHERE last_seen_at < ?", cut},
	} {
		if _, err := s.db.Exec(q.sql, q.arg); err != nil {
			return err
		}
	}
	return nil
}

// OffsetPoint is one point of the offset history.
type OffsetPoint struct {
	At           int64   `json:"at"`
	OffsetMS     float64 `json:"offset_ms"`
	RMSOffsetMS  float64 `json:"rms_offset_ms"`
	FrequencyPPM float64 `json:"frequency_ppm"`
	Stratum      int     `json:"stratum"`
	State        string  `json:"state"`
}

// RequestPoint is one point of the request history.
type RequestPoint struct {
	At       int64 `json:"at"`
	Requests int64 `json:"requests"`
	Dropped  int64 `json:"dropped"`
	Clients  int64 `json:"clients"`
}

// Range is one of the statistics ranges.
type Range struct {
	Name   string
	Window int64
	Step   int64
}

// Ranges of GET /api/stats.
var Ranges = map[string]Range{
	"24h": {"24h", dayMS, fiveMin},
	"7d":  {"7d", 7 * dayMS, hourMS},
	"30d": {"30d", 30 * dayMS, hourMS},
	"90d": {"90d", 90 * dayMS, dayMS},
}

// State ranks, worse is higher (the worst state of an interval wins).
var stateNames = []string{"synced", "starting", "local", "unsynced"}

// StateName maps a state rank to its name.
func StateName(rank int) string {
	if rank < 0 || rank >= len(stateNames) {
		return "unsynced"
	}
	return stateNames[rank]
}

// StateRank maps a sync state to its rank.
func StateRank(state string) int {
	for i, n := range stateNames {
		if n == state {
			return i
		}
	}
	return len(stateNames) - 1
}

// Stats returns the offset and request history of a range. Points are aligned to the step
// (days in UTC).
func (s *Store) Stats(now int64, r Range) ([]OffsetPoint, []RequestPoint, error) {
	since := now - r.Window
	since -= since % r.Step
	offset := []OffsetPoint{}
	rows, err := s.db.Query(`SELECT (at / ?) * ?, AVG(offset_ms), AVG(rms_offset_ms), AVG(frequency_ppm),
		MAX(stratum), MAX(state_rank) FROM samples WHERE at >= ? GROUP BY at / ? ORDER BY 1`,
		r.Step, r.Step, since, r.Step)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var p OffsetPoint
		var rank int
		if err := rows.Scan(&p.At, &p.OffsetMS, &p.RMSOffsetMS, &p.FrequencyPPM, &p.Stratum, &rank); err != nil {
			rows.Close()
			return nil, nil, err
		}
		p.OffsetMS, p.RMSOffsetMS, p.FrequencyPPM = Round3(p.OffsetMS), Round3(p.RMSOffsetMS), Round3(p.FrequencyPPM)
		p.State = StateName(rank)
		offset = append(offset, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	table := "client_hits_hourly"
	if r.Step < hourMS {
		table = "client_hits"
	}
	reqs := []RequestPoint{}
	rows, err = s.db.Query(`SELECT (bucket / ?) * ?, SUM(requests), SUM(dropped), COUNT(DISTINCT address)
		FROM `+table+` WHERE bucket >= ? GROUP BY bucket / ? ORDER BY 1`, r.Step, r.Step, since, r.Step)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p RequestPoint
		if err := rows.Scan(&p.At, &p.Requests, &p.Dropped, &p.Clients); err != nil {
			return nil, nil, err
		}
		reqs = append(reqs, p)
	}
	return offset, reqs, rows.Err()
}

// Round3 rounds to three decimals (µs for milliseconds).
func Round3(v float64) float64 { return math.Round(v*1000) / 1000 }

// ContainsFold reports whether s contains sub, ignoring case.
func ContainsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}

// ---------------------------------------------------------------- bulk import (demo history)

// HitBucket is the request count of one address in one bucket of client_hits (5 minutes) or
// client_hits_hourly.
type HitBucket struct {
	Bucket   int64 // ms, aligned to the table's step
	Address  string
	Requests int64
	Dropped  int64
	Hourly   bool
}

// ClientRecord is one row of the clients table.
type ClientRecord struct {
	Address       string
	Family        string
	RequestsTotal int64
	DroppedTotal  int64
	IntervalLog   int
	FirstSeenAt   int64
	LastSeenAt    int64
}

// Import writes a history in one transaction (the demo's sample data); existing rows with the
// same key are replaced.
func (s *Store) Import(samples []Sample, hits []HitBucket, clients []ClientRecord) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, x := range samples {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO samples(at, offset_ms, rms_offset_ms, frequency_ppm, stratum, state_rank)
			VALUES(?,?,?,?,?,?)`, x.At, x.OffsetMS, x.RMSOffsetMS, x.FrequencyPPM, x.Stratum, x.StateRank); err != nil {
			return err
		}
	}
	for _, h := range hits {
		table := "client_hits"
		if h.Hourly {
			table = "client_hits_hourly"
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO `+table+`(bucket, address, requests, dropped) VALUES(?,?,?,?)`,
			h.Bucket, h.Address, h.Requests, h.Dropped); err != nil {
			return err
		}
	}
	for _, c := range clients {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO clients(address, family, requests_total, dropped_total, interval_log,
			first_seen_at, last_seen_at) VALUES(?,?,?,?,?,?,?)`, c.Address, c.Family, c.RequestsTotal, c.DroppedTotal,
			c.IntervalLog, c.FirstSeenAt, c.LastSeenAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}
