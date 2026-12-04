package api

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/stashapp/stash/pkg/watchtowercredits"
)

const watchtowerDiscoveryEndpoint = "/watchtower/discovery-performers"
const discoveryScopeHeader = "X-WatchTower-Discovery-Scope"

type discoveryGraphQLRequest struct{}

// Ordinary Stash requests use the original repository and connection pool.
func watchtowerDiscoveryGraphQL(next http.Handler, apiKey func() string, open func(context.Context, string) (context.Context, func(), error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scopes := r.Header.Values(discoveryScopeHeader)
		if len(scopes) == 0 || strings.TrimRight(r.URL.Path, "/") != "/graphql" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if !watchtowerAPIKeyMatches(r, apiKey()) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if len(scopes) != 1 || !creditScope.MatchString(scopes[0]) || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ctx, closeScope, err := open(r.Context(), scopes[0])
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer closeScope()
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, discoveryGraphQLRequest{}, true)))
	})
}

func watchtowerDiscoveryHandler(apiKey, databasePath func() string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !watchtowerAPIKeyMatches(r, apiKey()) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-WatchTower-Discovery-Performers", "1")
		if r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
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
		path := databasePath()
		absolute, err := filepath.Abs(path)
		if path == "" || err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		store := watchtowercredits.Store{DatabasePath: absolute}
		var receipt *watchtowercredits.UploadReceipt
		switch r.Method {
		case http.MethodPost:
			var data struct {
				Scope    string `json:"scope"`
				Revision string `json:"revision"`
				Total    *int   `json:"total"`
			}
			if !decodeCreditsBody(w, r, &data, maxCreditChunkBody) {
				return
			}
			if data.Total == nil {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			receipt, err = store.BeginDirectory(r.Context(), watchtowercredits.DirectorySpec{
				Scope: data.Scope, Revision: data.Revision, Total: *data.Total,
			})
		case http.MethodPut:
			var data struct {
				watchtowercredits.UploadRef
				Offset     *int                                   `json:"offset"`
				Performers []watchtowercredits.DiscoveryPerformer `json:"performers"`
			}
			if !decodeCreditsBody(w, r, &data, maxCreditChunkBody) {
				return
			}
			if data.Offset == nil || len(data.Performers) == 0 || len(data.Performers) > watchtowercredits.MaxChunkRows {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			receipt, err = store.AppendDirectory(r.Context(), watchtowercredits.DirectoryChunk{
				UploadRef: data.UploadRef, Offset: *data.Offset, Performers: data.Performers,
			})
		case http.MethodPatch:
			var ref watchtowercredits.UploadRef
			if !decodeCreditsBody(w, r, &ref, maxCreditChunkBody) {
				return
			}
			receipt, err = store.CommitDirectory(r.Context(), ref)
		}
		if err != nil {
			w.WriteHeader(creditsStatus(err))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(receipt)
	}
}
