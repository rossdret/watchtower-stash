package watchtowercredits

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// All directory data lives in the WatchTower sidecar. A generation references
// stable, enrollment-local identities independently of its order or lifetime.
const directorySchema = `
CREATE TABLE IF NOT EXISTS directory_keys (
  id INTEGER PRIMARY KEY CHECK (id BETWEEN 1 AND 2147483647),
  scope TEXT NOT NULL, source TEXT NOT NULL, foreign_id TEXT NOT NULL,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, UNIQUE(scope,source,foreign_id));
CREATE TABLE IF NOT EXISTS directory_members (
  token TEXT NOT NULL, id INTEGER NOT NULL, name TEXT NOT NULL, disambiguation TEXT,
  gender TEXT, birthdate DATE, birthdate_precision INTEGER, country TEXT, content_hash BLOB NOT NULL, changed_at DATETIME NOT NULL,
  PRIMARY KEY(token,id)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS directory_aliases (
  token TEXT NOT NULL, id INTEGER NOT NULL, alias TEXT NOT NULL, PRIMARY KEY(token,id,alias)) WITHOUT ROWID;
`

const publicationSchema = `
CREATE TABLE IF NOT EXISTS directory_runs (
  token TEXT PRIMARY KEY, scope TEXT NOT NULL, revision TEXT NOT NULL,
  total INTEGER NOT NULL, next_offset INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL CHECK(state IN ('draft','active','retired')));
CREATE UNIQUE INDEX IF NOT EXISTS directory_head ON directory_runs(scope,state) WHERE state IN ('active','draft');
CREATE INDEX IF NOT EXISTS directory_retired ON directory_runs(state);
CREATE TABLE IF NOT EXISTS directory_chunks (
  token TEXT NOT NULL, offset INTEGER NOT NULL, digest BLOB NOT NULL, PRIMARY KEY(token,offset)) WITHOUT ROWID;`

type DirectorySpec struct {
	Scope    string `json:"scope"`
	Revision string `json:"revision"`
	Total    int    `json:"total"`
}

type DiscoveryPerformer struct {
	Source         string   `json:"source"`
	ForeignID      string   `json:"foreign_id"`
	Name           string   `json:"name"`
	Aliases        []string `json:"aliases"`
	Disambiguation string   `json:"disambiguation,omitempty"`
	Gender         string   `json:"gender,omitempty"`
	Birthdate      string   `json:"birthdate,omitempty"`
	Country        string   `json:"country,omitempty"`
}

type DirectoryChunk struct {
	UploadRef
	Offset     int                  `json:"offset"`
	Performers []DiscoveryPerformer `json:"performers"`
}

var uuid = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
var supplierID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)
var numericID = regexp.MustCompile(`^[0-9]+$`)

func discoveryIdentity(source, foreign string) string {
	lower := strings.ToLower(foreign)
	if uuid.MatchString(lower) {
		return lower
	}
	if source == "theporndb" && supplierID.MatchString(foreign) && (!numericID.MatchString(foreign) || idPattern.MatchString(foreign)) {
		return foreign
	}
	return ""
}

// NativeDiscoveryClaim returns only identities accepted by the household's
// performer resolver. An opaque TPDB stash ID is case-sensitive. Public
// performer URLs supply UUID or numeric identities only.
func NativeDiscoveryClaim(endpoint, raw string) string {
	foreign := raw
	if endpoint == "" {
		u, err := url.Parse(raw)
		if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || u.Scheme != "https" && u.Scheme != "http" {
			return ""
		}
		host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
		p := strings.Split(strings.TrimSuffix(u.Path, "/"), "/")
		if len(p) != 3 || p[0] != "" || !strings.EqualFold(p[1], "performers") {
			return ""
		}
		foreign = p[2]
		if !uuid.MatchString(strings.ToLower(foreign)) && !idPattern.MatchString(foreign) {
			return ""
		}
		endpoint = "https://" + host + "/graphql"
	}
	var source string
	switch strings.TrimRight(strings.ToLower(endpoint), "/") {
	case "https://stashdb.org/graphql":
		source = "stashdb"
	case "https://theporndb.net/graphql":
		source = "theporndb"
	default:
		return ""
	}
	if id := discoveryIdentity(source, foreign); id != "" {
		return source + ":" + id
	}
	return ""
}

// DirectoryURI returns an existing, validated SQLite URI for a read-only ATTACH.
// Older sidecars and enrollments awaiting their first publication use native reads.
func (s Store) DirectoryURI(ctx context.Context, scope string) (_ string, resultErr error) {
	if !keyPattern.MatchString(scope) {
		return "", ErrInvalid
	}
	uri, err := s.fileURI(false)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	db, err := sql.Open("sqlite3", uri)
	if err != nil {
		return "", err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer finishTransaction(tx, &resultErr)
	if err = checkSchema(ctx, tx, false); errors.Is(err, ErrNotFound) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	var present bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='directory_runs')").Scan(&present); err != nil || !present {
		return "", err
	}
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM directory_runs WHERE scope=? AND state='active')", scope).Scan(&present); err != nil || !present {
		return "", err
	}
	return uri, nil
}

func (p DiscoveryPerformer) valid() bool {
	if (p.Source != "stashdb" && p.Source != "theporndb") || p.ForeignID == "" || discoveryIdentity(p.Source, p.ForeignID) != p.ForeignID ||
		strings.TrimSpace(p.Name) == "" || !validText(p.Name, 300) || !validText(p.Disambiguation, 300) ||
		!validText(p.Country, 150) || !validText(p.Gender, 150) || !validText(p.Birthdate, 150) || len(p.Aliases) > 100 {
		return false
	}
	for _, alias := range p.Aliases {
		if strings.TrimSpace(alias) == "" || !validText(alias, 300) {
			return false
		}
	}
	return true
}

func discoveryGender(raw string) string {
	gender := strings.ToUpper(strings.NewReplacer(" ", "_", "-", "_").Replace(strings.TrimSpace(raw)))
	switch gender {
	case "", "MALE", "FEMALE", "TRANSGENDER_MALE", "TRANSGENDER_FEMALE", "INTERSEX", "NON_BINARY":
		return gender
	}
	return ""
}

func discoveryDate(raw string) (string, int) {
	for precision, layout := range []string{"2006-01-02", "2006-01", "2006"} {
		if date, err := time.Parse(layout, raw); err == nil {
			return date.Format("2006-01-02"), precision
		}
	}
	return "", 0
}

func (s Store) directoryWrite(ctx context.Context, fn func(*sql.Tx) (*UploadReceipt, error)) (_ *UploadReceipt, resultErr error) {
	db, err := s.open(true)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer finishTransaction(tx, &resultErr)
	schema := publicationSchema + directorySchema
	if s.workWalls {
		if err := checkDatabaseSchema(ctx, tx, true, wallAppID, workWallSchema+publicationSchema); err != nil {
			return nil, err
		}
		schema = workWallPageIndexes
	} else if err := checkSchema(ctx, tx, true); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA cache_spill=OFF;"+schema); err != nil {
		return nil, err
	}
	r, err := fn(tx)
	if err != nil {
		return nil, err
	}
	if err := s.collectDirectory(ctx, tx); err != nil {
		return nil, err
	}
	return r, tx.Commit()
}

func (s Store) collectDirectory(ctx context.Context, tx *sql.Tx) error {
	var token string
	err := tx.QueryRowContext(ctx, "SELECT token FROM directory_runs WHERE state='retired' ORDER BY rowid LIMIT 1").Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Work stays bounded on activation even if the previous catalog was large.
	layouts := [][2]string{{"directory_aliases", "(id,alias)"}, {"directory_members", "id"}}
	if s.workWalls {
		layouts = [][2]string{{"work_wall_rows", "id"}, {"work_wall_categories", "value"}, {"work_wall_counts", "(status,exhausted)"}}
	}
	layouts = append(layouts, [2]string{"directory_chunks", "offset"})
	remaining := []string{}
	args := []any{token}
	for _, layout := range layouts {
		remaining = append(remaining, "NOT EXISTS(SELECT 1 FROM "+layout[0]+" WHERE token=?)")
		args = append(args, token)
		fields := strings.Trim(layout[1], "()")
		query := fmt.Sprintf("DELETE FROM %s WHERE token=? AND %s IN (SELECT %s FROM %s WHERE token=? ORDER BY %s LIMIT 500)", layout[0], layout[1], fields, layout[0], fields)
		if _, err := tx.ExecContext(ctx, query, token, token); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM directory_runs WHERE token=? AND "+strings.Join(remaining, " AND "), args...)
	return err
}

func (s Store) BeginDirectory(ctx context.Context, spec DirectorySpec) (*UploadReceipt, error) {
	if !keyPattern.MatchString(spec.Scope) || !keyPattern.MatchString(spec.Revision) || spec.Total < 0 || spec.Total > 2147483647 {
		return nil, ErrInvalid
	}
	return s.beginPublication(ctx, spec)
}

func (s Store) beginPublication(ctx context.Context, spec DirectorySpec) (*UploadReceipt, error) {
	return s.directoryWrite(ctx, func(tx *sql.Tx) (*UploadReceipt, error) {
		r := &UploadReceipt{Revision: spec.Revision}
		var total int
		err := tx.QueryRowContext(ctx, `SELECT token,next_offset,total,state='active' FROM directory_runs
		WHERE scope=? AND state IN ('active','draft') AND revision=? ORDER BY state LIMIT 1`, spec.Scope, spec.Revision).Scan(&r.UploadID, &r.NextOffset, &total, &r.Complete)
		if err == nil {
			if total != spec.Total {
				return nil, ErrConflict
			}
			return r, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE directory_runs SET state='retired' WHERE scope=? AND state='draft'", spec.Scope); err != nil {
			return nil, err
		}
		var b [32]byte
		if _, err = rand.Read(b[:]); err != nil {
			return nil, err
		}
		r.UploadID = hex.EncodeToString(b[:])
		_, err = tx.ExecContext(ctx, "INSERT INTO directory_runs(token,scope,revision,total,state) VALUES(?,?,?,?,'draft')", r.UploadID, spec.Scope, spec.Revision, spec.Total)
		return r, err
	})
}

func directoryReceipt(ctx context.Context, tx *sql.Tx, ref UploadRef) (*UploadReceipt, int, error) {
	r := &UploadReceipt{Revision: ref.Revision, UploadID: ref.UploadID}
	var total int
	err := tx.QueryRowContext(ctx, `SELECT next_offset,total,state='active' FROM directory_runs WHERE token=? AND scope=? AND revision=? AND state IN ('active','draft')`, ref.UploadID, ref.Scope, ref.Revision).Scan(&r.NextOffset, &total, &r.Complete)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrConflict
	}
	return r, total, err
}

func (s Store) AppendDirectory(ctx context.Context, c DirectoryChunk) (*UploadReceipt, error) {
	if !c.UploadRef.valid() || c.Offset < 0 || len(c.Performers) == 0 || len(c.Performers) > MaxChunkRows {
		return nil, ErrInvalid
	}
	for _, p := range c.Performers {
		if !p.valid() {
			return nil, ErrInvalid
		}
	}
	wire, err := json.Marshal(c.Performers)
	if err != nil {
		return nil, err
	}
	return s.appendPublication(ctx, c.UploadRef, c.Offset, len(c.Performers), wire, func(tx *sql.Tx) error {
		for _, p := range c.Performers {
			_, err := tx.ExecContext(ctx, "INSERT INTO directory_keys(scope,source,foreign_id) VALUES(?,?,?) ON CONFLICT(scope,source,foreign_id) DO NOTHING", c.Scope, p.Source, p.ForeignID)
			if err != nil {
				return err
			}
			var id int
			if err = tx.QueryRowContext(ctx, "SELECT id FROM directory_keys WHERE scope=? AND source=? AND foreign_id=?", c.Scope, p.Source, p.ForeignID).Scan(&id); err != nil {
				return err
			}
			date, precision := discoveryDate(p.Birthdate)
			encoded, err := json.Marshal(p)
			if err != nil {
				return err
			}
			version := sha256.Sum256(encoded)
			insert, err := tx.ExecContext(ctx, `INSERT INTO directory_members(token,id,name,disambiguation,gender,birthdate,birthdate_precision,country,content_hash,changed_at)
				VALUES(?,?,?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),?,NULLIF(?,''),?,COALESCE((
				SELECT m.changed_at FROM directory_runs r JOIN directory_members m ON m.token=r.token
				WHERE r.scope=? AND r.state='active' AND m.id=? AND m.content_hash=?),CURRENT_TIMESTAMP)) ON CONFLICT(token,id) DO NOTHING`,
				c.UploadID, id, p.Name, p.Disambiguation, discoveryGender(p.Gender), date, precision, p.Country, version[:], c.Scope, id, version[:])
			if err != nil {
				return err
			}
			n, err := insert.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return ErrInvalid
			}
			for _, alias := range p.Aliases {
				if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO directory_aliases(token,id,alias) VALUES(?,?,?)", c.UploadID, id, alias); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s Store) appendPublication(ctx context.Context, ref UploadRef, offset, count int, wire []byte, insert func(*sql.Tx) error) (*UploadReceipt, error) {
	digest := sha256.Sum256(wire)
	return s.directoryWrite(ctx, func(tx *sql.Tx) (*UploadReceipt, error) {
		r, total, err := directoryReceipt(ctx, tx, ref)
		if err != nil {
			return nil, err
		}
		if offset < r.NextOffset {
			var previous []byte
			err = tx.QueryRowContext(ctx, "SELECT digest FROM directory_chunks WHERE token=? AND offset=?", ref.UploadID, offset).Scan(&previous)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !bytes.Equal(previous, digest[:]) {
				return nil, ErrConflict
			}
			return r, err
		}
		if r.Complete || offset != r.NextOffset || count > total-offset {
			return nil, ErrConflict
		}
		if err = insert(tx); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO directory_chunks(token,offset,digest) VALUES(?,?,?)", ref.UploadID, offset, digest[:]); err != nil {
			return nil, err
		}
		r.NextOffset += count
		_, err = tx.ExecContext(ctx, "UPDATE directory_runs SET next_offset=? WHERE token=?", r.NextOffset, ref.UploadID)
		return r, err
	})
}

func (s Store) CommitDirectory(ctx context.Context, ref UploadRef) (*UploadReceipt, error) {
	if !ref.valid() {
		return nil, ErrInvalid
	}
	return s.commitPublication(ctx, ref)
}

func (s Store) commitPublication(ctx context.Context, ref UploadRef) (*UploadReceipt, error) {
	return s.directoryWrite(ctx, func(tx *sql.Tx) (*UploadReceipt, error) {
		r, total, err := directoryReceipt(ctx, tx, ref)
		if err != nil || r.Complete {
			return r, err
		}
		if r.NextOffset != total {
			return nil, ErrConflict
		}
		if _, err = tx.ExecContext(ctx, "UPDATE directory_runs SET state='retired' WHERE scope=? AND state='active'", ref.Scope); err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, "UPDATE directory_runs SET state='active' WHERE token=?", ref.UploadID)
		r.Complete = true
		return r, err
	})
}
