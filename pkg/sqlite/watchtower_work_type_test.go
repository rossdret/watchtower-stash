package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stashapp/stash/pkg/models"
	"github.com/stashapp/stash/pkg/txn"
	"github.com/stretchr/testify/require"
)

func TestWatchTowerScannedWorkKeepsAuthorityAndRecognizesOnlyTheSameAsset(t *testing.T) {
	db := NewDatabase()
	require.NoError(t, db.Open(filepath.Join(t.TempDir(), "stash.sqlite")))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.writeDB.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO folders(id,basename,path,mod_time,created_at,updated_at) VALUES(31,'media','/media',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	add := func(id, file int, oshash, phash string) {
		t.Helper()
		exec(`INSERT INTO scenes(id,title,details,created_at,updated_at) VALUES(?,'Kept title','Kept description',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, id)
		if file == 0 {
			return
		}
		exec(`INSERT INTO files(id,parent_folder_id,basename,size,mod_time,created_at,updated_at) VALUES(?,31,?||'.mp4',123456,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, file, file)
		exec(`INSERT INTO scenes_files(scene_id,file_id,"primary") VALUES(?,?,1)`, id, file)
		exec(`INSERT INTO files_fingerprints(file_id,type,fingerprint) VALUES (?,'oshash',?),(?,'phash',?)`, file, oshash, file, phash)
	}
	add(1, 11, "sampled-a", "perceptual-a")
	add(2, 0, "", "")
	exec(`INSERT INTO scene_urls(scene_id,position,url) VALUES(2,0,'https://www.themoviedb.org/movie/47')`)
	native := WorkTypeInput{Source: "stash", SourceID: "1"}
	read := func(q WorkTypeInput) WorkTypeInput {
		t.Helper()
		result, err := db.ReadWorkType(ctx, q)
		require.NoError(t, err)
		return result
	}
	cycle := func() {
		t.Helper()
		after := 0
		for {
			p, err := db.InventoryWorkTypes(ctx, after, 1, nil)
			require.NoError(t, err)
			if p.Done {
				break
			}
			require.Greater(t, p.After, after)
			after = p.After
		}
	}
	require.Equal(t, "0", read(native).Revision)
	var count int
	require.NoError(t, db.readDB.Get(&count, `SELECT count(*) FROM sqlite_master WHERE name LIKE 'wt_work_%'`))
	require.Zero(t, count)
	cycle()
	require.Equal(t, "tmdb:47", read(WorkTypeInput{Source: "stash", SourceID: "2"}).EditionID)
	manual := WorkTypeInput{Source: "stash", SourceID: "1", Revision: read(native).Revision, Authority: "manual", WorkType: "movie", EditionID: "cut:long"}
	saved, err := db.SetWorkType(ctx, manual)
	require.NoError(t, err)
	_, err = db.SetWorkType(ctx, manual)
	require.ErrorIs(t, err, ErrWorkTypeConflict)
	browser := WorkTypeInput{Source: "browser", SourceID: "receipt-1", SceneID: "1", Authority: "intake", WorkType: "scene"}
	linked, err := db.SetWorkType(ctx, browser)
	require.NoError(t, err)
	require.Equal(t, "movie", linked.WorkType)
	require.Equal(t, saved.Revision, linked.Revision)
	require.NoError(t, txn.WithTxn(ctx, db, func(ctx context.Context) error {
		return db.Scene.SetCustomFields(ctx, 1, models.CustomFieldsInput{Full: map[string]any{
			"watchtower_work_type": "scene", "watchtower_work_type_authority": "scan", "watchtower_edition_id": "wrong", "other": "kept"}})
	}))
	exec("UPDATE files SET basename='renamed.mp4' WHERE id=11")
	require.NoError(t, db.ReconcileUnchangedVideo(ctx, 11))
	cycle()
	require.Equal(t, saved, read(native))
	exec("INSERT INTO files_fingerprints VALUES(11,'md5','newly-calculated')")
	cycle()
	require.Equal(t, saved, read(native))
	exec(`INSERT INTO files(id,parent_folder_id,basename,size,mod_time,created_at,updated_at) VALUES(19,31,'other-encoding.mp4',12,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	exec(`UPDATE scenes_files SET "primary"=0 WHERE file_id=11`)
	exec(`INSERT INTO scenes_files VALUES(1,19,1)`)
	cycle()
	require.Equal(t, saved, read(native))
	exec("DELETE FROM scenes_files WHERE file_id=19")
	exec(`UPDATE scenes_files SET "primary"=1 WHERE file_id=11`)
	cycle()
	var values []string
	require.NoError(t, db.readDB.Select(&values, `SELECT value FROM scene_custom_fields WHERE scene_id=1 ORDER BY field`))
	require.Equal(t, []string{"kept", "cut:long", "movie", "manual"}, values)
	// Replacement with the same ID, path and length has different content.
	exec("UPDATE files_fingerprints SET fingerprint='replacement' WHERE file_id=11")
	require.NoError(t, db.ReconcileUnchangedVideo(ctx, 11))
	require.Equal(t, "scan", read(native).Authority)
	require.Empty(t, read(WorkTypeInput{Source: "browser", SourceID: "receipt-1"}).SceneID)
	// A delayed receipt for the old bytes cannot bind to this replacement.
	_, err = db.SetWorkType(ctx, browser)
	require.ErrorIs(t, err, ErrWorkTypeConflict)
	// A separately recreated file has the matching size and both fingerprints.
	add(3, 13, "sampled-a", "perceptual-a")
	cycle()
	recovered := read(WorkTypeInput{Source: "stash", SourceID: "3"})
	require.Equal(t, "cut:long", recovered.EditionID)
	require.Equal(t, "manual", recovered.Authority)
	require.Equal(t, "3", read(WorkTypeInput{Source: "browser", SourceID: "receipt-1"}).SceneID)
	// A simultaneous native duplicate must never inherit the manual record.
	add(4, 14, "sampled-a", "perceptual-a")
	cycle()
	require.Equal(t, "scan", read(WorkTypeInput{Source: "stash", SourceID: "4"}).Authority)
	exec("DELETE FROM scenes WHERE id IN (3,4)")
	add(5, 15, "sampled-a", "perceptual-a")
	cycle()
	require.Equal(t, "scan", read(WorkTypeInput{Source: "stash", SourceID: "5"}).Authority)
	// Two live copies have not yet been inventoried. Neither gets the old
	// classification merely by being picked first during the next scan.
	add(6, 16, "other", "other-phash")
	cycle()
	other := WorkTypeInput{Source: "stash", SourceID: "6"}
	_, err = db.SetWorkType(ctx, WorkTypeInput{Source: "stash", SourceID: "6", Revision: read(other).Revision, Authority: "manual", WorkType: "movie"})
	require.NoError(t, err)
	exec("DELETE FROM scenes WHERE id=6")
	add(7, 17, "other", "other-phash")
	add(8, 18, "other", "other-phash")
	cycle()
	for _, id := range []string{"7", "8"} {
		require.Equal(t, "scan", read(WorkTypeInput{Source: "stash", SourceID: id}).Authority)
	}
}

func TestWatchTowerSourceWorkUsesConditionalCorrection(t *testing.T) {
	db := NewDatabase()
	require.NoError(t, db.Open(filepath.Join(t.TempDir(), "stash.sqlite")))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	for _, src := range []string{"iptv", "browser", "whisparr"} {
		input := WorkTypeInput{Source: src, SourceID: "same", WorkType: "scene", Authority: "intake"}
		auto, err := db.SetWorkType(ctx, input)
		require.NoError(t, err)
		wrong := input
		wrong.WorkType = "movie"
		_, err = db.SetWorkType(ctx, wrong)
		require.ErrorIs(t, err, ErrWorkTypeConflict)
		q := input
		q.WorkType, q.Authority, q.Revision, q.EditionID = "movie", "manual", auto.Revision, "supplier:edition-2"
		saved, err := db.SetWorkType(ctx, q)
		require.NoError(t, err)
		replayed, err := db.SetWorkType(ctx, input)
		require.NoError(t, err)
		require.Equal(t, saved, replayed)
		_, err = db.SetWorkType(ctx, q)
		require.True(t, errors.Is(err, ErrWorkTypeConflict))
	}
}
