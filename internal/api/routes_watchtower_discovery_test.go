package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stashapp/stash/pkg/watchtowercredits"
)

func TestWatchtowerDiscoveryDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "library.sqlite")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	handler := watchtowerDiscoveryHandler(func() string { return "test-key" }, func() string { return path })
	call := func(method, payload, key string, want int) watchtowercredits.UploadReceipt {
		t.Helper()
		req := httptest.NewRequest(method, watchtowerDiscoveryEndpoint, strings.NewReader(payload))
		if key != "" {
			req.Header.Set("ApiKey", key)
		}
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != want || out.Header().Get("Cache-Control") != "no-store" ||
			(out.Header().Get("X-WatchTower-Discovery-Performers") == "1") != (key == "test-key") {
			t.Fatalf("%s returned %d, expected %d", method, out.Code, want)
		}
		var result watchtowercredits.UploadReceipt
		if want == http.StatusOK {
			if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	call("HEAD", "", "", 401)
	call("POST", "{}", "different-key", 401)
	call("HEAD", "", "test-key", 204)
	call("GET", "", "test-key", 405)
	call("POST", "{}", "test-key", 422)
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(files) != 1 {
		t.Fatal("capability and invalid requests changed the database directory")
	}
	scope, revision := strings.Repeat("a", 64), strings.Repeat("b", 64)
	prefix := `{"scope":"` + scope + `","revision":"` + revision + `"`
	start := call("POST", prefix+`,"total":1}`, "test-key", 200)
	if start.NextOffset != 0 || start.Complete || start.UploadID == "" {
		t.Fatal("invalid begin receipt")
	}
	prefix += `,"upload_id":"` + start.UploadID + `"`
	call("PATCH", prefix+"}", "test-key", 409)
	added := call("PUT", prefix+`,"offset":0,"performers":[{"source":"theporndb","foreign_id":"42","name":"Fixture","aliases":[]}]}`, "test-key", 200)
	if added.NextOffset != 1 || added.Complete {
		t.Fatal("invalid page receipt")
	}
	final := call("PATCH", prefix+"}", "test-key", 200)
	if !final.Complete || final.Revision != revision || final.NextOffset != 1 {
		t.Fatal("invalid commit receipt")
	}
}

func TestWatchtowerDiscoveryGraphQLScope(t *testing.T) {
	scope := strings.Repeat("c", 64)
	type marker struct{}
	for _, test := range []struct {
		scope, key string
		status     int
		project    bool
	}{
		{"", "", 200, false}, {scope, "", 401, false}, {scope, "wrong", 401, false},
		{"typo", "test-key", 400, false}, {scope, "test-key", 200, true},
	} {
		opened, cleaned := false, false
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if (r.Context().Value(marker{}) == scope) != test.project {
				t.Fatal("incorrect GraphQL context")
			}
		})
		handler := watchtowerDiscoveryGraphQL(next, func() string { return "test-key" },
			func(ctx context.Context, wanted string) (context.Context, func(), error) {
				opened = true
				return context.WithValue(ctx, marker{}, wanted), func() { cleaned = true }, nil
			})
		r := httptest.NewRequest("POST", "/graphql", nil)
		if test.scope != "" {
			r.Header.Set(discoveryScopeHeader, test.scope)
		}
		if test.key != "" {
			r.Header.Set("ApiKey", test.key)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, r)
		if out.Code != test.status || opened != test.project || cleaned != opened {
			t.Fatalf("expected %d and projected=%v; got %d, opened=%v, cleaned=%v", test.status, test.project, out.Code, opened, cleaned)
		}
	}
}
