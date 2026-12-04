package api

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stashapp/stash/internal/manager/config"
	"github.com/stashapp/stash/pkg/sqlite"
	"github.com/stretchr/testify/require"
)

func TestWatchtowerWorkTypeRoutes(t *testing.T) {
	config.InitializeEmpty()
	db := sqlite.NewDatabase()
	require.NoError(t, db.Open(filepath.Join(t.TempDir(), "stash.sqlite")))
	t.Cleanup(func() { _ = db.Close() })
	call := func(inventory bool, method, path, token, body string, status int) sqlite.WorkTypeInput {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("ApiKey", token)
		}
		w := httptest.NewRecorder()
		watchtowerWorkTypeHandler(func() string { return "test" }, db, inventory)(w, req)
		require.Equal(t, status, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		require.Equal(t, token == "test", w.Header().Get("X-WatchTower-Work-Type") == "1")
		var reply sqlite.WorkTypeInput
		if !inventory && status == 200 {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
		}
		return reply
	}
	const path = "/watchtower/work-type"
	call(false, "HEAD", path+"?apikey=test", "", "", 401)
	call(false, "HEAD", path, "test", "", 204)
	call(true, "GET", path+"/inventory", "test", "", 405)
	call(true, "POST", path+"/inventory", "test", `{"limit":501}`, 422)
	call(false, "POST", path, "test", `{"source":"stash","source_id":"600"}`, 404)
	call(false, "POST", path, "test", `{"source":"other","source_id":"x"}`, 422)
	call(false, "PUT", path, "test", `{"source":"iptv","source_id":"channel","authority":"manual","work_type":"scene"}`, 422)
	in := `{"source":"iptv","source_id":"channel","authority":"manual","work_type":"scene","revision":"0"}`
	saved := call(false, "PUT", path, "test", in, 200)
	require.NotEmpty(t, saved.Revision)
	call(false, "PUT", path, "test", in, 409)
	require.Equal(t, saved, call(false, "POST", path, "test", `{"source":"iptv","source_id":"channel"}`, 200))
}
