package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stashapp/stash/pkg/models"
	"github.com/stashapp/stash/pkg/watchtowercredits"
)

type discoveryKey struct{}

// The authorization middleware sets this context only for the enrolled
// WatchTower connection. Ordinary Stash queries never open the sidecar.
func (db *Database) DiscoveryContext(ctx context.Context, scope string) (context.Context, func(), error) {
	path, err := filepath.Abs(db.DatabasePath())
	if err != nil {
		return nil, nil, err
	}
	store := watchtowercredits.Store{DatabasePath: path}
	sidecar, err := store.DirectoryURI(ctx, scope)
	if err != nil {
		return nil, nil, err
	}
	if sidecar == "" {
		return context.WithValue(ctx, discoveryKey{}, false), func() {}, nil
	}
	base, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	side, err := os.Stat(store.SidecarPath())
	if err != nil {
		return nil, nil, err
	}
	path = filepath.ToSlash(path)
	if len(path) > 1 && path[1] == ':' {
		path = "/" + path
	}
	location := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_busy_timeout=5000"}
	tx, err := db.discoveryReaders.begin(ctx, discoveryConnector{dsn: location.String(), sidecar: sidecar}, base, side)
	if err != nil {
		return nil, nil, err
	}
	if err := prepareDiscoverySnapshot(ctx, tx, scope); err != nil {
		_ = tx.Rollback() // Report the snapshot preparation failure.
		return nil, nil, err
	}
	// All parallel GraphQL resolvers use this one read snapshot. Subsequent
	// publications cannot change the aliases or identity of rows in this page.
	ctx = context.WithValue(ctx, discoveryKey{}, true)
	ctx = context.WithValue(ctx, txnKey, tx)
	ctx = context.WithValue(ctx, writableKey, false)
	// Both attached files are mode=ro. Only connection-private, in-memory
	// index preparation can be committed. Cancellation discards it atomically.
	return ctx, func() { _ = tx.Commit() }, nil
}

type discoveryReaders struct {
	mu         sync.Mutex
	db         *sqlx.DB
	base, side os.FileInfo
}

func (r *discoveryReaders) begin(ctx context.Context, connector discoveryConnector, base, side os.FileInfo) (*sqlx.Tx, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.db == nil || !os.SameFile(base, r.base) || !os.SameFile(side, r.side) {
		if r.db != nil {
			_ = r.db.Close()
		}
		r.db = sqlx.NewDb(sql.OpenDB(connector), sqlite3Driver)
		r.db.SetMaxOpenConns(4)
		r.db.SetMaxIdleConns(4)
		// Keep an already validated directory across ordinary gaps between
		// browsing. Each checkout still checks both publication and data_version.
		r.db.SetConnMaxIdleTime(5 * time.Minute)
		r.base, r.side = base, side
	}
	return r.db.BeginTxx(ctx, nil)
}

func (r *discoveryReaders) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.db != nil {
		_ = r.db.Close()
		r.db = nil
	}
}

type discoveryConnector struct{ dsn, sidecar string }

func (d discoveryConnector) Driver() driver.Driver { return &CustomSQLiteDriver{} }

func (d discoveryConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := d.Driver().Open(d.dsn)
	if err != nil {
		return nil, err
	}
	conn := raw.(*CustomSQLiteConn)
	if _, err = conn.Exec("ATTACH DATABASE ? AS wt", []driver.Value{d.sidecar}); err == nil {
		_, err = conn.Exec(discoveryViews, nil)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// Use the upstream performer, aliases and Stash ID table layouts. The ordinary
// query builder owns all native predicates, association joins, sorting and
// paging. The negative rows have the same column order as main.performers,
// with their own indexed id so native row hydration never scans discovery.
const discoveryViews = `
PRAGMA temp_store=MEMORY;
CREATE TEMP TABLE wt_state(version INTEGER,scope TEXT,token TEXT);
INSERT INTO wt_state VALUES(-1,'','');
CREATE TEMP TABLE wt_native_claims(performer_id INTEGER NOT NULL,claim TEXT NOT NULL,PRIMARY KEY(claim,performer_id)) WITHOUT ROWID;
CREATE INDEX wt_claim_owners ON wt_native_claims(performer_id);
CREATE TEMP VIEW wt_members AS
  SELECT m.*,k.source,k.foreign_id,k.created_at FROM wt.directory_members m JOIN wt.directory_keys k ON k.id=m.id
    WHERE m.token=(SELECT token FROM wt_state);
CREATE TEMP TABLE wt_visible(id INTEGER PRIMARY KEY,member INTEGER NOT NULL UNIQUE);
CREATE TEMP TABLE wt_names(id INTEGER NOT NULL UNIQUE, name TEXT, gender TEXT);
CREATE INDEX wt_names_name ON wt_names(name COLLATE NATURAL_CI);
CREATE INDEX wt_names_gender ON wt_names(gender,name COLLATE NATURAL_CI);
CREATE TEMP TABLE wt_aliases(performer_id INTEGER NOT NULL,alias TEXT NOT NULL,
  PRIMARY KEY(performer_id,alias)) WITHOUT ROWID;
CREATE TEMP VIEW performers AS SELECT * FROM main.performers UNION ALL
  SELECT v.id,name,disambiguation,gender,birthdate,birthdate_precision,NULL,country,NULL,NULL,NULL,NULL,NULL,NULL,
         0,created_at,changed_at,NULL,NULL,NULL,NULL,NULL,NULL,1,NULL,NULL,NULL,NULL,NULL,NULL,NULL
    FROM wt_visible v JOIN wt_members m ON m.id=v.member;
CREATE TEMP VIEW performer_aliases AS SELECT * FROM main.performer_aliases UNION ALL
  SELECT -a.id,a.alias FROM wt.directory_aliases a WHERE a.token=(SELECT token FROM wt_state);
CREATE TEMP VIEW performer_stash_ids AS SELECT * FROM main.performer_stash_ids UNION ALL
  SELECT -id,CASE source WHEN 'stashdb' THEN 'https://stashdb.org/graphql' ELSE 'https://theporndb.net/graphql' END,
    foreign_id,changed_at FROM wt_members;
CREATE TEMP VIEW wt_bookmarks AS SELECT id,source,foreign_id FROM wt.directory_keys WHERE scope=(SELECT scope FROM wt_state);
PRAGMA query_only=ON;`

func prepareDiscoverySnapshot(ctx context.Context, tx *sqlx.Tx, scope string) error {
	// A real read pins the main snapshot. data_version is only comparable
	// between transactions on THIS physical connection and its private tables.
	var version, priorVersion int64
	var priorScope, priorToken, token string
	// A canceled index build may have rolled back its TEMP state while
	// leaving this connection-level pragma disabled.
	if _, err := tx.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		return err
	}
	if err := tx.GetContext(ctx, &version, "SELECT rootpage FROM main.sqlite_schema LIMIT 1"); err != nil {
		return err
	}
	if err := tx.GetContext(ctx, &version, "PRAGMA main.data_version"); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "SELECT version,scope,token FROM wt_state").Scan(&priorVersion, &priorScope, &priorToken); err != nil {
		return err
	}
	if err := tx.GetContext(ctx, &token, "SELECT coalesce((SELECT token FROM wt.directory_runs WHERE scope=? AND state='active'),'')", scope); err != nil {
		return err
	}
	if version == priorVersion && scope == priorScope && token == priorToken {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA query_only=OFF"); err != nil {
		return err
	}
	// Never run a resolver before query_only is restored. Both real files
	// remain independently protected by their read-only SQLite URI.
	if version != priorVersion {
		const claims = "DELETE FROM wt_native_claims;" + nativeDiscoveryCandidates +
			" INSERT OR IGNORE INTO wt_native_claims SELECT performer_id,claim FROM candidates WHERE claim<>''"
		if _, err := tx.ExecContext(ctx, claims); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE wt_state SET version=?,scope=?,token=?", version, scope, token); err != nil {
		return err
	}
	const visible = `DELETE FROM wt_visible;
		INSERT INTO wt_visible SELECT -id,id FROM wt_members m
			WHERE NOT EXISTS (SELECT 1 FROM wt_native_claims c WHERE c.claim=m.source||':'||m.foreign_id);
		DELETE FROM wt_names;
		INSERT INTO wt_names SELECT id,name,gender FROM main.performers
			UNION ALL SELECT v.id,m.name,m.gender FROM wt_visible v JOIN wt_members m ON m.id=v.member;
		DELETE FROM wt_aliases;
		INSERT INTO wt_aliases SELECT performer_id,alias FROM main.performer_aliases
			UNION ALL SELECT -a.id,a.alias FROM wt.directory_aliases a
				JOIN wt_visible v ON v.member=a.id WHERE a.token=(SELECT token FROM wt_state);
		PRAGMA query_only=ON;`
	_, err := tx.ExecContext(ctx, visible)
	return err
}

// The ordinary builder still owns search syntax, gender semantics, ordering
// and pagination. This narrow table is valid only when they use its columns.
func discoveryNameQuery(filter *models.PerformerFilterType, find *models.FindFilterType) bool {
	if find.GetSort("name") != "name" {
		return false
	}
	other := *filter
	other.Gender = nil
	if len(other.CustomFields) == 0 {
		other.CustomFields = nil
	}
	return reflect.ValueOf(other).IsZero()
}

const nativeDiscoveryCandidates = `WITH candidates(performer_id,claim) AS MATERIALIZED (
	SELECT performer_id,wt_performer_claim(endpoint,coalesce(stash_id,'')) FROM main.performer_stash_ids
	WHERE rtrim(lower(endpoint),'/') IN ('https://stashdb.org/graphql','https://theporndb.net/graphql')
	UNION ALL SELECT performer_id,wt_performer_claim('',url) FROM main.performer_urls
	WHERE instr(lower(url),'stashdb.org/performers/')>0 OR instr(lower(url),'theporndb.net/performers/')>0
)`

func discoveryCanonicalID(ctx context.Context, id int) (int, error) {
	active, _ := ctx.Value(discoveryKey{}).(bool)
	if id >= 0 || !active {
		return id, nil
	}
	tx, err := getTx(ctx)
	if err != nil {
		return 0, err
	}
	var mapped int
	err = tx.GetContext(ctx, &mapped, `WITH target AS (SELECT source,source||':'||foreign_id claim FROM wt_bookmarks WHERE id=-?),
		owners AS MATERIALIZED (SELECT DISTINCT c.performer_id FROM wt_native_claims c JOIN target t ON t.claim=c.claim)
		SELECT min(performer_id) FROM owners HAVING count(*)=1 AND NOT EXISTS (
			SELECT 1 FROM wt_native_claims c JOIN owners o ON o.performer_id=c.performer_id CROSS JOIN target t
			WHERE c.claim<>t.claim AND substr(c.claim,1,length(t.source)+1)=t.source||':')`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return mapped, err
}
