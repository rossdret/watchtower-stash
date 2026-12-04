package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stashapp/stash/pkg/session"
	"github.com/stashapp/stash/pkg/watchtowercredits"
)

func TestWatchtowerCreditAccess(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		for _, test := range []struct {
			name       string
			configured string
			keys       []string
			want       int
		}{
			{"no configured key", "", nil, http.StatusUnauthorized},
			{"session and URL key only", "fixture", nil, http.StatusUnauthorized},
			{"incorrect header", "fixture", []string{"other"}, http.StatusUnauthorized},
			{"duplicate header", "fixture", []string{"fixture", "fixture"}, http.StatusUnauthorized},
			{"authorized", "fixture", []string{"fixture"}, http.StatusNoContent},
		} {
			t.Run(method+"/"+test.name, func(t *testing.T) {
				req := httptest.NewRequest(method, watchtowerCreditsEndpoint, nil)
				req.AddCookie(&http.Cookie{Name: "session", Value: "fixture-session"})
				if test.keys == nil {
					req.URL.RawQuery = "apikey=fixture"
				}
				for _, key := range test.keys {
					req.Header.Add(session.ApiKeyHeader, key)
				}
				out := httptest.NewRecorder()
				guard := watchtowerCreditsAccess(func() string { return test.configured })
				guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNoContent)
				})).ServeHTTP(out, req)
				if out.Code != test.want || out.Header().Get("Cache-Control") != "no-store" || out.Header().Get("X-WatchTower-Credits") != "1" {
					t.Fatalf("unexpected response: status %d, headers %v", out.Code, out.Header())
				}
				if out.Body.Len() != 0 {
					t.Fatal("authorization response echoed inputs")
				}
			})
		}
	}
}

func TestWatchtowerCreditsPublicationHTTP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "library.sqlite")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	scope := strings.Repeat("a", 64)
	revision := strings.Repeat("b", 64)
	handler := watchtowerCreditsAccess(func() string { return "fixture" })(watchtowerCreditsHandler(func() string { return path }))
	call := func(method, query, body, mediaType string, length int64, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, watchtowerCreditsEndpoint+query, strings.NewReader(body))
		req.Header.Set(session.ApiKeyHeader, "fixture")
		req.Header.Set("Content-Type", mediaType)
		if length > 0 {
			req.ContentLength = length
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != want || out.Header().Get("X-WatchTower-Credits") != "1" {
			t.Fatalf("unexpected response to %s: %d, expected %d", method, out.Code, want)
		}
		return out
	}
	query := "?scope=" + scope + "&include_missing=false&limit=1&offset=0"
	call(http.MethodPost, query, "", "", 0, http.StatusMethodNotAllowed)
	for _, bad := range []string{"?scope=wrong", query + "&limit=2", "?scope=" + scope + "&limit=0", "?scope=" + scope + "&offset=-1", "?scope=" + scope + "&include_missing=1"} {
		call(http.MethodGet, bad, "", "", 0, http.StatusUnprocessableEntity)
	}
	call(http.MethodGet, query, "", "", 0, http.StatusNotFound)
	payload := `{"scope":"` + scope + `","revision":"` + revision + `","coverage":{"discovery_status":"ready","scenes":{"in_library":0,"total":0},"movies":{"in_library":0,"total":0}},"scenes":[]}`
	call(http.MethodPut, "", payload, "text/plain", 0, http.StatusUnsupportedMediaType)
	call(http.MethodPut, "", payload, "application/json", maxCreditsBody+1, http.StatusRequestEntityTooLarge)
	call(http.MethodPut, "", payload+" {}", "application/json", 0, http.StatusUnprocessableEntity)
	call(http.MethodPut, "", strings.Replace(payload, "ready", "invalid", 1), "application/json", 0, http.StatusUnprocessableEntity)
	call(http.MethodPut, "", payload, "application/json; charset=utf-8", 0, http.StatusNoContent)
	call(http.MethodPut, "", payload, "application/json", 0, http.StatusNoContent)
	call(http.MethodPut, "", strings.Replace(payload, revision, strings.Repeat("c", 64), 1), "application/json", 0, http.StatusConflict)
	result := call(http.MethodGet, query, "", "", 0, http.StatusOK)
	var page watchtowercredits.Page
	if err := json.NewDecoder(result.Body).Decode(&page); err != nil || page.Revision != revision || page.Total != 0 || page.Scenes == nil {
		t.Fatal("empty publication missing from page")
	}
}
