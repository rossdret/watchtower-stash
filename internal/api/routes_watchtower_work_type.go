package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/stashapp/stash/pkg/sqlite"
)

func watchtowerWorkTypeHandler(apiKey func() string, db *sqlite.Database, inventory bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !watchtowerAPIKeyMatches(r, apiKey()) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-WatchTower-Work-Type", "1")
		if r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost && (inventory || r.Method != http.MethodPut) {
			if inventory {
				w.Header().Set("Allow", "HEAD, POST")
			} else {
				w.Header().Set("Allow", "HEAD, POST, PUT")
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if db == nil || db.Ready() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var result any
		var err error
		if inventory {
			var in struct {
				After     int     `json:"after"`
				Limit     int     `json:"limit"`
				MovieRoot *string `json:"movie_root"`
			}
			if !decodeCreditsBody(w, r, &in, 64<<10) {
				return
			}
			result, err = db.InventoryWorkTypes(r.Context(), in.After, in.Limit, in.MovieRoot)
		} else {
			var in sqlite.WorkTypeInput
			if !decodeCreditsBody(w, r, &in, 4096) {
				return
			}
			if r.Method == http.MethodPut {
				ctx := r.Context()
				if in.Source == "stash" && in.Authority == "manual" && r.Header.Get("X-WatchTower-Editorial-Intent") == "manual" {
					ctx = sqlite.WithEditorialIntent(ctx, "scene")
				}
				result, err = db.SetWorkType(ctx, in)
			} else {
				result, err = db.ReadWorkType(r.Context(), in)
			}
		}
		if err != nil {
			switch {
			case errors.Is(err, sqlite.ErrInvalidWorkType):
				w.WriteHeader(http.StatusUnprocessableEntity)
			case errors.Is(err, sqlite.ErrWorkTypeConflict):
				w.WriteHeader(http.StatusConflict)
			case errors.Is(err, sql.ErrNoRows):
				w.WriteHeader(http.StatusNotFound)
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		writeWatchtowerJSON(w, result)
	}
}
