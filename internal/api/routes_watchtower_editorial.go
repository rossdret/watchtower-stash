package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"github.com/stashapp/stash/pkg/sqlite"
)

type editorialRequestKey struct{}
type editorialPromotionKey struct{}

func watchtowerEditorialField(ctx context.Context, next graphql.Resolver) (any, error) {
	if requested, _ := ctx.Value(editorialRequestKey{}).(bool); requested {
		field := graphql.GetFieldContext(ctx)
		if field != nil && field.Object == "Mutation" {
			if _, promoting := ctx.Value(editorialPromotionKey{}).(string); promoting && field.Field.Name != "performerUpdate" {
				return nil, sqlite.ErrEditorialPromotion
			}
			if kind := editorialMutation(field.Field.Name); kind != "" {
				ctx = sqlite.WithEditorialIntent(ctx, kind)
			}
		}
	}
	return next(ctx)
}

func editorialMutation(field string) string {
	switch field {
	case "sceneGenerateScreenshot", "sceneMarkerCreate", "sceneMarkerUpdate", "sceneMarkerDestroy", "bulkSceneMarkerUpdate", "sceneMarkersDestroy":
		return "scene"
	}
	for _, kind := range []string{"scene", "performer", "group", "movie", "studio"} {
		switch field {
		case kind + "Create", kind + "Update", kind + "Destroy", kind + "sDestroy", kind + "sUpdate", "bulk" + strings.ToUpper(kind[:1]) + kind[1:] + "Update":
			if kind == "movie" {
				return "group"
			}
			return kind
		}
	}
	return ""
}

func watchtowerEditorialLock(apiKey func() string, db *sqlite.Database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !watchtowerAPIKeyMatches(r, apiKey()) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-WatchTower-Editorial-Lock", "1")
		w.Header().Set("X-WatchTower-Editorial-Unlock", "1")
		w.Header().Set("X-WatchTower-Editorial-Promotion", "1")
		if r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodDelete {
			w.Header().Set("Allow", "HEAD, POST, PUT, DELETE")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if db == nil || db.Ready() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var record sqlite.EditorialRecord
		if !decodeCreditsBody(w, r, &record, 1024) {
			return
		}
		var result sqlite.EditorialStatus
		var err error
		if r.Method == http.MethodDelete {
			result, err = db.ReleaseEditorialRecord(r.Context(), record)
		} else {
			result, err = db.EditorialRecord(r.Context(), record, r.Method == http.MethodPut)
		}
		if err != nil {
			switch {
			case errors.Is(err, sql.ErrNoRows):
				w.WriteHeader(http.StatusNotFound)
			case errors.Is(err, sqlite.ErrEditorialRecord):
				w.WriteHeader(http.StatusUnprocessableEntity)
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		writeWatchtowerJSON(w, result)
	}
}
