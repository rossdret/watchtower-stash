package watchtowercredits

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func sceneUpload(snapshot Snapshot) UploadSpec {
	return UploadSpec{snapshot.Scope, snapshot.Revision, snapshot.ExpectedRevision, snapshot.Coverage, len(snapshot.Scenes)}
}

func begin(t *testing.T, store Store, kind string, spec UploadSpec) UploadRef {
	t.Helper()
	receipt, err := store.BeginUpload(context.Background(), kind, spec)
	if err != nil || receipt.Complete || receipt.NextOffset != 0 || !keyPattern.MatchString(receipt.UploadID) || receipt.Revision != spec.Revision {
		t.Fatalf("begin %s: %+v, %v", kind, receipt, err)
	}
	return UploadRef{spec.Scope, spec.Revision, receipt.UploadID}
}

func checkReceipt(t *testing.T, receipt *UploadReceipt, err error, ref UploadRef, offset int, complete bool) {
	t.Helper()
	if err != nil || receipt == nil || *receipt != (UploadReceipt{ref.Revision, ref.UploadID, offset, complete}) {
		t.Fatalf("expected offset %d (complete %t), got %+v, %v", offset, complete, receipt, err)
	}
}

func TestChunkResumeReplayAndPromotion(t *testing.T) {
	ctx, store := context.Background(), testStore(t)
	old := credits()
	writeOK(t, store, old)
	next := credits()
	next.ExpectedRevision, next.Revision = old.Revision, strings.Repeat("b", 64)
	next.Scenes[0].Title = "New snapshot"
	spec := sceneUpload(next)
	ref := begin(t, store, "scenes", spec)
	if _, err := store.CommitUpload(ctx, "scenes", ref); !errors.Is(err, ErrConflict) {
		t.Fatalf("published an incomplete upload: %v", err)
	}
	receipt, err := store.AppendScenes(ctx, ChunkSpec{ref, 0}, next.Scenes[:2])
	checkReceipt(t, receipt, err, ref, 2, false)
	fresh := Store{DatabasePath: store.DatabasePath}
	receipt, err = fresh.BeginUpload(ctx, "scenes", spec)
	checkReceipt(t, receipt, err, ref, 2, false)
	receipt, err = fresh.AppendScenes(ctx, ChunkSpec{ref, 0}, next.Scenes[:2])
	checkReceipt(t, receipt, err, ref, 2, false)
	if page := readPage(t, fresh, next.Scope, true, 100, 0); page.Revision != old.Revision || !reflect.DeepEqual(page.Scenes, old.Scenes) {
		t.Fatalf("unfinished credits leaked to readers: %+v", page)
	}
	receipt, err = fresh.AppendScenes(ctx, ChunkSpec{ref, 2}, next.Scenes[2:])
	checkReceipt(t, receipt, err, ref, 3, false)
	if page := readPage(t, fresh, next.Scope, true, 100, 0); page.Revision != old.Revision {
		t.Fatalf("fully staged credits published before final confirmation: %+v", page)
	}
	receipt, err = fresh.CommitUpload(ctx, "scenes", ref)
	checkReceipt(t, receipt, err, ref, 3, true)
	// Lost final response; a fresh worker may repeat begin, append, or commit.
	receipt, err = store.BeginUpload(ctx, "scenes", spec)
	checkReceipt(t, receipt, err, ref, 3, true)
	receipt, err = store.CommitUpload(ctx, "scenes", ref)
	checkReceipt(t, receipt, err, ref, 3, true)
	receipt, err = store.AppendScenes(ctx, ChunkSpec{ref, 0}, next.Scenes[:2])
	checkReceipt(t, receipt, err, ref, 3, true)
	if page := readPage(t, fresh, next.Scope, true, 100, 0); page.Revision != next.Revision || !reflect.DeepEqual(page.Scenes, next.Scenes) {
		t.Fatalf("published rows differ: %+v", page)
	}
	writeOK(t, store, next) // identical digest for a v1 whole-snapshot retry
	next.Scenes[1].Title = "Conflicting retry"
	if _, err := store.AppendScenes(ctx, ChunkSpec{ref, 0}, next.Scenes[:2]); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted different rows after commit: %v", err)
	}
	if err := store.Publish(ctx, next); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted conflicting legacy retry: %v", err)
	}
}

func TestChunkRejectsGapsDuplicatesAndWrongCoverageAtomically(t *testing.T) {
	ctx, store := context.Background(), testStore(t)
	snapshot := credits()
	spec := sceneUpload(snapshot)
	ref := begin(t, store, "scenes", spec)
	receipt, err := store.AppendScenes(ctx, ChunkSpec{ref, 0}, snapshot.Scenes[:1])
	checkReceipt(t, receipt, err, ref, 1, false)
	for _, change := range []func(*UploadSpec){
		func(u *UploadSpec) { u.ExpectedRevision = strings.Repeat("f", 64) },
		func(u *UploadSpec) { u.Total++; u.Coverage.Scenes.Total++ },
		func(u *UploadSpec) { u.Coverage.DiscoveryStatus = "preparing" },
	} {
		changed := spec
		change(&changed)
		if _, err := store.BeginUpload(ctx, "scenes", changed); !errors.Is(err, ErrConflict) {
			t.Fatalf("accepted conflicting metadata: %v", err)
		}
	}
	other := snapshot.Scenes[0]
	other.Title = "Changed"
	badOwnership := snapshot.Scenes[1]
	badOwnership.InLibrary = true
	unowned := snapshot.Scenes[1]
	unowned.ID = "21"
	for _, test := range []struct {
		name   string
		offset int
		items  []Scene
		want   error
	}{
		{"gap", 2, snapshot.Scenes[2:], ErrConflict},
		{"changed replay", 0, []Scene{other}, ErrConflict},
		{"partially overlapping replay", 0, snapshot.Scenes[:2], ErrConflict},
		{"cross-chunk duplicate after valid first row", 1, []Scene{snapshot.Scenes[1], snapshot.Scenes[0]}, ErrInvalid},
		{"wrong membership", 1, []Scene{badOwnership}, ErrInvalid},
		{"inexact owned total", 1, []Scene{snapshot.Scenes[1], unowned}, ErrInvalid},
		{"too many rows for total", 1, snapshot.Scenes, ErrInvalid},
		{"empty chunk", 1, nil, ErrInvalid},
		{"too many rows per chunk", 1, make([]Scene, MaxChunkRows+1), ErrInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := store.AppendScenes(ctx, ChunkSpec{ref, test.offset}, test.items); !errors.Is(err, test.want) {
				t.Fatalf("want %v, got %v", test.want, err)
			}
			receipt, err := store.BeginUpload(ctx, "scenes", spec)
			checkReceipt(t, receipt, err, ref, 1, false)
		})
	}
	if _, err := store.Read(ctx, snapshot.Scope, true, 1, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("incomplete first upload became readable: %v", err)
	}
	receipt, err = store.AppendScenes(ctx, ChunkSpec{ref, 1}, snapshot.Scenes[1:])
	checkReceipt(t, receipt, err, ref, 3, false)
	receipt, err = store.CommitUpload(ctx, "scenes", ref)
	checkReceipt(t, receipt, err, ref, 3, true)
}

func TestReplacedStageAndRacingLegacyWriterCannotPublishStaleRows(t *testing.T) {
	ctx, store := context.Background(), testStore(t)
	old := credits()
	writeOK(t, store, old)
	spec := sceneUpload(old)
	spec.ExpectedRevision, spec.Revision = old.Revision, strings.Repeat("b", 64)
	b := begin(t, store, "scenes", spec)
	if _, err := store.AppendScenes(ctx, ChunkSpec{b, 0}, old.Scenes); err != nil {
		t.Fatal(err)
	}
	spec.Revision = strings.Repeat("c", 64)
	c := begin(t, store, "scenes", spec)
	if _, err := store.CommitUpload(ctx, "scenes", b); !errors.Is(err, ErrConflict) {
		t.Fatalf("replaced token published: %v", err)
	}
	if _, err := store.AppendScenes(ctx, ChunkSpec{b, 0}, old.Scenes); !errors.Is(err, ErrConflict) {
		t.Fatalf("replaced token appended: %v", err)
	}
	if _, err := store.AppendScenes(ctx, ChunkSpec{c, 0}, old.Scenes); err != nil {
		t.Fatal(err)
	}
	legacy := old
	legacy.ExpectedRevision, legacy.Revision = old.Revision, strings.Repeat("d", 64)
	legacy.Scenes[0].Title = "Legacy writer"
	writeOK(t, store, legacy)
	if _, err := store.CommitUpload(ctx, "scenes", c); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale stage overwrote subsequent v1 write: %v", err)
	}
	if _, err := store.AppendScenes(ctx, ChunkSpec{c, 0}, old.Scenes); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale stage acknowledged: %v", err)
	}
	if page := readPage(t, store, old.Scope, true, 1, 0); page.Revision != legacy.Revision || page.Scenes[0].Title != "Legacy writer" {
		t.Fatalf("lost racing v1 publication: %+v", page)
	}
}

func TestChunkMovieIsolationAndEmptyReplacement(t *testing.T) {
	ctx, store := context.Background(), testStore(t)
	scenes, movies := credits(), movieCredits()
	sceneRef := begin(t, store, "scenes", sceneUpload(scenes))
	spec := UploadSpec{Scope: movies.Scope, Revision: movies.Revision, Coverage: movies.Coverage, Total: len(movies.Movies)}
	ref := begin(t, store, "movies", spec)
	if _, err := store.AppendMovies(ctx, ChunkSpec{sceneRef, 0}, movies.Movies); !errors.Is(err, ErrConflict) {
		t.Fatalf("scene token accepted on movie upload: %v", err)
	}
	receipt, err := store.AppendMovies(ctx, ChunkSpec{ref, 0}, movies.Movies)
	checkReceipt(t, receipt, err, ref, 2, false)
	receipt, err = store.CommitUpload(ctx, "movies", ref)
	checkReceipt(t, receipt, err, ref, 2, true)
	if err := store.PublishMovies(ctx, movies); err != nil {
		t.Fatalf("v1 movie digest mismatch: %v", err)
	}
	page, err := store.ReadMovies(ctx, movies.Scope, true, 10, 0)
	if err != nil || !reflect.DeepEqual(page.Movies, movies.Movies) {
		t.Fatalf("published movie order or metadata differs: %+v, %v", page, err)
	}
	spec.ExpectedRevision, spec.Revision = spec.Revision, strings.Repeat("c", 64)
	spec.Total, spec.Coverage.Movies.Count = 0, Count{}
	empty := begin(t, store, "movies", spec)
	receipt, err = store.CommitUpload(ctx, "movies", ref) // retry the current completed token during the next upload
	checkReceipt(t, receipt, err, ref, 2, true)
	receipt, err = store.CommitUpload(ctx, "movies", empty)
	checkReceipt(t, receipt, err, empty, 0, true)
	page, err = store.ReadMovies(ctx, movies.Scope, true, 10, 0)
	if err != nil || page.Total != 0 || page.Revision != empty.Revision || len(page.Movies) != 0 {
		t.Fatalf("empty movie publication failed: %+v, %v", page, err)
	}
	receipt, err = store.BeginUpload(ctx, "scenes", sceneUpload(scenes))
	checkReceipt(t, receipt, err, sceneRef, 0, false)
}

func TestLargeUploadFinalPageAndOwnedOrder(t *testing.T) {
	ctx, store := context.Background(), testStore(t)
	snapshot := credits()
	spec := sceneUpload(snapshot)
	spec.Total = maxScenes + 1
	spec.Coverage.Scenes = Count{Total: spec.Total, InLibrary: (spec.Total + 1) / 2}
	ref := begin(t, store, "scenes", spec)
	title, label := strings.Repeat("🎬", 300), strings.Repeat("🎞", 120)
	if (len(title)+len(label))*spec.Total <= 32<<20 {
		t.Fatal("expected more than 32 MiB of credit text")
	}
	for offset := 0; offset < spec.Total; {
		items := make([]Scene, min(MaxChunkRows, spec.Total-offset))
		for i := range items {
			n := offset + i
			items[i] = Scene{ID: strconv.Itoa(n + 1), Title: title, SourceLabel: label, SourceStatus: "missing"}
			if n%2 == 0 {
				items[i].InLibrary, items[i].SourceStatus = true, "provider"
			}
		}
		receipt, err := store.AppendScenes(ctx, ChunkSpec{ref, offset}, items)
		offset += len(items)
		checkReceipt(t, receipt, err, ref, offset, false)
	}
	start := time.Now()
	receipt, err := store.CommitUpload(ctx, "scenes", ref)
	checkReceipt(t, receipt, err, ref, spec.Total, true)
	t.Logf("activated %d rows with %d bytes of title/label text in %s", spec.Total, (len(title)+len(label))*spec.Total, time.Since(start))
	for _, test := range []struct {
		missing       bool
		offset, total int
	}{
		{true, spec.Total - 1, spec.Total},
		{false, spec.Coverage.Scenes.InLibrary - 1, spec.Coverage.Scenes.InLibrary},
	} {
		page := readPage(t, store, spec.Scope, test.missing, 200, test.offset)
		if page.Total != test.total || page.HasMore || len(page.Scenes) != 1 || page.Scenes[0].ID != strconv.Itoa(spec.Total) {
			t.Fatalf("wrong final page at %d: %+v", test.offset, page)
		}
	}
	if page := readPage(t, store, spec.Scope, true, 200, 2147483646); len(page.Scenes) != 0 || page.HasMore {
		t.Fatalf("high offset page: %+v", page)
	}
	// Replacing a large visible generation and replacing a partial one both
	// queue their rows for reclamation by subsequent bounded writes.
	spec.ExpectedRevision, spec.Revision = spec.Revision, strings.Repeat("e", 64)
	spec.Total, spec.Coverage.Scenes = 0, Count{}
	empty := begin(t, store, "scenes", spec)
	start = time.Now()
	receipt, err = store.CommitUpload(ctx, "scenes", empty)
	checkReceipt(t, receipt, err, empty, 0, true)
	t.Logf("replaced large generation with empty snapshot in %s", time.Since(start))
	db, err := store.open(false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var remaining int
	err = db.QueryRow("SELECT count(*) FROM scenes WHERE scope=?", stageScope(ref.UploadID)).Scan(&remaining)
	if err != nil || remaining != maxScenes+1-2*MaxChunkRows {
		t.Fatalf("unbounded cleanup: %d rows remain, %v", remaining, err)
	}
}

func TestConcurrentRetriesShareStageAndOnlyOnePayloadWins(t *testing.T) {
	ctx, store := context.Background(), testStore(t)
	snapshot := credits()
	spec := sceneUpload(snapshot)
	type result struct {
		receipt *UploadReceipt
		err     error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			receipt, err := store.BeginUpload(ctx, "scenes", spec)
			results <- result{receipt, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || *first.receipt != *second.receipt {
		t.Fatalf("competing begins returned different stages: %+v, %+v", first, second)
	}
	ref := UploadRef{spec.Scope, spec.Revision, first.receipt.UploadID}
	for _, title := range []string{"First writer", "Second writer"} {
		go func() {
			item := snapshot.Scenes[0]
			item.Title = title
			receipt, err := store.AppendScenes(ctx, ChunkSpec{ref, 0}, []Scene{item})
			results <- result{receipt, err}
		}()
	}
	winners, conflicts := 0, 0
	for range 2 {
		got := <-results
		switch {
		case got.err == nil && got.receipt.NextOffset == 1:
			winners++
		case errors.Is(got.err, ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected append result: %+v", got)
		}
	}
	if winners != 1 || conflicts != 1 {
		t.Fatalf("accepted %d and conflicted %d", winners, conflicts)
	}
}

func TestOpenReaderAcrossCommitAndReadAfterLastWriterCloses(t *testing.T) {
	ctx, store := context.Background(), testStore(t)
	old := credits()
	writeOK(t, store, old)
	spec := sceneUpload(old)
	spec.ExpectedRevision, spec.Revision = old.Revision, strings.Repeat("e", 64)
	ref := begin(t, store, "scenes", spec)
	if _, err := store.AppendScenes(ctx, ChunkSpec{ref, 0}, old.Scenes); err != nil {
		t.Fatal(err)
	}
	db, err := store.open(false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestTransaction(t, tx)
	// Establish an actual read snapshot before flipping the active generation.
	if physical, err := publicationScope(ctx, tx, old.Scope); err != nil || physical != old.Scope {
		t.Fatalf("unexpected ordinary v1 publication: %s, %v", physical, err)
	}
	deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	type commitResult struct {
		receipt *UploadReceipt
		err     error
	}
	result := make(chan commitResult, 1)
	go func() {
		receipt, err := store.CommitUpload(deadline, "scenes", ref)
		result <- commitResult{receipt, err}
	}()
	// A rollback journal proves the other connection entered its write
	// transaction. This reader holds the previous generation until it closes.
	journal := store.DatabasePath + ".watchtower-credits.sqlite-journal"
	for {
		if _, err := os.Stat(journal); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-deadline.Done():
			t.Fatal("commit failed to start")
		case got := <-result:
			t.Fatalf("finished commit with an open reader: %+v", got)
		case <-time.After(time.Millisecond):
		}
	}
	if physical, err := publicationScope(ctx, tx, old.Scope); err != nil || physical != old.Scope {
		t.Fatalf("reader switched generation in the middle of a read: %s, %v", physical, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got := <-result
	checkReceipt(t, got.receipt, got.err, ref, len(old.Scenes), true)
	if page := readPage(t, store, old.Scope, true, 5, 0); page.Revision != ref.Revision {
		t.Fatal("fresh reader missed publication")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Native v1 readers still see matching v1 headers and rows. The canonical
	// snapshot was never relabeled with the chunked generation's revision.
	db, err = store.open(false)
	if err != nil {
		t.Fatal(err)
	}
	var rev string
	var count, advertised int
	err = db.QueryRow(`SELECT p.revision,p.total,(SELECT count(*) FROM scenes s WHERE s.scope=p.scope)
		FROM publications p WHERE p.scope=?`, old.Scope).Scan(&rev, &advertised, &count)
	if err != nil || rev != old.Revision || count != advertised || count != len(old.Scenes) {
		t.Fatalf("v1 downgrade snapshot: %s/%d/%d, %v", rev, advertised, count, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	copyStore := testStore(t)
	const suffix = ".watchtower-credits.sqlite"
	data, err := os.ReadFile(store.DatabasePath + suffix)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(copyStore.DatabasePath+suffix, data, 0600); err != nil {
		t.Fatal(err)
	}
	files := func() map[string]int64 {
		found := make(map[string]int64)
		entries, err := os.ReadDir(filepath.Dir(copyStore.DatabasePath))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				t.Fatal(err)
			}
			found[entry.Name()] = info.Size()
		}
		return found
	}
	before := files()
	if page := readPage(t, copyStore, old.Scope, true, 1, 0); page.Revision != spec.Revision {
		t.Fatal("read-only reopen of standalone backup missed active generation")
	}
	if after := files(); len(before) != 2 || !reflect.DeepEqual(after, before) {
		t.Fatalf("read changed files: %+v => %+v", before, after)
	}
}

func TestLegacyChangesInvalidateTokensEvenIfRevisionReturns(t *testing.T) {
	ctx, store := context.Background(), testStore(t)
	snapshot := credits()
	spec := sceneUpload(snapshot)
	a := begin(t, store, "scenes", spec)
	if _, err := store.AppendScenes(ctx, ChunkSpec{a, 0}, snapshot.Scenes); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitUpload(ctx, "scenes", a); err != nil {
		t.Fatal(err)
	}
	spec.ExpectedRevision, spec.Revision = a.Revision, strings.Repeat("b", 64)
	b := begin(t, store, "scenes", spec)
	if _, err := store.AppendScenes(ctx, ChunkSpec{b, 0}, snapshot.Scenes); err != nil {
		t.Fatal(err)
	}
	legacy := credits()
	legacy.ExpectedRevision, legacy.Revision = a.Revision, strings.Repeat("d", 64)
	writeOK(t, store, legacy)
	legacy.ExpectedRevision, legacy.Revision = legacy.Revision, a.Revision
	writeOK(t, store, legacy)
	for _, ref := range []UploadRef{a, b} {
		if _, err := store.CommitUpload(ctx, "scenes", ref); !errors.Is(err, ErrConflict) {
			t.Fatalf("old token resurrected after a v1 replacement cycle: %v", err)
		}
	}
	fresh := begin(t, store, "scenes", spec)
	if fresh.UploadID == b.UploadID {
		t.Fatal("resurrected old staged rows")
	}
}
