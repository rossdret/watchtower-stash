package watchtowercredits

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func closeTestTransaction(t *testing.T, tx *sql.Tx) {
	t.Helper()
	var err error
	finishTransaction(tx, &err)
	if err != nil {
		t.Error(err)
	}
}

func testStore(t *testing.T) Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Stash #%+ café.sqlite")
	if err := os.WriteFile(path, []byte("untouched native library"), 0600); err != nil {
		t.Fatal(err)
	}
	return Store{DatabasePath: path}
}

func credits() Snapshot {
	return Snapshot{
		Scope:    strings.Repeat("1", 64),
		Revision: strings.Repeat("a", 64),
		Coverage: Coverage{DiscoveryStatus: "ready", Scenes: Count{InLibrary: 2, Total: 3}},
		Scenes: []Scene{
			{ID: "32", Title: "Third", SourceStatus: "duplicate", InLibrary: true},
			{ID: "1", Title: "First", SourceStatus: "missing", SourceLabel: "Missing", Date: "2021"},
			{ID: "20", Title: "Second", SourceStatus: "provider", InLibrary: true},
		},
	}
}

func writeOK(t *testing.T, store Store, value Snapshot) {
	t.Helper()
	if err := store.Publish(context.Background(), value); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

func readPage(t *testing.T, store Store, scope string, missing bool, limit, offset int) *Page {
	t.Helper()
	page, err := store.Read(context.Background(), scope, missing, limit, offset)
	if err != nil {
		t.Fatalf("read page: %v", err)
	}
	return page
}

func TestReadIsReadOnlyAndPagesFollowPublishedOrder(t *testing.T) {
	store := testStore(t)
	s := credits()
	if _, err := store.Read(context.Background(), s.Scope, true, 1, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent sidecar: %v", err)
	}
	before, err := os.ReadDir(filepath.Dir(store.DatabasePath))
	if err != nil || len(before) != 1 {
		t.Fatalf("a read created a sidecar: %v, %v", before, err)
	}
	writeOK(t, store, s)
	reopened := Store{DatabasePath: store.DatabasePath}
	page := readPage(t, reopened, s.Scope, true, 2, 0)
	if !slices.Equal(page.Scenes, s.Scenes[:2]) || page.Total != 3 || !page.HasMore || page.Revision != s.Revision || page.Coverage != s.Coverage {
		t.Fatalf("first published page: %+v", page)
	}
	page = readPage(t, reopened, s.Scope, false, 1, 1)
	if page.Total != 2 || page.HasMore || !slices.Equal(page.Scenes, s.Scenes[2:]) {
		t.Fatalf("library subset did not retain its original order: %+v", page)
	}
	page = readPage(t, reopened, s.Scope, true, 1, 10)
	if page.Total != 3 || page.HasMore || page.Scenes == nil || len(page.Scenes) != 0 {
		t.Fatalf("out-of-range page: %+v", page)
	}
	if _, err := store.Read(context.Background(), strings.Repeat("2", 64), false, 1, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another source read these credits: %v", err)
	}
	main, err := os.ReadFile(store.DatabasePath)
	if err != nil || string(main) != "untouched native library" {
		t.Fatalf("native library changed: %v", err)
	}
}

func TestPublishReplacesMissingWithImportedAndSeparatesScopes(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	original := credits()
	writeOK(t, store, original)
	other := credits()
	other.Scope = strings.Repeat("2", 64)
	writeOK(t, store, other)

	next := credits()
	next.ExpectedRevision, next.Revision = original.Revision, strings.Repeat("b", 64)
	next.Scenes[1] = Scene{ID: "7", Title: "First", SourceStatus: "local", InLibrary: true}
	next.Coverage.Scenes.InLibrary = 3
	writeOK(t, store, next)
	writeOK(t, store, next) // Retry after the original response was lost.
	if err := store.Publish(ctx, original); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale write accepted: %v", err)
	}
	sameRevision := next
	sameRevision.Scenes = slices.Clone(next.Scenes)
	sameRevision.Scenes[1].Title = "Different content"
	if err := store.Publish(ctx, sameRevision); !errors.Is(err, ErrConflict) {
		t.Fatalf("same revision accepted different content: %v", err)
	}
	page := readPage(t, store, original.Scope, false, 20, 0)
	if page.Total != 3 || !slices.Equal(page.Scenes, next.Scenes) || page.Revision != next.Revision {
		t.Fatalf("imported edition did not replace missing credit: %+v", page)
	}
	if page = readPage(t, store, other.Scope, true, 20, 0); !slices.Equal(page.Scenes, original.Scenes) {
		t.Fatalf("unrelated performer was overwritten: %+v", page)
	}
}

func TestFailedPublicationPreservesEveryPreviousRow(t *testing.T) {
	store := testStore(t)
	s := credits()
	writeOK(t, store, s)
	db, err := store.open(true)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an error after a replacement has removed the old rows and
	// inserted its first scene. Neither the rows nor the new revision can leak.
	_, err = db.Exec("CREATE TRIGGER interrupt BEFORE INSERT ON scenes WHEN NEW.id='1' BEGIN SELECT RAISE(ABORT,'interrupted'); END")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	next := credits()
	next.ExpectedRevision, next.Revision = s.Revision, strings.Repeat("c", 64)
	next.Scenes[0].Title = "Unpublished title"
	if err := store.Publish(context.Background(), next); err == nil {
		t.Fatal("injected interruption did not fail")
	}
	page := readPage(t, store, s.Scope, true, 20, 0)
	if page.Revision != s.Revision || !slices.Equal(page.Scenes, s.Scenes) || page.Coverage != s.Coverage {
		t.Fatalf("interrupted publication leaked: %+v", page)
	}
}

func TestReaderSeesPreviousCreditsDuringWriteTransaction(t *testing.T) {
	store := testStore(t)
	s := credits()
	writeOK(t, store, s)
	db, err := store.open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestTransaction(t, tx)
	if _, err := tx.Exec("DELETE FROM scenes WHERE scope=?", s.Scope); err != nil {
		t.Fatal(err)
	}
	page := readPage(t, store, s.Scope, true, 20, 0)
	if page.Revision != s.Revision || !slices.Equal(page.Scenes, s.Scenes) {
		t.Fatalf("reader observed uncommitted change: %+v", page)
	}
}

func TestConcurrentWritersFromSameRevisionHaveOneWinner(t *testing.T) {
	store := testStore(t)
	start := credits()
	writeOK(t, store, start)
	results := make(chan error, 2)
	for _, key := range []string{"b", "c"} {
		next := credits()
		next.ExpectedRevision, next.Revision = start.Revision, strings.Repeat(key, 64)
		go func() { results <- store.Publish(context.Background(), next) }()
	}
	var successes, conflicts int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected concurrent result: %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successful writes %d, conflicts %d", successes, conflicts)
	}
}

func TestEmptySnapshotIsDistinctFromAnUnpublishedScope(t *testing.T) {
	store := testStore(t)
	s := credits()
	s.Scenes = []Scene{}
	s.Coverage.Scenes = Count{}
	writeOK(t, store, s)
	page := readPage(t, store, s.Scope, false, 24, 0)
	if page.Total != 0 || page.HasMore || page.Scenes == nil || len(page.Scenes) != 0 || page.Revision != s.Revision {
		t.Fatalf("empty publication: %+v", page)
	}
}

func TestInvalidInputCannotStartAPublication(t *testing.T) {
	store := testStore(t)
	for _, invalid := range []func(*Snapshot){
		func(s *Snapshot) { s.Scope = "../catalog" },
		func(s *Snapshot) { s.Revision = "" },
		func(s *Snapshot) { s.ExpectedRevision = "old" },
		func(s *Snapshot) { s.Coverage.Scenes.InLibrary = 4 },
		func(s *Snapshot) { s.Coverage.DiscoveryStatus = "" },
		func(s *Snapshot) { s.Scenes = nil },
		func(s *Snapshot) { s.Scenes = make([]Scene, maxScenes+1) },
		func(s *Snapshot) { s.Scenes[0].ID = "01" },
		func(s *Snapshot) { s.Scenes[0].Title = "   " },
		func(s *Snapshot) { s.Scenes[0].SourceStatus = "requested" },
		func(s *Snapshot) { s.Scenes = append(s.Scenes, s.Scenes[0]) },
	} {
		s := credits()
		invalid(&s)
		if err := store.Publish(context.Background(), s); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected invalid input, got %v", err)
		}
	}
	files, err := os.ReadDir(filepath.Dir(store.DatabasePath))
	if err != nil || len(files) != 1 {
		t.Fatalf("invalid publication touched storage: %v, %v", files, err)
	}
	var item Scene
	if err := json.Unmarshal([]byte(`{"id":"2","title":"Scene","source_status":"provider"}`), &item); err == nil {
		t.Fatal("missing ownership flag was treated as false")
	}
	if err := json.Unmarshal([]byte(`{"id":"2","title":"Scene","source_status":"provider","in_library":false}`), &item); err != nil || item.ID != "2" || item.InLibrary {
		t.Fatalf("valid explicit false membership: %+v, %v", item, err)
	}
}

func movieCredits() MovieSnapshot {
	year := 2022
	return MovieSnapshot{
		Scope: strings.Repeat("1", 64), Revision: strings.Repeat("a", 64),
		Coverage: Coverage{DiscoveryStatus: "ready", Movies: MovieCount{Count: Count{Total: 2, InLibrary: 1}, TotalVerified: true}},
		Movies: []Movie{
			{MovieID: "movie:" + strings.Repeat("2", 64), Title: "Missing feature", SourceStatus: "missing"},
			{MovieID: "movie:" + strings.Repeat("3", 64), Title: "Owned feature", Year: &year, SourceStatus: "provider", SourceLabel: "IPTV", InLibrary: true},
		},
	}
}

func TestInvalidMovieMembershipPreservesPublishedSnapshot(t *testing.T) {
	ctx, store := context.Background(), testStore(t)
	prior := movieCredits()
	prior.Coverage.Movies.TotalVerified = false
	if err := store.PublishMovies(ctx, prior); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*MovieSnapshot){
		"missing owned":     func(s *MovieSnapshot) { s.Movies[0].InLibrary = true; s.Coverage.Movies.InLibrary++ },
		"local unowned":     func(s *MovieSnapshot) { s.Movies[0].SourceStatus = "local" },
		"provider unowned":  func(s *MovieSnapshot) { s.Movies[0].SourceStatus = "provider" },
		"duplicate unowned": func(s *MovieSnapshot) { s.Movies[0].SourceStatus = "duplicate" },
		"unknown unowned":   func(s *MovieSnapshot) { s.Movies[0].SourceStatus = "unknown" },
		"unknown owned":     func(s *MovieSnapshot) { s.Movies[1].SourceStatus = "unknown" },
		"wrong total":       func(s *MovieSnapshot) { s.Coverage.Movies.Total++ },
		"wrong owned count": func(s *MovieSnapshot) { s.Coverage.Movies.InLibrary-- },
	} {
		t.Run(name, func(t *testing.T) {
			next := movieCredits()
			next.ExpectedRevision, next.Revision = prior.Revision, strings.Repeat("b", 64)
			change(&next)
			if err := store.PublishMovies(ctx, next); !errors.Is(err, ErrInvalid) {
				t.Fatalf("inconsistent replacement: %v", err)
			}
			page, err := store.ReadMovies(ctx, prior.Scope, true, 24, 0)
			if err != nil || page.Revision != prior.Revision || page.Coverage != prior.Coverage || !reflect.DeepEqual(page.Movies, prior.Movies) {
				t.Fatalf("previous movie snapshot changed: %+v, %v", page, err)
			}
		})
	}
}

func TestMoviePublicationCoexistsWithV1ScenesAndPreservesMovieIDs(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	scenes := credits()
	writeOK(t, store, scenes)
	films := movieCredits() // Deliberately identical scope and revision to the older scene publication.
	if _, err := store.ReadMovies(ctx, films.Scope, true, 24, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing movie snapshot on scene-only library: %v", err)
	}
	if err := store.PublishMovies(ctx, films); err != nil {
		t.Fatal(err)
	}
	page, err := store.ReadMovies(ctx, films.Scope, true, 1, 0)
	if err != nil || page.Total != 2 || !page.HasMore || !reflect.DeepEqual(page.Movies, films.Movies[:1]) || page.Coverage != films.Coverage {
		t.Fatalf("first movie page: %+v, %v", page, err)
	}
	page, err = store.ReadMovies(ctx, films.Scope, false, 1, 0)
	if err != nil || page.Total != 1 || page.HasMore || !reflect.DeepEqual(page.Movies, films.Movies[1:]) {
		t.Fatalf("library movie page: %+v, %v", page, err)
	}
	next := movieCredits()
	next.ExpectedRevision, next.Revision = films.Revision, strings.Repeat("b", 64)
	next.Movies[0].SourceStatus, next.Movies[0].InLibrary = "local", true
	next.Coverage.Movies.InLibrary++
	if err := store.PublishMovies(ctx, next); err != nil {
		t.Fatal(err)
	}
	if err := store.PublishMovies(ctx, next); err != nil {
		t.Fatalf("retried movie receipt: %v", err)
	}
	if err := store.PublishMovies(ctx, films); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale movie write: %v", err)
	}
	changed := next
	changed.Movies = slices.Clone(next.Movies)
	changed.Movies[0].Title = "Unacknowledged title"
	if err := store.PublishMovies(ctx, changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("same-revision content conflict: %v", err)
	}
	page, err = store.ReadMovies(ctx, films.Scope, false, 24, 0)
	if err != nil || page.Total != 2 || page.Revision != next.Revision || !reflect.DeepEqual(page.Movies, next.Movies) {
		t.Fatalf("imported movie was not published exactly once: %+v, %v", page, err)
	}
	writeOK(t, store, scenes)
	if p := readPage(t, store, scenes.Scope, true, 24, 0); !slices.Equal(p.Scenes, scenes.Scenes) {
		t.Fatal("movie publication modified existing scenes")
	}
}

func TestInvalidMovieSnapshotNeverCreatesSidecar(t *testing.T) {
	store := testStore(t)
	badYear := 2201
	for _, invalid := range []func(*MovieSnapshot){
		func(s *MovieSnapshot) { s.Movies[0].MovieID = "42" },
		func(s *MovieSnapshot) { s.Movies[0].MovieID = "movie:" + strings.Repeat("A", 64) },
		func(s *MovieSnapshot) { s.Movies[0].MovieID = strings.Repeat("1", 64) },
		func(s *MovieSnapshot) { s.Movies[1].MovieID = s.Movies[0].MovieID },
		func(s *MovieSnapshot) { s.Movies[0].Year = &badYear },
		func(s *MovieSnapshot) { s.Movies = nil },
	} {
		s := movieCredits()
		invalid(&s)
		if err := store.PublishMovies(context.Background(), s); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid movie snapshot was accepted: %v", err)
		}
	}
	var m Movie
	if err := json.Unmarshal([]byte(`{"movie_id":"movie:invalid","title":"Movie"}`), &m); err == nil {
		t.Fatal("missing movie membership flag was accepted")
	}
	if files, err := os.ReadDir(filepath.Dir(store.DatabasePath)); err != nil || len(files) != 1 {
		t.Fatalf("invalid movie wrote a sidecar: %v, %v", files, err)
	}
}
