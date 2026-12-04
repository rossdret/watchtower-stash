package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWatchtowerEditorialHTTPAndMutationIntent(t *testing.T) {
	h := watchtowerEditorialLock(func() string { return "editor-test-key" }, nil)
	for _, tc := range []struct {
		method, key string
		status      int
	}{
		{"HEAD", "wrong", http.StatusUnauthorized}, {"HEAD", "editor-test-key", http.StatusNoContent},
		{"GET", "editor-test-key", http.StatusMethodNotAllowed}, {"POST", "editor-test-key", http.StatusServiceUnavailable},
		{"DELETE", "wrong", http.StatusUnauthorized}, {"DELETE", "editor-test-key", http.StatusServiceUnavailable},
	} {
		r := httptest.NewRequest(tc.method, "/watchtower/editorial-lock", nil)
		r.Header.Set("ApiKey", tc.key)
		w := httptest.NewRecorder()
		h(w, r)
		if w.Code != tc.status || (w.Header().Get("X-WatchTower-Editorial-Lock") == "1") != (tc.status != http.StatusUnauthorized) {
			t.Fatalf("unexpected capability response: %d", w.Code)
		}
	}
	for field, want := range map[string]string{
		"sceneUpdate": "scene", "groupCreate": "group", "movieUpdate": "group", "performerUpdate": "performer", "studioUpdate": "studio",
		"sceneMarkerCreate": "scene", "sceneGenerateScreenshot": "scene", "bulkSceneUpdate": "scene",
		"metadataScan": "", "metadataImport": "", "metadataIdentify": "", "metadataGenerate": "", "runPluginTask": "", "sceneSaveActivity": "",
	} {
		if got := editorialMutation(field); got != want {
			t.Errorf("%s: got scope %q, want %q", field, got, want)
		}
	}
}
