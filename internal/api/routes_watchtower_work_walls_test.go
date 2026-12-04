package api

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stashapp/stash/pkg/watchtowercredits"
)

func TestWatchtowerWorkWallRoutes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stash.sqlite")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	call := func(page bool, method, uri, key, body string, want int) []byte {
		t.Helper()
		h := watchtowerWorkWallHandler("scenes", page, func() string { return "test-key" }, func() string { return path })
		r := httptest.NewRequest(method, uri, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if key != "" {
			r.Header.Set("ApiKey", key)
		}
		w := httptest.NewRecorder()
		h(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || (w.Header().Get("X-WatchTower-Work-Walls") == "1") != (key == "test-key") {
			t.Fatalf("expected %d, got %d (%s)", want, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	endpoint := workWallsEndpoint + "scenes"
	call(false, "HEAD", endpoint+"?apikey=test-key", "", "", 401)
	call(false, "HEAD", endpoint, "test-key", "", 204)
	call(false, "GET", endpoint, "test-key", "", 405)
	call(true, "GET", endpoint+"/page", "test-key", "", 405)
	call(true, "POST", endpoint+"/page", "test-key", `{"owner":"unauthorized"}`, 422)
	scope, rev := strings.Repeat("a", 64), strings.Repeat("c", 64)
	query := `{"scope":"` + scope + `","page":1,"per_page":1`
	call(true, "POST", endpoint+"/page", "test-key", query+"}", 404)
	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 1 {
		t.Fatal("read or capability created a file")
	}
	prefix := `{"scope":"` + scope + `","revision":"` + rev + `"`
	var receipt watchtowercredits.UploadReceipt
	result := call(false, "POST", endpoint, "test-key", prefix+`,"total":1}`, 200)
	if err := json.Unmarshal(result, &receipt); err != nil {
		t.Fatal(err)
	}
	prefix += `,"upload_id":"` + receipt.UploadID + `"`
	call(false, "PUT", endpoint, "test-key", prefix+`,"offset":0,"works":[{"id":"1","title":"Fixture","source_status":"missing","source_label":"Missing","unbounded_url":"value"}]}`, 422)
	call(false, "PUT", endpoint, "test-key", prefix+`,"offset":0,"works":[{"id":"1","title":"Fixture","source_status":"missing","source_label":"Missing"}]}`, 200)
	call(false, "PATCH", endpoint, "test-key", prefix+"}", 200)
	var page watchtowercredits.WorkWallPage
	result = call(true, "POST", endpoint+"/page", "test-key", query+`,"sort":"title","direction":"ASC","q":"fiX","criteria":{},"context":{"filters":{"availability":"missing"},"networks":false}}`, 200)
	if err := json.Unmarshal(result, &page); err != nil || page.Revision != rev || page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != "1" {
		t.Fatalf("bad page: %+v (%v)", page, err)
	}
	call(true, "POST", endpoint+"/page", "test-key", query+`,"criteria":{"double":1}}`, 422)
	call(true, "POST", endpoint+"/page", "test-key", query+`,"revision":"`+scope+`"}`, 409)
}
