package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWatchtowerFeatureFolderUsesStashNamespace(t *testing.T) {
	for _, c := range []struct {
		root, folder, name, browser string
		feature                     bool
	}{
		{"/media/Films", "/media/Films/WatchTower Movie Imports/job", "feature.mp4", "movie", true},
		{"/media/Films", "/media/Films/WatchTower Scene Imports/job", "clip.mp4", "scene", false},
		{"/media/Films", "/media/Films", "ordinary.mkv", "", true},
		{"/media/Films", "/media/films/WatchTower Movie Imports/job", "feature.mp4", "", false},
		{"/media/Films", "/untrusted/WatchTower Movie Imports/job", "feature.mp4", "", false},
		{"/media/Films", "/media/Films extras", "ordinary.mkv", "", false},
		{"/media/Films", "/media/Films/../films", "ordinary.mkv", "", false},
		{"/media/Films", "/media/Films", "chapter-2.mp4", "", false},
		{`D:\Media\Films`, `d:\MEDIA\FILMS\WatchTower Movie Imports\job`, "feature.mp4", "movie", true},
		{`\\NAS\share\Films`, `\\nas\SHARE\films`, "feature.mp4", "", true},
	} {
		root, valid := normalizedWorkPath(c.root)
		require.True(t, valid)
		browser, feature := classifyWorkPath(root, fileEvidence{assetSignature: assetSignature{FileID: 1}, Folder: c.folder, Name: c.name})
		require.Equal(t, c.browser, browser)
		require.Equal(t, c.feature, feature)
	}
	for _, bad := range []string{"/", `D:\`, `\\NAS\share`, "", "relative/films", "/parent/../other"} {
		_, ok := normalizedWorkPath(bad)
		require.False(t, ok)
	}
}

func TestWatchtowerInventoryAndScansShareExistingFullMovieEvidence(t *testing.T) {
	ctx := context.Background()
	db := NewDatabase()
	filename := filepath.Join(t.TempDir(), "stash.sqlite")
	require.NoError(t, db.Open(filename))
	t.Cleanup(func() { _ = db.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.writeDB.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	root := "/custom/Full Features"
	exec(`INSERT INTO folders(id,path,basename,mod_time,created_at,updated_at) VALUES(23,?,'Full Features',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, root)
	exec(`INSERT INTO scenes(id,title,created_at,updated_at) VALUES(44,'Fixture feature',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	exec(`INSERT INTO files(id,parent_folder_id,basename,size,mod_time,created_at,updated_at) VALUES(22,23,'feature.mp4',1000,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	exec(`INSERT INTO scenes_files VALUES(44,22,1)`)
	exec(`INSERT INTO scene_stash_ids(scene_id,endpoint,stash_id) VALUES(44,'https://stashdb.org/graphql','10000000-0000-4000-8000-000000000001')`)
	const page = "https://en.paradisehill.cc/one-fixture-film/"
	exec(`INSERT INTO scene_urls(scene_id,position,url) VALUES(44,0,?)`, page)
	q := WorkTypeInput{Source: "stash", SourceID: "44"}
	kind := func() string {
		t.Helper()
		w, err := db.ReadWorkType(ctx, q)
		require.NoError(t, err)
		return w.WorkType
	}
	// This file is outside the built-in root; adoption of the installation's
	// configured root recognizes its single verified original film page.
	_, err := db.InventoryWorkTypes(ctx, 0, 100, nil)
	require.NoError(t, err)
	require.Equal(t, "scene", kind())
	_, err = db.InventoryWorkTypes(ctx, 44, 100, &root)
	require.ErrorIs(t, err, ErrWorkTypeConflict)
	_, err = db.InventoryWorkTypes(ctx, 0, 100, &root)
	require.NoError(t, err)
	require.Equal(t, "movie", kind())
	require.NoError(t, db.Close())
	require.NoError(t, db.Open(filename))
	scan := func() { t.Helper(); require.NoError(t, db.ReconcileUnchangedVideo(ctx, 22)) }
	scan()
	require.Equal(t, "movie", kind())
	for _, other := range []string{page + "?bad=1", "https://en.paradisehill.cc/second-film/", "https://en.paradisehill.cc/search/", "https://stashdb.org/scenes/10000000-0000-4000-8000-000000000001"} {
		exec(`INSERT INTO scene_urls(scene_id,position,url) VALUES(44,1,?)`, other)
		scan()
		require.Equal(t, "scene", kind())
		exec("DELETE FROM scene_urls WHERE scene_id=44 AND position=1")
	}
	exec("UPDATE files SET size=0 WHERE id=22")
	scan()
	require.Equal(t, "scene", kind())
	exec("UPDATE files SET size=3000 WHERE id=22")
	exec("UPDATE scenes SET title='Fixture: Chapter 3' WHERE id=44")
	scan()
	require.Equal(t, "scene", kind())
	exec("UPDATE scenes SET title='Fixture feature' WHERE id=44")
	exec(`INSERT INTO files(id,parent_folder_id,basename,size,mod_time,created_at,updated_at) VALUES(24,23,'alternate.mp4',800,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	exec("INSERT INTO scenes_files VALUES(44,24,0)")
	scan()
	require.Equal(t, "scene", kind())
	exec("DELETE FROM scene_urls WHERE scene_id=44")
	exec(`INSERT INTO scene_urls(scene_id,position,url) VALUES(44,0,'https://www.themoviedb.org/movie/49')`)
	scan()
	require.Equal(t, "movie", kind())
	// Existing tags use WatchTower's punctuation and whitespace normalization.
	exec("DELETE FROM scene_urls WHERE scene_id=44")
	exec("DELETE FROM scene_stash_ids WHERE scene_id=44")
	exec("UPDATE folders SET path='/outside' WHERE id=23")
	exec("INSERT INTO tags(id,name,created_at,updated_at) VALUES(3,'Feature-Length Film',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)")
	exec("INSERT INTO scenes_tags(scene_id,tag_id) VALUES(44,3)")
	scan()
	require.Equal(t, "movie", kind())
}
