package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stashapp/stash/pkg/txn"
	"github.com/stretchr/testify/require"
)

func TestWatchTowerEditorialMetadataSurvivesWritesAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.sqlite")
	db := NewDatabase()
	require.NoError(t, db.Open(path))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	write := func(kind, query string, args ...any) error {
		txCtx := ctx
		if kind != "" {
			txCtx = WithEditorialIntent(ctx, kind)
		}
		return txn.WithTxn(txCtx, db, func(cx context.Context) error {
			tx, e := getTx(cx)
			if e != nil {
				return e
			}
			_, e = tx.ExecContext(cx, query, args...)
			return e
		})
	}
	read := func(query string) string {
		t.Helper()
		var value string
		require.NoError(t, db.readDB.GetContext(ctx, &value, query))
		return value
	}
	scene := EditorialRecord{Kind: "scene", ID: 1}
	require.NoError(t, write("", `INSERT INTO scenes(id,title,details,created_at,updated_at) VALUES(1,'Old','Seed',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),(2,'Other','Seed',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP);
        INSERT INTO performers(id,name,created_at,updated_at) VALUES(1,'Person',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),(2,'Another',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP);
        INSERT INTO performers_scenes(performer_id,scene_id) VALUES(1,1)`))
	status, err := db.EditorialRecord(ctx, scene, false)
	require.NoError(t, err)
	require.False(t, status.Protected)
	require.Equal(t, "0", read("SELECT count(*) FROM sqlite_master WHERE name LIKE 'wt_editorial_%'"))
	require.NoError(t, write("scene", "UPDATE scenes SET title='Manual',details=NULL WHERE id=1"))
	status, err = db.EditorialRecord(ctx, scene, false)
	require.NoError(t, err)
	require.True(t, status.Protected)
	require.Positive(t, status.Revision)
	replay, err := db.EditorialRecord(ctx, scene, true)
	require.NoError(t, err)
	require.Equal(t, status, replay)
	require.NoError(t, write("", `UPDATE scenes SET title='Scraped',details='Repopulated',resume_time=25;
        DELETE FROM performers_scenes WHERE scene_id=1; INSERT OR REPLACE INTO performers_scenes VALUES(2,1);
        INSERT INTO scene_urls(scene_id,position,url) VALUES(1,0,'https://example.org/new')`))
	require.Equal(t, "Manual", read("SELECT title FROM scenes WHERE id=1"))
	require.Equal(t, "", read("SELECT coalesce(details,'') FROM scenes WHERE id=1"))
	require.Equal(t, "25", read("SELECT CAST(resume_time AS INTEGER) FROM scenes WHERE id=1"))
	require.Equal(t, "Scraped", read("SELECT title FROM scenes WHERE id=2"))
	require.Equal(t, "1", read("SELECT group_concat(performer_id) FROM performers_scenes WHERE scene_id=1"))
	require.Equal(t, "0", read("SELECT count(*) FROM scene_urls WHERE scene_id=1"))
	require.Error(t, write("", "DELETE FROM scenes WHERE id=1"))
	require.Error(t, write("", "INSERT OR REPLACE INTO scenes(id,title,created_at,updated_at) VALUES(1,'Reset',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)"))
	require.NoError(t, write("scene", "UPDATE scenes SET title='Later' WHERE id=1"))
	latest, err := db.EditorialRecord(ctx, scene, false)
	require.NoError(t, err)
	require.Greater(t, latest.Revision, status.Revision)
	// This simulates both an old imported custom value and one supplied by a
	// client. Only an actual protected row has the engine's authoritative key.
	require.NoError(t, write("", "INSERT INTO scene_custom_fields(scene_id,field,value) VALUES(2,'watchtower_editorial_revision',999)"))
	store := NewSceneStore(nil, nil)
	require.NoError(t, txn.WithReadTxn(ctx, db, func(cx context.Context) error {
		values, e := store.GetCustomFieldsBulk(cx, []int{2, 1})
		if e != nil {
			return e
		}
		require.NotContains(t, values[0], "watchtower_editorial_revision")
		require.Equal(t, latest.Revision, values[1]["watchtower_editorial_revision"])
		return nil
	}))
	require.NoError(t, db.Close())
	db = NewDatabase()
	require.NoError(t, db.Open(path))
	require.NoError(t, write("", "UPDATE scenes SET title='Scanner' WHERE id=1"))
	require.Equal(t, "Later", read("SELECT title FROM scenes WHERE id=1"))
	ctxManual := WithEditorialIntent(ctx, "scene")
	require.Error(t, txn.WithTxn(ctxManual, db, func(cx context.Context) error {
		tx, e := getTx(cx)
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(cx, "UPDATE scenes SET title='Aborted' WHERE id=2"); e != nil {
			return e
		}
		return errors.New("rollback fixture")
	}))
	other, err := db.EditorialRecord(ctx, EditorialRecord{"scene", 2}, false)
	require.NoError(t, err)
	require.False(t, other.Protected)
	require.Equal(t, "0", read("SELECT count(*) FROM wt_editorial_manual"))
	require.NoError(t, write("scene", "DELETE FROM scenes WHERE id=1"))
	require.NoError(t, write("", "INSERT INTO scenes(id,title,created_at,updated_at) VALUES(1,'Replacement',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)"))
	fresh, err := db.EditorialRecord(ctx, scene, false)
	require.NoError(t, err)
	require.False(t, fresh.Protected)
}

func TestWatchTowerEditorialProfileArtworkAndCastAreIndependentlyOwned(t *testing.T) {
	ctx := context.Background()
	db := NewDatabase()
	require.NoError(t, db.Open(filepath.Join(t.TempDir(), "records.sqlite")))
	t.Cleanup(func() { _ = db.Close() })
	run := func(cx context.Context, query string) error {
		return txn.WithTxn(cx, db, func(cx context.Context) error {
			tx, e := getTx(cx)
			if e != nil {
				return e
			}
			_, e = tx.ExecContext(cx, query)
			return e
		})
	}
	check := func(sql, want string) {
		t.Helper()
		var got string
		require.NoError(t, db.readDB.Get(&got, sql))
		require.Equal(t, want, got)
	}
	require.NoError(t, run(ctx, `INSERT INTO scenes(id,title,created_at,updated_at) VALUES(1,'Work',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP);
        INSERT INTO blobs(checksum,blob) VALUES('a',X'01'),('b',X'02');`))
	require.NoError(t, run(ctx, "INSERT INTO performers(id,name,created_at,updated_at) VALUES(2,'Uncurated',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)"))
	require.NoError(t, run(WithEditorialIntent(ctx, "performer"), "UPDATE performers SET favorite=1,rating=80 WHERE id=2"))
	onlyPreference, err := db.EditorialRecord(ctx, EditorialRecord{"performer", 2}, false)
	require.NoError(t, err)
	require.False(t, onlyPreference.Protected)
	require.NoError(t, run(WithEditorialIntent(ctx, "performer"), `INSERT INTO performers(id,name,image_blob,created_at,updated_at) VALUES(1,'Curated','a',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP);
        INSERT INTO performer_aliases VALUES(1,'Alias'); INSERT INTO performer_custom_fields VALUES(1,'Biography','Personal edit')`))
	require.NoError(t, run(ctx, `UPDATE performers SET name='Imported',image_blob='b',favorite=1,rating=90 WHERE id=1;
        DELETE FROM performer_aliases WHERE performer_id=1; INSERT INTO performer_aliases VALUES(1,'New');
        UPDATE performer_custom_fields SET value='Changed'; INSERT INTO performers_scenes VALUES(1,1)`))
	check("SELECT name||image_blob FROM performers WHERE id=1", "Curateda")
	check("SELECT favorite||':'||rating FROM performers WHERE id=1", "1:90")
	require.NoError(t, run(ctx, "UPDATE performers SET favorite=0,rating=60 WHERE id=1"))
	check("SELECT favorite||':'||rating FROM performers WHERE id=1", "0:60")
	check("SELECT group_concat(alias) FROM performer_aliases", "Alias")
	check("SELECT value FROM performer_custom_fields", "Personal edit")
	check("SELECT count(*) FROM performers_scenes", "1")
	scene, err := db.EditorialRecord(ctx, EditorialRecord{"scene", 1}, false)
	require.NoError(t, err)
	require.False(t, scene.Protected)
	require.NoError(t, run(WithEditorialIntent(ctx, "performer"), "UPDATE performers SET image_blob=NULL WHERE id=1"))
	require.NoError(t, run(ctx, "UPDATE performers SET image_blob='b' WHERE id=1"))
	check("SELECT coalesce(image_blob,'') FROM performers WHERE id=1", "")
}
