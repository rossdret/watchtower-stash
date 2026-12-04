//go:build integration

package sqlite_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stashapp/stash/pkg/models"
	"github.com/stashapp/stash/pkg/sqlite"
	"github.com/stashapp/stash/pkg/watchtowercredits"
	"github.com/stretchr/testify/require"
)

func TestWatchTowerDiscoveryUsesNativePerformerQueries(t *testing.T) {
	local := sqlite.NewDatabase()
	local.SetBlobStoreOptions(sqlite.BlobStoreOptions{UseDatabase: true})
	path := filepath.Join(t.TempDir(), "native.sqlite")
	require.NoError(t, local.Open(path))
	t.Cleanup(func() { _ = local.Close() })
	store := watchtowercredits.Store{DatabasePath: path}
	scope := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	ctx := context.Background()
	publish := func(owner, rev string, rows []watchtowercredits.DiscoveryPerformer) {
		t.Helper()
		r, err := store.BeginDirectory(ctx, watchtowercredits.DirectorySpec{Scope: owner, Revision: rev, Total: len(rows)})
		require.NoError(t, err)
		ref := watchtowercredits.UploadRef{Scope: owner, Revision: rev, UploadID: r.UploadID}
		if len(rows) != 0 {
			_, err = store.AppendDirectory(ctx, watchtowercredits.DirectoryChunk{UploadRef: ref, Performers: rows})
			require.NoError(t, err)
		}
		_, err = store.CommitDirectory(ctx, ref)
		require.NoError(t, err)
	}
	foreign := "10000000-0000-4000-8000-000000000001"
	rows := []watchtowercredits.DiscoveryPerformer{{Name: "Known Name", Aliases: []string{"Alternate billing"}, Source: "stashdb", ForeignID: foreign, Gender: "FEMALE", Birthdate: "1984-05-22", Country: "CA"}}
	rev := strings.Repeat("1", 64)
	publish(scope, rev, rows)
	publish(other, rev, []watchtowercredits.DiscoveryPerformer{})
	query := func(enrollment, q string) ([]*models.Performer, int) {
		t.Helper()
		c := ctx
		if enrollment != "" {
			var end func()
			var err error
			c, end, err = local.DiscoveryContext(ctx, enrollment)
			require.NoError(t, err)
			defer end()
		}
		var people []*models.Performer
		var total int
		repo := local.Repository()
		require.NoError(t, repo.WithReadTxn(c, func(tx context.Context) error {
			var err error
			people, total, err = local.Performer.Query(tx, nil, &models.FindFilterType{Q: &q})
			return err
		}))
		return people, total
	}
	people, total := query(scope, "Alternate billing")
	require.Equal(t, 1, total)
	require.Len(t, people, 1)
	id := people[0].ID
	require.Negative(t, id)
	require.Equal(t, "1984-05-22", people[0].Birthdate.String())
	require.Equal(t, "CA", people[0].Country)
	_, n := query(other, "Known Name")
	require.Zero(t, n)
	_, n = query("", "Known Name")
	require.Zero(t, n)
	find := func(enrollment string) (*models.Performer, error) {
		t.Helper()
		c, end, err := local.DiscoveryContext(ctx, enrollment)
		if err != nil {
			return nil, err
		}
		defer end()
		repo := local.Repository()
		var p *models.Performer
		err = repo.WithReadTxn(c, func(tx context.Context) error { var e error; p, e = local.Performer.Find(tx, id); return e })
		return p, err
	}
	p, err := find(scope)
	require.NoError(t, err)
	require.Equal(t, id, p.ID)
	p, err = find(other)
	require.NoError(t, err)
	require.Nil(t, p)
	repo := local.Repository()
	// Pin a scoped request while a second connection imports an exact owner.
	// That request must keep the original negative row and the next request
	// must immediately pick up the import on its own main snapshot.
	prior, release, err := local.DiscoveryContext(ctx, scope)
	require.NoError(t, err)
	t.Cleanup(release)
	original := models.NewPerformer()
	original.Name = "Preserved local name"
	original.URLs = models.NewRelatedStrings([]string{"https://www.stashdb.org/performers/" + strings.ToUpper(foreign) + "/"})
	require.NoError(t, repo.WithTxn(ctx, func(tx context.Context) error {
		return local.Performer.Create(tx, &models.CreatePerformerInput{Performer: &original})
	}))
	_, n = query(scope, "Known Name")
	require.Zero(t, n)
	p, err = find(scope)
	require.NoError(t, err)
	require.NotNil(t, p)
	require.Equal(t, original.ID, p.ID)
	p, err = local.Performer.Find(prior, id)
	require.NoError(t, err)
	require.NotNil(t, p)
	require.Equal(t, id, p.ID)
	release()
	p, err = find(scope)
	require.NoError(t, err)
	require.Equal(t, original.ID, p.ID)
	publish(scope, strings.Repeat("2", 64), nil)
	p, err = find(scope)
	require.NoError(t, err)
	require.Equal(t, original.ID, p.ID)
	require.NoError(t, repo.WithTxn(ctx, func(tx context.Context) error {
		_, _, err := local.ExecSQL(tx, `INSERT INTO performer_stash_ids(performer_id,endpoint,stash_id) VALUES(?,?,'20000000-0000-4000-8000-000000000002')`, []interface{}{original.ID, "https://stashdb.org/graphql"})
		return err
	}))
	p, err = find(scope)
	require.NoError(t, err)
	require.Nil(t, p)

	// Reopening after a sidecar replacement cannot reuse its earlier
	// connection-private rows, even at the same path and enrollment.
	require.NoError(t, local.Close())
	require.NoError(t, os.Rename(store.SidecarPath(), store.SidecarPath()+".previous"))
	require.NoError(t, local.Open(path))
	publish(scope, rev, []watchtowercredits.DiscoveryPerformer{{Source: "theporndb", ForeignID: "replacement", Name: "Restored catalog"}})
	_, n = query(scope, "Restored catalog")
	require.Equal(t, 1, n)
	_, n = query(scope, "Known Name")
	require.Zero(t, n)
}

func BenchmarkWatchTowerDiscoveryDirectory(b *testing.B) {
	ctx := context.Background()
	scope, revision := strings.Repeat("b", 64), strings.Repeat("a", 64)
	local := sqlite.NewDatabase()
	local.SetBlobStoreOptions(sqlite.BlobStoreOptions{UseDatabase: true})
	path := filepath.Join(b.TempDir(), "sampling.sqlite")
	require.NoError(b, local.Open(path))
	b.Cleanup(func() { local.Close() })
	repo := local.Repository()
	const count = 7000
	require.NoError(b, repo.WithTxn(ctx, func(tx context.Context) error {
		_, _, err := local.ExecSQL(tx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
			INSERT INTO performers(id,name,created_at,updated_at,gender) SELECT i,printf('Native %05d',i),CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'MALE' FROM n`, []interface{}{count})
		if err != nil {
			return err
		}
		_, _, err = local.ExecSQL(tx, `INSERT INTO performer_stash_ids(performer_id,endpoint,stash_id) SELECT id,'https://theporndb.net/graphql',CAST(id AS TEXT) FROM performers`, nil)
		return err
	}))
	store := watchtowercredits.Store{DatabasePath: path}
	s, err := store.BeginDirectory(ctx, watchtowercredits.DirectorySpec{Scope: scope, Revision: revision, Total: count})
	require.NoError(b, err)
	ref := watchtowercredits.UploadRef{Scope: scope, Revision: revision, UploadID: s.UploadID}
	for offset := 0; offset < count; offset += 200 {
		var rows []watchtowercredits.DiscoveryPerformer
		for n := offset; n < offset+200; n++ {
			rows = append(rows, watchtowercredits.DiscoveryPerformer{Source: "theporndb", ForeignID: fmt.Sprint(count + n + 1), Name: fmt.Sprintf("Discovery %05d", n), Aliases: []string{fmt.Sprintf("Alias %05d", n)}, Gender: "FEMALE"})
		}
		_, err := store.AppendDirectory(ctx, watchtowercredits.DirectoryChunk{UploadRef: ref, Offset: offset, Performers: rows})
		require.NoError(b, err)
	}
	_, err = store.CommitDirectory(ctx, ref)
	require.NoError(b, err)
	alias := "Alias 04123"
	female := &models.PerformerFilterType{Gender: &models.GenderCriterionInput{Value: models.GenderEnumFemale, Modifier: models.CriterionModifierEquals}}
	for _, sample := range []struct {
		name   string
		q      *string
		filter *models.PerformerFilterType
		want   int
	}{
		{"all", nil, nil, count * 2}, {"alias", &alias, nil, 1}, {"gender", nil, female, count},
	} {
		b.Run(sample.name, func(b *testing.B) {
			for n := 0; n < b.N; n++ {
				c, end, err := local.DiscoveryContext(ctx, scope)
				require.NoError(b, err)
				err = repo.WithReadTxn(c, func(tx context.Context) error {
					rows, total, err := local.Performer.Query(tx, sample.filter, &models.FindFilterType{Q: sample.q})
					require.Equal(b, sample.want, total)
					require.NotEmpty(b, rows)
					return err
				})
				end()
				require.NoError(b, err)
			}
		})
	}
}
