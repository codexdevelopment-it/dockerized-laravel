package panel

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Murkrow02/dockerized-laravel/fleet/internal/api"
)

const schema = `
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS sessions (token TEXT PRIMARY KEY, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS servers (
	id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, url TEXT NOT NULL UNIQUE,
	key TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS snapshots (
	server_id INTEGER PRIMARY KEY REFERENCES servers(id) ON DELETE CASCADE, data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS jobs (
	server_id INTEGER NOT NULL REFERENCES servers(id) ON DELETE CASCADE, id TEXT NOT NULL,
	status TEXT NOT NULL, data TEXT NOT NULL, PRIMARY KEY (server_id, id));
CREATE TABLE IF NOT EXISTS audit (
	id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, source TEXT NOT NULL,
	action TEXT NOT NULL, server TEXT NOT NULL, detail TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS tokens (
	id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, hash TEXT NOT NULL UNIQUE,
	actions INTEGER NOT NULL, created INTEGER NOT NULL, used INTEGER NOT NULL DEFAULT 0);
`

const encPrefix = "enc:v1:"

var errNotFound = errors.New("not found")

// store is the panel's state: one SQLite file, so moving the panel means
// copying /data.
type store struct {
	db   *sql.DB
	aead cipher.AEAD // nil without PANEL_SECRET
}

type server struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
	key  string
}

// snapshot is the last known state of a server, kept while it is offline.
type snapshot struct {
	Info    *api.Info    `json:"info"`
	Stack   *api.Stack   `json:"stack"`
	Host    *api.Host    `json:"host"`
	Updates *api.Updates `json:"updates"`
	Online  bool         `json:"online"`
	Error   string       `json:"error,omitempty"`
	SeenAt  *time.Time   `json:"seen_at,omitempty"`
	// Exposed: public addresses where the watchdog port answered.
	Exposed  []string   `json:"exposed"`
	ProbedAt *time.Time `json:"probed_at,omitempty"`
}

func openStore(dir, secret string) (*store, error) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "panel.db")+
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &store{db: db}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if secret != "" {
		k := sha256.Sum256([]byte("dock-panel:" + secret))
		block, err := aes.NewCipher(k[:])
		if err != nil {
			return nil, err
		}
		if s.aead, err = cipher.NewGCM(block); err != nil {
			return nil, err
		}
	}
	if err := s.checkKeys(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// checkKeys fails early on a missing or wrong PANEL_SECRET, and encrypts the
// keys stored before one was set.
func (s *store) checkKeys() error {
	rows, err := s.db.Query(`SELECT id, key FROM servers`)
	if err != nil {
		return err
	}
	plain := map[int64]string{}
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		if _, err := s.open(raw); err != nil {
			rows.Close()
			return err
		}
		if !strings.HasPrefix(raw, encPrefix) {
			plain[id] = raw
		}
	}
	if err := rows.Err(); err != nil || s.aead == nil {
		return err
	}
	for id, k := range plain {
		if _, err := s.db.Exec(`UPDATE servers SET key = ? WHERE id = ?`, s.seal(k), id); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) seal(key string) string {
	if s.aead == nil {
		return key
	}
	nonce := make([]byte, s.aead.NonceSize())
	rand.Read(nonce)
	return encPrefix + base64.StdEncoding.EncodeToString(s.aead.Seal(nonce, nonce, []byte(key), nil))
}

func (s *store) open(raw string) (string, error) {
	enc, ok := strings.CutPrefix(raw, encPrefix)
	if !ok {
		return raw, nil
	}
	if s.aead == nil {
		return "", errors.New("the stored keys are encrypted: set PANEL_SECRET")
	}
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(b) < s.aead.NonceSize() {
		return "", errors.New("corrupt key in the database")
	}
	out, err := s.aead.Open(nil, b[:s.aead.NonceSize()], b[s.aead.NonceSize():], nil)
	if err != nil {
		return "", errors.New("can't decrypt the stored keys: PANEL_SECRET changed")
	}
	return string(out), nil
}

func (s *store) setting(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *store) setSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// Sessions are stored hashed: a copy of the database can't be used to log in.
func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func (s *store) addSession(token string, expires time.Time) error {
	if _, err := s.db.Exec(`DELETE FROM sessions WHERE expires < ?`, time.Now().Unix()); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT INTO sessions VALUES (?, ?)`, hashToken(token), expires.Unix())
	return err
}

func (s *store) validSession(token string) bool {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token = ? AND expires > ?`, hashToken(token), time.Now().Unix()).Scan(&n)
	return err == nil && n == 1
}

func (s *store) deleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token = ?`, hashToken(token))
	return err
}

func (s *store) deleteSessions() error {
	_, err := s.db.Exec(`DELETE FROM sessions`)
	return err
}

// agentToken lets an AI agent use /mcp. Stored hashed, like sessions.
type agentToken struct {
	ID      int64      `json:"id"`
	Name    string     `json:"name"`
	Actions bool       `json:"actions"`
	Created time.Time  `json:"created"`
	UsedAt  *time.Time `json:"used_at,omitempty"`
}

func (s *store) addToken(name, token string, actions bool) error {
	_, err := s.db.Exec(`INSERT INTO tokens (name, hash, actions, created) VALUES (?, ?, ?, ?)`,
		name, hashToken(token), actions, time.Now().Unix())
	return err
}

// useToken finds a token and records when it was used.
func (s *store) useToken(token string) (agentToken, error) {
	var t agentToken
	err := s.db.QueryRow(`UPDATE tokens SET used = ? WHERE hash = ? RETURNING id, name, actions`,
		time.Now().Unix(), hashToken(token)).Scan(&t.ID, &t.Name, &t.Actions)
	if errors.Is(err, sql.ErrNoRows) {
		return t, errNotFound
	}
	return t, err
}

func (s *store) deleteToken(id int64) (name string, err error) {
	err = s.db.QueryRow(`DELETE FROM tokens WHERE id = ? RETURNING name`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNotFound
	}
	return name, err
}

func (s *store) tokens() ([]agentToken, error) {
	rows, err := s.db.Query(`SELECT id, name, actions, created, used FROM tokens ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []agentToken{}
	for rows.Next() {
		var t agentToken
		var created, used int64
		if err := rows.Scan(&t.ID, &t.Name, &t.Actions, &created, &used); err != nil {
			return nil, err
		}
		t.Created = time.Unix(created, 0).UTC()
		if used > 0 {
			u := time.Unix(used, 0).UTC()
			t.UsedAt = &u
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *store) servers() ([]server, error) {
	rows, err := s.db.Query(`SELECT id, name, url, key FROM servers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []server{}
	for rows.Next() {
		var v server
		if err := rows.Scan(&v.ID, &v.Name, &v.URL, &v.key); err != nil {
			return nil, err
		}
		if v.key, err = s.open(v.key); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *store) server(id int64) (server, error) {
	v := server{ID: id}
	err := s.db.QueryRow(`SELECT name, url, key FROM servers WHERE id = ?`, id).Scan(&v.Name, &v.URL, &v.key)
	if errors.Is(err, sql.ErrNoRows) {
		return v, errNotFound
	}
	if err != nil {
		return v, err
	}
	v.key, err = s.open(v.key)
	return v, err
}

// putServer adds a server, or updates the key and name of a known URL (after
// `dock watchdog rotate-key`).
func (s *store) putServer(name, url, key string) (int64, error) {
	var id int64
	err := s.db.QueryRow(`INSERT INTO servers (name, url, key, created) VALUES (?, ?, ?, ?)
		ON CONFLICT (url) DO UPDATE SET name = excluded.name, key = excluded.key RETURNING id`,
		name, url, s.seal(key), time.Now().Unix()).Scan(&id)
	return id, err
}

func (s *store) deleteServer(id int64) error {
	_, err := s.db.Exec(`DELETE FROM servers WHERE id = ?`, id)
	return err
}

func (s *store) snapshots() (map[int64]snapshot, error) {
	rows, err := s.db.Query(`SELECT server_id, data FROM snapshots`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]snapshot{}
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var sn snapshot
		if json.Unmarshal([]byte(raw), &sn) == nil {
			out[id] = sn
		}
	}
	return out, rows.Err()
}

func (s *store) snapshot(id int64) (snapshot, error) {
	var sn snapshot
	var raw string
	err := s.db.QueryRow(`SELECT data FROM snapshots WHERE server_id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return sn, nil
	}
	if err != nil {
		return sn, err
	}
	return sn, json.Unmarshal([]byte(raw), &sn)
}

// saveSnapshot does nothing when the server was deleted meanwhile.
func (s *store) saveSnapshot(id int64, sn snapshot) error {
	b, err := json.Marshal(sn)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO snapshots SELECT id, ? FROM servers WHERE id = ?
		ON CONFLICT (server_id) DO UPDATE SET data = excluded.data`, string(b), id)
	return err
}

func (s *store) saveJobs(id int64, jobs ...api.Job) error {
	for _, j := range jobs {
		b, err := json.Marshal(j)
		if err != nil {
			return err
		}
		// Finished jobs never change again.
		_, err = s.db.Exec(`INSERT INTO jobs SELECT id, ?, ?, ? FROM servers WHERE id = ?
			ON CONFLICT (server_id, id) DO UPDATE SET status = excluded.status, data = excluded.data
			WHERE jobs.status = 'running'`, j.ID, j.Status, string(b), id)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *store) jobs(id int64) ([]api.Job, error) {
	rows, err := s.db.Query(`SELECT data FROM jobs WHERE server_id = ? ORDER BY id DESC LIMIT 200`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Job{}
	for rows.Next() {
		var raw string
		var j api.Job
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(raw), &j) == nil {
			out = append(out, j)
		}
	}
	return out, rows.Err()
}

// runningJobs maps server ids to the job in progress.
func (s *store) runningJobs() (map[int64]api.Job, error) {
	rows, err := s.db.Query(`SELECT server_id, data FROM jobs WHERE status = 'running' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]api.Job{}
	for rows.Next() {
		var id int64
		var raw string
		var j api.Job
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(raw), &j) == nil {
			out[id] = j
		}
	}
	return out, rows.Err()
}

type auditEntry struct {
	At     time.Time `json:"at"`
	Source string    `json:"source"`
	Action string    `json:"action"`
	Server string    `json:"server"`
	Detail string    `json:"detail"`
}

func (s *store) audit(source, action, server, detail string) error {
	_, err := s.db.Exec(`INSERT INTO audit (at, source, action, server, detail) VALUES (?, ?, ?, ?, ?)`,
		time.Now().Unix(), source, action, server, detail)
	if err != nil {
		return fmt.Errorf("audit log: %w", err)
	}
	return nil
}

func (s *store) auditLog() ([]auditEntry, error) {
	rows, err := s.db.Query(`SELECT at, source, action, server, detail FROM audit ORDER BY id DESC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []auditEntry{}
	for rows.Next() {
		var e auditEntry
		var at int64
		if err := rows.Scan(&at, &e.Source, &e.Action, &e.Server, &e.Detail); err != nil {
			return nil, err
		}
		e.At = time.Unix(at, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}
