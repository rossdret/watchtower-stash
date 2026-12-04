package watchtowercredits

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func wallRef(t testing.TB, s Store, kind string, spec DirectorySpec) UploadRef {
	t.Helper()
	receipt, err := s.BeginWorkWall(context.Background(), kind, spec)
	if err != nil {
		t.Fatal(err)
	}
	return UploadRef{Scope: spec.Scope, Revision: spec.Revision, UploadID: receipt.UploadID}
}
func wallFixture(id, title, status string) WorkWallRow {
	return WorkWallRow{ID: id, Title: title, SourceStatus: status, SourceLabel: status}
}
func wallRequest(scope string) WorkWallQuery {
	return WorkWallQuery{Scope: scope, Page: 1, PerPage: 24}
}
func wallIDs(page *WorkWallPage) []string {
	var ids []string
	for _, r := range page.Items {
		ids = append(ids, r.ID)
	}
	return ids
}

func TestWorkWallPublications(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	scope, rev := strings.Repeat("a", 64), strings.Repeat("b", 64)
	q := wallRequest(scope)
	if _, err := s.WorkWallPage(ctx, "movies", q); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(filepath.Dir(s.DatabasePath)); err != nil || len(files) != 1 {
		t.Fatal("page created a sidecar")
	}
	spec := DirectorySpec{Scope: scope, Revision: rev, Total: 3}
	ref := wallRef(t, s, "movies", spec)
	high, low, rating := 0, 6, 80
	a := wallFixture("movie:"+strings.Repeat("4", 64), "Identical edition title", "missing")
	catalogRuntime, sourceRuntime := float64(3600), float64(7200)
	a.CatalogDurationSeconds = &catalogRuntime
	a.DurationSeconds = &sourceRuntime
	a.ArtworkRank = &low
	a.Categories = []string{"Specials"}
	a.Rating100 = &rating
	b := wallFixture("movie:"+strings.Repeat("5", 64), "Identical edition title", "duplicate")
	b.ArtworkRank = &high
	b.Categories = []string{"Other"}
	b.SearchAliases = []string{"Release 100%_match"}
	c := wallFixture("movie:"+strings.Repeat("6", 64), "Withheld", "provider")
	c.MatchExhausted = true
	if _, err := s.AppendWorkWall(ctx, "scenes", ref, 0, []WorkWallRow{a}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := s.CommitWorkWall(ctx, "scenes", ref); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := s.AppendWorkWall(ctx, "movies", ref, 0, []WorkWallRow{a, a}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := s.AppendWorkWall(ctx, "movies", ref, 0, []WorkWallRow{a, b}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitWorkWall(ctx, "movies", ref); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := s.WorkWallPage(ctx, "movies", q); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := s.AppendWorkWall(ctx, "movies", ref, 0, []WorkWallRow{a, b}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendWorkWall(ctx, "movies", ref, 0, []WorkWallRow{b, a}); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := s.AppendWorkWall(ctx, "movies", ref, 2, []WorkWallRow{c}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitWorkWall(ctx, "movies", ref); err != nil {
		t.Fatal(err)
	}
	check := func(want []string, total int) {
		t.Helper()
		page, err := s.WorkWallPage(ctx, "movies", q)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != total || !reflect.DeepEqual(wallIDs(page), want) || page.Revision != rev ||
			!reflect.DeepEqual(page.Categories, []string{"Other", "Specials"}) {
			t.Fatalf("incorrect page %+v", page)
		}
	}
	q.Sort = "artwork"
	check([]string{b.ID, a.ID}, 2)
	q.Sort = "title"
	q.PerPage = 1
	q.Page = 2
	check([]string{b.ID}, 2)
	q.Page = 1
	q.Q = "100%_M"
	check([]string{b.ID}, 1)
	q.Q = "100%_missing"
	check(nil, 0)
	q.Q = ""
	q.Context.Filters = map[string]any{"availability": "provider"}
	check([]string{b.ID}, 1)
	q.Context.Filters["include_unmatched"] = true
	check([]string{b.ID}, 2)
	q.Context.Filters = map[string]any{"category": "specials", "rating": float64(4)}
	check([]string{a.ID}, 1)
	q.Context.Filters = map[string]any{"runtime_min": float64(110)}
	check(nil, 0)
	q.Context.Filters = map[string]any{"runtime_min": float64(60)}
	check([]string{a.ID}, 1)
	q.Criteria = map[string]any{"stash_id_endpoint": map[string]any{"modifier": "EQUALS", "stash_id": "test"}}
	if _, err := s.WorkWallPage(ctx, "movies", q); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	q = wallRequest(scope)
	q.Revision = strings.Repeat("c", 64)
	if _, err := s.WorkWallPage(ctx, "movies", q); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := s.WorkWallPage(ctx, "movies", wallRequest(strings.Repeat("9", 64))); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	next := wallRef(t, s, "movies", DirectorySpec{Scope: scope, Revision: q.Revision, Total: 0})
	q.Revision = rev
	check([]string{b.ID, a.ID}, 2)
	if _, err := s.CommitWorkWall(ctx, "movies", next); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkWallPage(ctx, "movies", q); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if page, err := s.WorkWallPage(ctx, "movies", wallRequest(scope)); err != nil || page.Total != 0 {
		t.Fatal(page, err)
	}
	if _, err := os.Stat(s.SidecarPath()); !os.IsNotExist(err) {
		t.Fatal("wall modified performer sidecar")
	}
	raw, err := os.ReadFile(s.DatabasePath)
	if err != nil || string(raw) != "untouched native library" {
		t.Fatal("wall modified library")
	}
}

func TestWorkWallSceneFilters(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	scope := strings.Repeat("e", 64)
	ref := wallRef(t, s, "scenes", DirectorySpec{Scope: scope, Revision: strings.Repeat("c", 64), Total: 3})
	rating := 82
	one := wallFixture("9", "First", "missing")
	one.Performers = []WorkWallReference{{ID: "72", Name: "Straße"}}
	one.Tags = []WorkWallReference{{ID: "1", Name: "Action"}, {ID: "2", Name: "Archive"}}
	two := wallFixture("10", "Second", "provider")
	two.Rating100 = &rating
	two.Tags = []WorkWallReference{{ID: "1", Name: "Action"}}
	three := wallFixture("11", "Third", "local")
	if _, err := s.AppendWorkWall(ctx, "scenes", ref, 0, []WorkWallRow{one, two, three}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitWorkWall(ctx, "scenes", ref); err != nil {
		t.Fatal(err)
	}
	q := wallRequest(scope)
	q.Sort = "title"
	check := func(want ...string) {
		t.Helper()
		page, err := s.WorkWallPage(ctx, "scenes", q)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(wallIDs(page), want) || page.Total != len(want) {
			t.Fatalf("got %v want %v", wallIDs(page), want)
		}
	}
	q.Q = "ß"
	check("9")
	q.Q = "s"
	check("9", "10")
	q.Q = "se"
	check("9", "10")
	q.Q = "STRASSE"
	check("9")
	q.Q = ""
	q.Context.Filters = map[string]any{"tag_ids": "2,1,1", "tag_mode": "all"}
	check("9")
	q.Context.Filters = map[string]any{"exclude_tag_ids": "1"}
	check("11")
	q.Context.Filters = map[string]any{"availability": "owned", "min_rating": float64(80)}
	check("10")
	q.Context.Filters = nil
	q.Criteria = map[string]any{"title": map[string]any{"modifier": "EQUALS", "value": "First"}, "OR": map[string]any{"rating100": map[string]any{"modifier": "GREATER_THAN", "value": float64(75)}}}
	check("9", "10")
	q.Criteria = nil
	q.Context.Filters = map[string]any{"studio_id": "4", "include_child_studios": true}
	if _, err := s.WorkWallPage(ctx, "scenes", q); !errors.Is(err, ErrInvalid) {
		t.Fatal("hierarchy was silently flattened")
	}
	q.Context.Filters = map[string]any{"performer_id": "73"}
	if _, err := s.WorkWallPage(ctx, "scenes", q); !errors.Is(err, ErrInvalid) {
		t.Fatal("unresolved saved performer alias answered locally")
	}
	q.Context.Filters = map[string]any{"advanced": "..."}
	if _, err := s.WorkWallPage(ctx, "scenes", q); !errors.Is(err, ErrInvalid) {
		t.Fatal("unsupported filter was ignored")
	}
}

func TestWorkWallRefreshWhileBrowsing(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	scope := strings.Repeat("d", 64)
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	write := func(rev string, total int) UploadRef {
		ref := wallRef(t, s, "scenes", DirectorySpec{Scope: scope, Revision: rev, Total: total})
		rows := make([]WorkWallRow, total)
		for i := range rows {
			rows[i] = wallFixture(fmt.Sprint(i+1), rev, "missing")
		}
		if _, err := s.AppendWorkWall(ctx, "scenes", ref, 0, rows); err != nil {
			t.Fatal(err)
		}
		return ref
	}
	oldRef := write(first, 8)
	if _, err := s.CommitWorkWall(ctx, "scenes", oldRef); err != nil {
		t.Fatal(err)
	}
	newRef := write(second, 7)
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		q := wallRequest(scope)
		q.Page = 2
		q.PerPage = 5
		q.Q = "a"
		for i := 0; i < 24; i++ {
			page, err := s.WorkWallPage(ctx, "scenes", q)
			if i == 0 {
				close(ready)
			}
			if err != nil {
				done <- err
				return
			}
			if page.Revision == first {
				if page.Total != 8 || len(page.Items) != 3 || page.HasMore || page.Items[0].Title != first {
					done <- errors.New("torn old page")
					return
				}
			} else if page.Revision != second || page.Total != 0 || len(page.Items) != 0 || page.HasMore {
				done <- errors.New("torn new page")
				return
			}
		}
		done <- nil
	}()
	<-ready
	if _, err := s.CommitWorkWall(ctx, "scenes", newRef); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	q := wallRequest(scope)
	q.Page = 3
	q.PerPage = 5
	page, err := s.WorkWallPage(ctx, "scenes", q)
	if err != nil || page.Total != 7 || page.HasMore || len(page.Items) != 0 {
		t.Fatal(page, err)
	}
}

func BenchmarkWorkWallRead(b *testing.B) {
	ctx := context.Background()
	path := filepath.Join(b.TempDir(), "fixture.sqlite")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		b.Fatal(err)
	}
	s := Store{DatabasePath: path}
	scope := strings.Repeat("a", 64)

	for _, kind := range []string{"scenes", "movies"} {
		total := 30000
		if kind == "scenes" {
			total = 212000
		}
		ref := wallRef(b, s, kind, DirectorySpec{Scope: scope, Revision: strings.Repeat("b", 64), Total: total})
		for start := 0; start < total; start += MaxChunkRows {
			chunk := make([]WorkWallRow, MaxChunkRows)
			for i := range chunk {
				n := start + i + 1
				id := fmt.Sprint(n)
				if kind == "movies" {
					id = fmt.Sprintf("movie:%064x", n)
				}
				r := wallFixture(id, fmt.Sprintf("Fixture title %05d", n), []string{"provider", "missing", "local", "duplicate"}[n%4])
				r.SearchAliases = []string{fmt.Sprintf("Alternative release name %05d", n)}
				r.Performers = []WorkWallReference{{ID: "1", Name: fmt.Sprintf("Fixture Performer %02d", n%100)}}
				rank := n % 7
				r.ArtworkRank = &rank
				chunk[i] = r
			}
			if _, err := s.AppendWorkWall(ctx, kind, ref, start, chunk); err != nil {
				b.Fatal(err)
			}
		}
		if _, err := s.CommitWorkWall(ctx, kind, ref); err != nil {
			b.Fatal(err)
		}
		for _, mode := range []string{"open", "search", "missing", "search_missing", "broad", "broad_missing"} {
			b.Run(kind+"/"+mode, func(b *testing.B) {
				q := wallRequest(scope)
				if strings.Contains(mode, "search") {
					q.Q = "name 015"
				}
				if strings.Contains(mode, "broad") {
					q.Q = "r"
				}
				if strings.Contains(mode, "missing") {
					q.Context.Filters = map[string]any{"availability": "missing"}
				}
				for i := 0; i < b.N; i++ {
					p, err := s.WorkWallPage(ctx, kind, q)
					if err != nil || p.Total == 0 {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
