// Package watchtowercredits serves the last published household scene and movie credits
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
	ErrNotFound  = errors.New("no published performer credits")
	ErrConflict  = errors.New("performer credits revision conflict")
	ErrInvalid   = errors.New("invalid performer credits")
	keyPattern   = regexp.MustCompile(`^[a-f0-9]{64}$`)
	idPattern    = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)
	moviePattern = regexp.MustCompile(`^movie:[a-f0-9]{64}$`)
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

type Movie struct {
	MovieID      string `json:"movie_id"`
	Title        string `json:"title"`
	SourceStatus string `json:"source_status"`
	SourceLabel  string `json:"source_label,omitempty"`
	Year         *int   `json:"year,omitempty"`
	InLibrary    bool   `json:"in_library"`
}

func (m *Movie) UnmarshalJSON(data []byte) error {
	type fields Movie
	var value struct {
		fields
		InLibrary *bool `json:"in_library"`
	}
	if err := decodeCredit(data, &value); err != nil {
		return err
	}
	if value.InLibrary == nil {
		return ErrInvalid
	}
	*m = Movie(value.fields)
	m.InLibrary = *value.InLibrary
	return nil
}

func decodeCredit(data []byte, to any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(to)
}

func (s *Scene) UnmarshalJSON(data []byte) error {
	// A missing membership flag must never silently remove a title from the
	// library view. Enforce the wire shape while allowing false as a real value.
	type fields Scene
	var value struct {
		fields
		InLibrary *bool `json:"in_library"`
	}
	if err := decodeCredit(data, &value); err != nil {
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

type MovieSnapshot struct {
	Scope            string   `json:"scope"`
	Revision         string   `json:"revision"`
	ExpectedRevision string   `json:"expected_revision"`
	Coverage         Coverage `json:"coverage"`
	Movies           []Movie  `json:"movies"`
}

type pageInfo struct {
	Revision string   `json:"revision"`
	Coverage Coverage `json:"coverage"`
	Total    int      `json:"total"`
	HasMore  bool     `json:"has_more"`
}

type Page struct {
	pageInfo
	Scenes []Scene `json:"scenes"`
}

type MoviePage struct {
	pageInfo
	Movies []Movie `json:"movies"`
}

// DatabasePath is the selected Stash database. Only the adjacent sidecar is opened.
type Store struct {
	DatabasePath string
	workWalls    bool
}

func validCount(c Count) bool {
	return c.InLibrary >= 0 && c.InLibrary <= c.Total
}

func validText(s string, limit int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= limit && strings.IndexFunc(s, unicode.IsControl) < 0
}

type creditRow struct {
	id, title, status, label string
	dateOrYear               any
	owned                    bool
}

func (s Scene) row() (creditRow, bool) {
	return creditRow{s.ID, s.Title, s.SourceStatus, s.SourceLabel, s.Date, s.InLibrary},
		idPattern.MatchString(s.ID) && validText(s.Date, 10)
}

func (m Movie) row() (creditRow, bool) {
	row := creditRow{m.MovieID, m.Title, m.SourceStatus, m.SourceLabel, m.Year, m.InLibrary}
	if !moviePattern.MatchString(m.MovieID) || (m.Year != nil && (*m.Year < 1800 || *m.Year > 2200)) {
		return row, false
	}
	return row, validMembership(row)
}

func validMembership(row creditRow) bool {
	switch row.status {
	case "local", "provider", "duplicate":
		return row.owned
	case "missing":
		return !row.owned
	default:
		return false
	}
}

func validCredit(row creditRow) bool {
	if !validText(row.title, 300) || strings.TrimSpace(row.title) == "" || !validText(row.label, 120) {
		return false
	}
	switch row.status {
	case "local", "provider", "missing", "duplicate", "unknown":
		return true
	}
	return false
}

func validCoverage(counts Coverage) bool {
	switch counts.DiscoveryStatus {
	case "idle", "preparing", "ready", "unavailable":
		return validCount(counts.Scenes) && validCount(counts.Movies.Count)
	}
	return false
}

// Release the read snapshot or roll back an unfinished write. A committed
// transaction is already closed. Preserve the operation's original error.
func finishTransaction(tx *sql.Tx, resultErr *error) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) && *resultErr == nil {
		*resultErr = err
	}
}

func (s Store) open(write bool) (*sql.DB, error) {
	dsn, err := s.fileURI(write)
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlite3", dsn)
}

func (s Store) SidecarPath() string {
	if s.workWalls {
		return s.DatabasePath + ".watchtower-work-walls.sqlite"
	}
	return s.DatabasePath + ".watchtower-credits.sqlite"
}

func (s Store) fileURI(write bool) (string, error) {
	if !filepath.IsAbs(s.DatabasePath) {
		return "", errors.New("Stash database path is not absolute")
	}
	base, err := os.Stat(s.DatabasePath)
	if err != nil || !base.Mode().IsRegular() {
		return "", errors.New("Stash database unavailable")
	}
	path := s.SidecarPath()
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if !write {
			return "", ErrNotFound
		}
		// Start with owner-only file permissions where supported. SQLite opens
		// the existing file in rw mode, so a missing file cannot reappear on a read.
		f, createErr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if createErr == nil {
			if err := f.Close(); err != nil {
				return "", err
			}
		} else if !os.IsExist(createErr) {
			return "", createErr
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || os.SameFile(info, base) {
		return "", errors.New("invalid performer credits sidecar")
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
	return u.String(), nil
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

// Keep scene publications readable by earlier forks. Only the first movie
// publication adds movie storage, in the same transaction as its first rows.
const movieSchema = `
CREATE TABLE IF NOT EXISTS movies (
  scope TEXT NOT NULL, ordinal INTEGER NOT NULL, id TEXT NOT NULL, title TEXT NOT NULL,
  source_status TEXT NOT NULL, source_label TEXT NOT NULL, year INTEGER, in_library INTEGER NOT NULL,
  PRIMARY KEY (scope, ordinal), UNIQUE(scope, id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS library_movies ON movies(scope, ordinal) WHERE in_library = 1;`

// Only these two package-defined layouts are used to construct SQL identifiers.
// The external 64-hex scope cannot collide with a prefixed movie publication.
type layout struct{ table, detailColumn, scopePrefix string }

var sceneLayout = layout{"scenes", "date", ""}
var movieLayout = layout{"movies", "year", "movie:"}

func checkSchema(ctx context.Context, tx *sql.Tx, write bool) error {
	return checkDatabaseSchema(ctx, tx, write, applicationID, schema)
}

func checkDatabaseSchema(ctx context.Context, tx *sql.Tx, write bool, expectedID int, initialSchema string) error {
	var app, version int
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if app == expectedID && version == 1 {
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
			_, err := tx.ExecContext(ctx, initialSchema)
			return err
		}
	}
	return errors.New("incompatible WatchTower sidecar")
}

// Publish atomically replaces one complete, ordered snapshot. Competing writers
// must present the revision they observed. Retrying an acknowledged write is safe.
func (s Store) Publish(ctx context.Context, snapshot Snapshot) error {
	return publish(ctx, s, sceneLayout, snapshot.Scope, snapshot.Revision, snapshot.ExpectedRevision, snapshot.Coverage, snapshot.Scenes)
}

func (s Store) PublishMovies(ctx context.Context, snapshot MovieSnapshot) error {
	return publish(ctx, s, movieLayout, snapshot.Scope, snapshot.Revision, snapshot.ExpectedRevision, snapshot.Coverage, snapshot.Movies)
}

func publish[T interface{ row() (creditRow, bool) }](ctx context.Context, s Store, layout layout,
	scope, nextRevision, expectedRevision string, counts Coverage, items []T) (resultErr error) {
	if !keyPattern.MatchString(scope) || !keyPattern.MatchString(nextRevision) ||
		(expectedRevision != "" && !keyPattern.MatchString(expectedRevision)) ||
		items == nil || len(items) > maxScenes || !validCoverage(counts) {
		return ErrInvalid
	}
	coverage, err := json.Marshal(counts)
	if err != nil {
		return err
	}
	hash := sha256.New()
	hash.Write(coverage)
	encoder := json.NewEncoder(hash)
	owned := 0
	seen := make(map[string]struct{}, len(items))
	rows := make([]creditRow, 0, len(items))
	for _, item := range items {
		row, valid := item.row()
		if _, duplicate := seen[row.id]; duplicate || !valid || !validCredit(row) {
			return ErrInvalid
		}
		seen[row.id] = struct{}{}
		rows = append(rows, row)
		// Hash the exact original wire type to preserve acknowledged v1 scene writes.
		if err := encoder.Encode(item); err != nil {
			return err
		}
		if row.owned {
			owned++
		}
	}
	// A partially discovered filmography still has exact counts for the known movies in this snapshot.
	if layout == movieLayout && (counts.Movies.Total != len(rows) || counts.Movies.InLibrary != owned) {
		return ErrInvalid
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
	defer finishTransaction(tx, &resultErr)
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
	scope = layout.scopePrefix + scope
	activeScope, err := publicationScope(ctx, tx, scope)
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, "SELECT revision,digest FROM publications WHERE scope=?", activeScope).Scan(&revision, &savedDigest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if revision == nextRevision {
		if bytes.Equal(savedDigest, digest) {
			return nil
		}
		return ErrConflict
	}
	if revision != expectedRevision {
		return ErrConflict
	}
	if layout == movieLayout && revision == "" {
		if _, err := tx.ExecContext(ctx, movieSchema); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+layout.table+" WHERE scope=?", scope); err != nil {
		return err
	}
	insert, err := tx.PrepareContext(ctx, "INSERT INTO "+layout.table+"(scope,ordinal,id,title,source_status,source_label,"+layout.detailColumn+",in_library) VALUES(?,?,?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	for i, row := range rows {
		if _, err := insert.ExecContext(ctx, scope, i, row.id, row.title, row.status, row.label, row.dateOrYear, row.owned); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO publications(scope,revision,digest,coverage,total,owned)
		VALUES(?,?,?,?,?,?)`, scope, nextRevision, digest, string(coverage), len(rows), owned); err != nil {
		return err
	}
	return tx.Commit()
}

func (s Store) Read(ctx context.Context, scope string, includeMissing bool, limit, offset int) (*Page, error) {
	page := &Page{Scenes: []Scene{}}
	err := s.read(ctx, sceneLayout, scope, includeMissing, limit, offset, &page.pageInfo, func(rows *sql.Rows) error {
		var scene Scene
		if err := rows.Scan(&scene.ID, &scene.Title, &scene.SourceStatus, &scene.SourceLabel, &scene.Date, &scene.InLibrary); err != nil {
			return err
		}
		page.Scenes = append(page.Scenes, scene)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func (s Store) ReadMovies(ctx context.Context, scope string, includeMissing bool, limit, offset int) (*MoviePage, error) {
	page := &MoviePage{Movies: []Movie{}}
	err := s.read(ctx, movieLayout, scope, includeMissing, limit, offset, &page.pageInfo, func(rows *sql.Rows) error {
		var movie Movie
		if err := rows.Scan(&movie.MovieID, &movie.Title, &movie.SourceStatus, &movie.SourceLabel, &movie.Year, &movie.InLibrary); err != nil {
			return err
		}
		page.Movies = append(page.Movies, movie)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func (s Store) read(ctx context.Context, layout layout, scope string, includeMissing bool, limit, offset int, page *pageInfo, scan func(*sql.Rows) error) (resultErr error) {
	if !keyPattern.MatchString(scope) || limit < 1 || limit > 200 || offset < 0 || offset > 2147483646 {
		return ErrInvalid
	}
	db, err := s.open(false)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer finishTransaction(tx, &resultErr)
	if err := checkSchema(ctx, tx, false); err != nil {
		return err
	}
	var coverage string
	var owned int
	scope, err = publicationScope(ctx, tx, layout.scopePrefix+scope)
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, "SELECT revision,coverage,total,owned FROM publications WHERE scope=?", scope).Scan(&page.Revision, &coverage, &page.Total, &owned)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(coverage), &page.Coverage); err != nil {
		return err
	}
	query := "SELECT id,title,source_status,source_label," + layout.detailColumn + ",in_library FROM " + layout.table + " WHERE scope=?"
	var args []any
	if includeMissing {
		query += " AND ordinal>=? ORDER BY ordinal LIMIT ?"
		args = []any{scope, offset, limit}
	} else {
		query += " AND in_library=1 ORDER BY ordinal LIMIT ? OFFSET ?"
		args = []any{scope, limit, offset}
		page.Total = owned
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	page.HasMore = count < page.Total-offset
	return nil
}
