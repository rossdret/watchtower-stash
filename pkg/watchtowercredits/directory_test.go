package watchtowercredits

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestDirectoryStagesAreScopedResumableAndAtomic(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	scope := strings.Repeat("d", 64)
	start := func(rev string, total int) UploadRef {
		t.Helper()
		r, err := s.BeginDirectory(ctx, DirectorySpec{Scope: scope, Revision: rev, Total: total})
		if err != nil || r.Complete || r.NextOffset != 0 {
			t.Fatalf("begin: %+v %v", r, err)
		}
		return UploadRef{Scope: scope, Revision: rev, UploadID: r.UploadID}
	}
	old := start(strings.Repeat("1", 64), 0)
	if _, err := s.CommitDirectory(ctx, old); err != nil {
		t.Fatal(err)
	}
	ref := start(strings.Repeat("2", 64), 2)
	part := DirectoryChunk{UploadRef: ref, Performers: []DiscoveryPerformer{{Source: "theporndb", ForeignID: "11", Name: "Twin"}}}
	for i := 0; i < 2; i++ {
		r, err := s.AppendDirectory(ctx, part)
		if err != nil || r.NextOffset != 1 {
			t.Fatalf("retry: %+v %v", r, err)
		}
	}
	restart := Store{DatabasePath: s.DatabasePath}
	resumed, err := restart.BeginDirectory(ctx, DirectorySpec{Scope: scope, Revision: ref.Revision, Total: 2})
	if err != nil || resumed.UploadID != ref.UploadID || resumed.NextOffset != 1 {
		t.Fatalf("resume: %+v %v", resumed, err)
	}
	if _, err := s.CommitDirectory(ctx, ref); !errors.Is(err, ErrConflict) {
		t.Fatalf("partial commit: %v", err)
	}
	part.Offset = 1
	if _, err := s.AppendDirectory(ctx, part); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate identity: %v", err)
	}
	part.Performers[0].ForeignID = "12"
	if _, err := s.AppendDirectory(ctx, part); err != nil {
		t.Fatal(err)
	}
	part.UploadRef.Scope = strings.Repeat("a", 64)
	if _, err := s.CommitDirectory(ctx, part.UploadRef); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong scope: %v", err)
	}
	if r, err := s.CommitDirectory(ctx, ref); err != nil || !r.Complete || r.NextOffset != 2 {
		t.Fatalf("commit: %+v %v", r, err)
	}
	if _, err := s.CommitDirectory(ctx, old); !errors.Is(err, ErrConflict) {
		t.Fatalf("retired: %v", err)
	}
	db, err := s.open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const priorTime = "2001-01-01T00:00:00Z"
	if _, err = db.Exec("UPDATE directory_members SET changed_at=? WHERE token=?", priorTime, ref.UploadID); err != nil {
		t.Fatal(err)
	}
	update := start(strings.Repeat("3", 64), 2)
	batch := []DiscoveryPerformer{{Source: "theporndb", ForeignID: "11", Name: "New name"}, {Source: "theporndb", ForeignID: "12", Name: "Twin"}}
	if _, err = s.AppendDirectory(ctx, DirectoryChunk{UploadRef: update, Performers: batch}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitDirectory(ctx, update); err != nil {
		t.Fatal(err)
	}
	var unchanged, changed bool
	if err = db.QueryRow(`SELECT sum(name='Twin' AND changed_at=?),sum(name='New name' AND changed_at<>?)
		FROM directory_members WHERE token=?`, priorTime, priorTime, update.UploadID).Scan(&unchanged, &changed); err != nil || !unchanged || !changed {
		t.Fatalf("incorrect updated_at: %v %v %v", unchanged, changed, err)
	}
}

func TestNativeDiscoveryClaim(t *testing.T) {
	for _, test := range []struct{ endpoint, raw, want string }{
		{"https://theporndb.net/graphql", "Case-Sensitive", "theporndb:Case-Sensitive"},
		{"", "https://theporndb.net/performers/Case-Sensitive", ""},
		{"", "https://theporndb.net/performers/12?ignored=true", ""},
		{"", "https://tracker.test/performers/12", ""},
		{"", "https://stashdb.org/performers/12", ""},
		{"", "https://www.theporndb.net/performers/12/", "theporndb:12"},
	} {
		if got := NativeDiscoveryClaim(test.endpoint, test.raw); got != test.want {
			t.Errorf("claim(%q,%q) = %q, want %q", test.endpoint, test.raw, got, test.want)
		}
	}
}
