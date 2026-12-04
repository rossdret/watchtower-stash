package api

import (
	"net/http"
	"path/filepath"

	"github.com/stashapp/stash/pkg/watchtowercredits"
)

const workWallsEndpoint = "/watchtower/work-walls/"

func watchtowerWorkWallHandler(kind string, page bool, apiKey, databasePath func() string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !watchtowerAPIKeyMatches(r, apiKey()) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-WatchTower-Work-Walls", "1")
		if r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if page && r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !page {
			switch r.Method {
			case http.MethodHead:
				w.WriteHeader(http.StatusNoContent)
				return
			case http.MethodPost, http.MethodPut, http.MethodPatch:
			default:
				w.Header().Set("Allow", "HEAD, POST, PUT, PATCH")
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
		}
		path := databasePath()
		absolute, err := filepath.Abs(path)
		if path == "" || err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		store := watchtowercredits.Store{DatabasePath: absolute}
		var result any
		switch {
		case page:
			var q watchtowercredits.WorkWallQuery
			if !decodeCreditsBody(w, r, &q, 64<<10) {
				return
			}
			result, err = store.WorkWallPage(r.Context(), kind, q)
		case r.Method == http.MethodPost:
			var data struct {
				Scope    string `json:"scope"`
				Revision string `json:"revision"`
				Total    *int   `json:"total"`
			}
			if !decodeCreditsBody(w, r, &data, 4096) {
				return
			}
			if data.Total == nil {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			result, err = store.BeginWorkWall(r.Context(), kind, watchtowercredits.DirectorySpec{Scope: data.Scope, Revision: data.Revision, Total: *data.Total})
		case r.Method == http.MethodPut:
			var data struct {
				watchtowercredits.UploadRef
				Offset *int                            `json:"offset"`
				Works  []watchtowercredits.WorkWallRow `json:"works"`
			}
			if !decodeCreditsBody(w, r, &data, maxCreditChunkBody) {
				return
			}
			if data.Offset == nil {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			result, err = store.AppendWorkWall(r.Context(), kind, data.UploadRef, *data.Offset, data.Works)
		case r.Method == http.MethodPatch:
			var ref watchtowercredits.UploadRef
			if !decodeCreditsBody(w, r, &ref, 4096) {
				return
			}
			result, err = store.CommitWorkWall(r.Context(), kind, ref)
		}
		if err != nil {
			w.WriteHeader(creditsStatus(err))
			return
		}
		writeWatchtowerJSON(w, result)
	}
}
