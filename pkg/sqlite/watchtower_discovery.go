package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/jmoiron/sqlx"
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
	sidecar, err := (watchtowercredits.Store{DatabasePath: path}).DirectoryURI(ctx, scope)
	if err != nil {
		return nil, nil, err
	}
	if sidecar == "" {
		return context.WithValue(ctx, discoveryKey{}, false), func() {}, nil
	}
	path = filepath.ToSlash(path)
	if len(path) > 1 && path[1] == ':' {
		path = "/" + path
	}
	location := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_busy_timeout=5000"}
	con := discoveryConnector{dsn: location.String(), sidecar: sidecar, scope: scope}
	reader := sqlx.NewDb(sql.OpenDB(con), sqlite3Driver)
	reader.SetMaxOpenConns(1)
	tx, err := reader.BeginTxx(ctx, nil)
	if err != nil {
		reader.Close()
		return nil, nil, err
	}
	// All parallel GraphQL resolvers use this one read snapshot. Subsequent
	// publications cannot change the aliases or identity of rows in this page.
	ctx = context.WithValue(ctx, discoveryKey{}, true)
	ctx = context.WithValue(ctx, txnKey, tx)
	ctx = context.WithValue(ctx, writableKey, false)
	return ctx, func() { tx.Rollback(); reader.Close() }, nil
}

type discoveryConnector struct{ dsn, sidecar, scope string }

func (d discoveryConnector) Driver() driver.Driver { return &CustomSQLiteDriver{} }

func (d discoveryConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := d.Driver().Open(d.dsn)
	if err != nil {
		return nil, err
	}
	conn := raw.(*CustomSQLiteConn)
	if err = conn.RegisterFunc("wt_performer_claim", watchtowercredits.NativeDiscoveryClaim, true); err != nil {
		conn.Close()
		return nil, err
	}
	if _, err = conn.Exec("ATTACH DATABASE ? AS wt", []driver.Value{d.sidecar}); err == nil {
		// scope has already passed DirectoryURI's fixed 64-hex validation.
		_, err = conn.Exec(strings.ReplaceAll(discoveryViews, "{scope}", d.scope), nil)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// Use the upstream performer, aliases and Stash ID table layouts. The ordinary
// query builder owns all native predicates, association joins, sorting and
// paging. A list subquery builds native identity membership once per selection.
const discoveryViews = `
PRAGMA temp_store=MEMORY;
CREATE TEMP VIEW wt_native_claims AS
  SELECT performer_id,wt_performer_claim(endpoint,coalesce(stash_id,'')) claim FROM main.performer_stash_ids WHERE coalesce(endpoint,'')<>''
  UNION ALL
  SELECT performer_id,wt_performer_claim('',url) FROM main.performer_urls WHERE url IS NOT NULL;
CREATE TEMP VIEW wt_members AS
  SELECT m.*,k.source,k.foreign_id,k.created_at FROM wt.directory_runs r
    JOIN wt.directory_members m ON m.token=r.token JOIN wt.directory_keys k ON k.id=m.id
    WHERE r.scope='{scope}' AND r.state='active';
CREATE TEMP VIEW performers AS SELECT * FROM main.performers UNION ALL
  SELECT -id,name,disambiguation,gender,birthdate,birthdate_precision,NULL,country,NULL,NULL,NULL,NULL,NULL,NULL,
         0,created_at,changed_at,NULL,NULL,NULL,NULL,NULL,NULL,1,NULL,NULL,NULL,NULL,NULL,NULL,NULL
    FROM wt_members WHERE source||':'||foreign_id NOT IN
    (SELECT claim FROM wt_native_claims);
CREATE TEMP VIEW performer_aliases AS SELECT * FROM main.performer_aliases UNION ALL
  SELECT -a.id,a.alias FROM wt.directory_aliases a JOIN wt.directory_runs r ON r.token=a.token
    WHERE r.scope='{scope}' AND r.state='active';
CREATE TEMP VIEW performer_stash_ids AS SELECT * FROM main.performer_stash_ids UNION ALL
  SELECT -id,CASE source WHEN 'stashdb' THEN 'https://stashdb.org/graphql' ELSE 'https://theporndb.net/graphql' END,
    foreign_id,changed_at FROM wt_members;
CREATE TEMP VIEW wt_bookmarks AS SELECT id,source,foreign_id FROM wt.directory_keys WHERE scope='{scope}';
PRAGMA query_only=ON;`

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
