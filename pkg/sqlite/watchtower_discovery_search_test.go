//go:build integration

package sqlite_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stashapp/stash/pkg/models"
	"github.com/stashapp/stash/pkg/sqlite"
	"github.com/stashapp/stash/pkg/watchtowercredits"
	"github.com/stretchr/testify/require"
)

func TestWatchTowerDiscoveryFreeTextMatchesNativeAliasRows(t *testing.T) {
	db := sqlite.NewDatabase()
	db.SetBlobStoreOptions(sqlite.BlobStoreOptions{UseDatabase: true})
	path := filepath.Join(t.TempDir(), "search.sqlite")
	require.NoError(t, db.Open(path))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	repo := db.Repository()
	rows := []watchtowercredits.DiscoveryPerformer{
		{Name: "Atlas East", Gender: "MALE", Aliases: []string{"Blue Sky", "Slow Red"}},
		{Name: "Plain Native", Gender: "FEMALE"},
		{Name: "Atlas West", Gender: "FEMALE", Aliases: []string{"Blue Red", "Violet Rain"}, Source: "theporndb", ForeignID: "101"},
		{Name: "Plain Discovery", Gender: "MALE", Source: "theporndb", ForeignID: "102"},
	}
	var ids []int
	require.NoError(t, repo.WithTxn(ctx, func(tx context.Context) error {
		for _, row := range rows {
			p := models.NewPerformer()
			p.Name, p.Aliases = row.Name, models.NewRelatedStrings(row.Aliases)
			gender := models.GenderEnum(row.Gender)
			p.Gender = &gender
			if err := db.Performer.Create(tx, &models.CreatePerformerInput{Performer: &p}); err != nil {
				return err
			}
			ids = append(ids, p.ID)
		}
		return nil
	}))
	alias := &models.PerformerFilterType{Aliases: &models.StringCriterionInput{Modifier: models.CriterionModifierEquals, Value: "Violet Rain"}}
	nested := &models.PerformerFilterType{OperatorFilter: models.OperatorFilter[models.PerformerFilterType]{And: alias}}
	male := &models.PerformerFilterType{Gender: &models.GenderCriterionInput{Modifier: models.CriterionModifierEquals, Value: models.GenderEnumMale}}
	type search struct {
		text   string
		filter *models.PerformerFilterType
	}
	samples := []search{{text: "Atlas Blue"}, {text: "Blue Slow"}, {text: `"Blue Red" OR "Blue Sky"`},
		{text: `Atlas -"Violet Rain"`}, {text: "-Blue"}, {text: "Plain"}, {text: "East Red"}, {text: "West Sky"},
		{text: "Absent"}, {text: "Blue", filter: nested}, {text: "Plain", filter: alias}, {filter: male}, {text: "Plain", filter: male}}
	query := func(c context.Context, sample search) map[string]int {
		t.Helper()
		found := map[string]int{}
		require.NoError(t, repo.WithReadTxn(c, func(tx context.Context) error {
			people, count, err := db.Performer.Query(tx, sample.filter, &models.FindFilterType{Q: &sample.text})
			if err != nil {
				return err
			}
			for _, p := range people {
				found[p.Name] = p.ID
			}
			require.Len(t, found, count)
			return nil
		}))
		return found
	}
	before := make([]map[string]int, len(samples))
	for i, sample := range samples {
		before[i] = query(ctx, sample)
	}
	require.NoError(t, repo.WithTxn(ctx, func(tx context.Context) error {
		for _, id := range ids[2:] {
			if err := db.Performer.Destroy(tx, id); err != nil {
				return err
			}
		}
		return nil
	}))
	scope, rev := strings.Repeat("c", 64), strings.Repeat("1", 64)
	store := watchtowercredits.Store{DatabasePath: path}
	start, err := store.BeginDirectory(ctx, watchtowercredits.DirectorySpec{Scope: scope, Revision: rev, Total: 2})
	require.NoError(t, err)
	ref := watchtowercredits.UploadRef{Scope: scope, Revision: rev, UploadID: start.UploadID}
	_, err = store.AppendDirectory(ctx, watchtowercredits.DirectoryChunk{UploadRef: ref, Performers: rows[2:]})
	require.NoError(t, err)
	_, err = store.CommitDirectory(ctx, ref)
	require.NoError(t, err)
	c, closeRead, err := db.DiscoveryContext(ctx, scope)
	require.NoError(t, err)
	defer closeRead()
	for i, sample := range samples {
		found := query(c, sample)
		require.Len(t, found, len(before[i]), "%+v", sample)
		for name, oldID := range before[i] {
			id, ok := found[name]
			require.True(t, ok, "%+v missing %q", sample, name)
			if slices.Contains(ids[2:], oldID) {
				require.Negative(t, id)
			} else {
				require.Equal(t, oldID, id)
			}
		}
	}
}
