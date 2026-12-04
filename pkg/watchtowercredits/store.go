// Package watchtowercredits serves the last published household scene credits
// for a verified performer from a local database beside the active Stash library.
package watchtowercredits

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
)

var (
	ErrNotFound = errors.New("no published performer credits")
	ErrConflict = errors.New("performer credits revision conflict")
	ErrInvalid  = errors.New("invalid performer credits")
	keyPattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	idPattern   = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)
)

const maxScenes = 20000

type Count struct {
	InLibrary int `json:"in_library"`
	Total     int `json:"total"`
}

type MovieCount struct {
	Count
	TotalVerified bool `json:"total_verified"`
}

type Coverage struct {
	DiscoveryStatus string     `json:"discovery_status"`
	Scenes          Count      `json:"scenes"`
	Movies          MovieCount `json:"movies"`
}

type Scene struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	SourceStatus string `json:"source_status"`
	SourceLabel  string `json:"source_label,omitempty"`
	Date         string `json:"date,omitempty"`
	InLibrary    bool   `json:"in_library"`
}

func (s *Scene) UnmarshalJSON(data []byte) error {
	// A missing membership flag must never silently remove a title from the
	// library view. Enforce the wire shape while allowing false as a real value.
	type fields Scene
	var value struct {
		fields
		InLibrary *bool `json:"in_library"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	if value.InLibrary == nil {
		return ErrInvalid
	}
	*s = Scene(value.fields)
	s.InLibrary = *value.InLibrary
	return nil
}

type Snapshot struct {
	Scope            string   `json:"scope"`
	Revision         string   `json:"revision"`
	ExpectedRevision string   `json:"expected_revision"`
	Coverage         Coverage `json:"coverage"`
	Scenes           []Scene  `json:"scenes"`
}

type Page struct {
	Revision string   `json:"revision"`
	Coverage Coverage `json:"coverage"`
	Scenes   []Scene  `json:"scenes"`
	Total    int      `json:"total"`
	HasMore  bool     `json:"has_more"`
}

// DatabasePath is the selected Stash database. Only the adjacent sidecar is opened.
type Store struct {
	DatabasePath string
}

func validCount(c Count) bool {
	return c.InLibrary >= 0 && c.InLibrary <= c.Total
}

func validText(s string, limit int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= limit && strings.IndexFunc(s, unicode.IsControl) < 0
}

func validate(s Snapshot) error {
	if !keyPattern.MatchString(s.Scope) || !keyPattern.MatchString(s.Revision) ||
		(s.ExpectedRevision != "" && !keyPattern.MatchString(s.ExpectedRevision)) ||
		s.Scenes == nil || len(s.Scenes) > maxScenes ||
		!validCount(s.Coverage.Scenes) || !validCount(s.Coverage.Movies.Count) {
		return ErrInvalid
	}
	switch s.Coverage.DiscoveryStatus {
	case "idle", "preparing", "ready", "unavailable":
	default:
		return ErrInvalid
	}
	seen := make(map[string]struct{}, len(s.Scenes))
	for _, item := range s.Scenes {
		if !idPattern.MatchString(item.ID) || !validText(item.Title, 300) || strings.TrimSpace(item.Title) == "" ||
			!validText(item.SourceLabel, 120) || !validText(item.Date, 10) {
			return ErrInvalid
		}
		switch item.SourceStatus {
		case "local", "provider", "missing", "duplicate", "unknown":
		default:
			return ErrInvalid
		}
		if _, exists := seen[item.ID]; exists {
			return ErrInvalid
		}
		seen[item.ID] = struct{}{}
	}
	return nil
}

func (s Store) open(write bool) (*sql.DB, error) {
	if !filepath.IsAbs(s.DatabasePath) {
		return nil, errors.New("Stash database path is not absolute")
	}
	base, err := os.Stat(s.DatabasePath)
	if err != nil || !base.Mode().IsRegular() {
		return nil, errors.New("Stash database unavailable")
	}
	path := s.DatabasePath + ".watchtower-credits.sqlite"
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if !write {
			return nil, ErrNotFound
		}
		// Start with owner-only file permissions where supported. SQLite opens
		// the existing file in rw mode, so a missing file cannot reappear on a read.
		f, createErr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if createErr == nil {
			if err := f.Close(); err != nil {
				return nil, err
			}
		} else if !os.IsExist(createErr) {
			return nil, createErr
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || os.SameFile(info, base) {
		return nil, errors.New("invalid performer credits sidecar")
	}
	p := filepath.ToSlash(path)
	if len(p) > 1 && p[1] == ':' {
		p = "/" + p // file:///C:/... is an absolute SQLite file URI on Windows.
	}
	q := url.Values{"mode": {"ro"}, "_busy_timeout": {"5000"}}
	if write {
		q.Set("mode", "rw")
		q.Set("_txlock", "immediate")
		q.Set("_synchronous", "FULL")
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: q.Encode()}
	return sql.Open("sqlite3", u.String())
}

// The application ID prevents an unrelated SQLite file at the sidecar path
// from being adopted as an empty store.
const applicationID = 0x57544352 // WTCR

const schema = `
CREATE TABLE publications (
  scope TEXT PRIMARY KEY, revision TEXT NOT NULL, digest BLOB NOT NULL, coverage TEXT NOT NULL,
  total INTEGER NOT NULL, owned INTEGER NOT NULL
);
CREATE TABLE scenes (
  scope TEXT NOT NULL, ordinal INTEGER NOT NULL, id TEXT NOT NULL, title TEXT NOT NULL,
  source_status TEXT NOT NULL, source_label TEXT NOT NULL, date TEXT NOT NULL, in_library INTEGER NOT NULL,
  PRIMARY KEY (scope, ordinal), UNIQUE(scope, id)
) WITHOUT ROWID;
CREATE INDEX library_scenes ON scenes(scope, ordinal) WHERE in_library = 1;
PRAGMA application_id = 0x57544352;
PRAGMA user_version = 1;`

func checkSchema(ctx context.Context, tx *sql.Tx, write bool) error {
	var app, version int
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if app == applicationID && version == 1 {
		return nil
	}
	if app == 0 && version == 0 {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if !write {
				return ErrNotFound
			}
			_, err := tx.ExecContext(ctx, schema)
			return err
		}
	}
	return errors.New("incompatible performer credits database")
}

// Publish atomically replaces one complete, ordered snapshot. Competing writers
// must present the revision they observed. Retrying an acknowledged write is safe.
func (s Store) Publish(ctx context.Context, snapshot Snapshot) error {
	if err := validate(snapshot); err != nil {
		return err
	}
	coverage, err := json.Marshal(snapshot.Coverage)
	if err != nil {
		return err
	}
	hash := sha256.New()
	hash.Write(coverage)
	encoder := json.NewEncoder(hash)
	owned := 0
	for _, scene := range snapshot.Scenes {
		if err := encoder.Encode(scene); err != nil {
			return err
		}
		if scene.InLibrary {
			owned++
		}
	}
	digest := hash.Sum(nil)
	db, err := s.open(true)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Bulk replacement is bounded. Keep its dirty pages in memory so SQLite
	// can serve the last published pages to readers until commit.
	if _, err := tx.ExecContext(ctx, "PRAGMA cache_spill=OFF"); err != nil {
		return err
	}
	if err := checkSchema(ctx, tx, true); err != nil {
		return err
	}
	var revision string
	var savedDigest []byte
	err = tx.QueryRowContext(ctx, "SELECT revision,digest FROM publications WHERE scope=?", snapshot.Scope).Scan(&revision, &savedDigest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if revision == snapshot.Revision {
		if bytes.Equal(savedDigest, digest) {
			return nil
		}
		return ErrConflict
	}
	if revision != snapshot.ExpectedRevision {
		return ErrConflict
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM scenes WHERE scope=?", snapshot.Scope); err != nil {
		return err
	}
	insert, err := tx.PrepareContext(ctx, "INSERT INTO scenes(scope,ordinal,id,title,source_status,source_label,date,in_library) VALUES(?,?,?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	for i, scene := range snapshot.Scenes {
		if _, err := insert.ExecContext(ctx, snapshot.Scope, i, scene.ID, scene.Title, scene.SourceStatus, scene.SourceLabel, scene.Date, scene.InLibrary); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO publications(scope,revision,digest,coverage,total,owned)
		VALUES(?,?,?,?,?,?)`, snapshot.Scope, snapshot.Revision, digest, string(coverage), len(snapshot.Scenes), owned); err != nil {
		return err
	}
	return tx.Commit()
}

func (s Store) Read(ctx context.Context, scope string, includeMissing bool, limit, offset int) (*Page, error) {
	if !keyPattern.MatchString(scope) || limit < 1 || limit > 200 || offset < 0 || offset > 500000 {
		return nil, ErrInvalid
	}
	db, err := s.open(false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := checkSchema(ctx, tx, false); err != nil {
		return nil, err
	}
	page := &Page{Scenes: []Scene{}}
	var coverage string
	var owned int
	err = tx.QueryRowContext(ctx, "SELECT revision,coverage,total,owned FROM publications WHERE scope=?", scope).Scan(&page.Revision, &coverage, &page.Total, &owned)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(coverage), &page.Coverage); err != nil {
		return nil, err
	}
	query := "SELECT id,title,source_status,source_label,date,in_library FROM scenes WHERE scope=?"
	if !includeMissing {
		query += " AND in_library=1"
		page.Total = owned
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY ordinal LIMIT ? OFFSET ?", scope, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var scene Scene
		if err := rows.Scan(&scene.ID, &scene.Title, &scene.SourceStatus, &scene.SourceLabel, &scene.Date, &scene.InLibrary); err != nil {
			return nil, err
		}
		page.Scenes = append(page.Scenes, scene)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	page.HasMore = offset+len(page.Scenes) < page.Total
	return page, nil
}
