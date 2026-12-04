package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/stashapp/stash/pkg/logger"
	"github.com/stashapp/stash/pkg/session"
	"github.com/stashapp/stash/pkg/watchtowercredits"
)

const watchtowerCreditsEndpoint = "/watchtower/performer-scenes"
const watchtowerMovieCreditsEndpoint = "/watchtower/performer-movies"
const watchtowerCreditsUploadEndpoint = watchtowerCreditsEndpoint + "/upload"
const watchtowerMovieCreditsUploadEndpoint = watchtowerMovieCreditsEndpoint + "/upload"
const maxCreditsBody = 32 << 20
const maxCreditChunkBody = 2 << 20

var creditScope = regexp.MustCompile(`^[0-9a-f]{64}$`)

func watchtowerAPIKeyMatches(r *http.Request, expected string) bool {
	keys := r.Header.Values(session.ApiKeyHeader)
	return expected != "" && len(keys) == 1 && subtle.ConstantTimeCompare([]byte(keys[0]), []byte(expected)) == 1
}

// This route is a server-to-server integration. A Stash browser session or
// a key in the URL cannot authorize it. Successful requests still pass through
// the normal Stash authentication and external-access checks.
func watchtowerCreditsAccess(apiKey func() string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimRight(r.URL.Path, "/")
			switch path {
			case watchtowerCreditsEndpoint, watchtowerMovieCreditsEndpoint, watchtowerCreditsUploadEndpoint, watchtowerMovieCreditsUploadEndpoint:
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-WatchTower-Credits", "1")
				if !watchtowerAPIKeyMatches(r, apiKey()) {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("X-WatchTower-Credit-Chunks", "1")
			}
			next.ServeHTTP(w, r)
		})
	}
}

func watchtowerCreditsHandler(databasePath func() string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		endpoint := strings.TrimRight(r.URL.Path, "/")
		upload := endpoint == watchtowerCreditsUploadEndpoint || endpoint == watchtowerMovieCreditsUploadEndpoint
		if upload {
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
		} else if r.Method != http.MethodGet && r.Method != http.MethodPut {
			w.Header().Set("Allow", "GET, PUT")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		path := databasePath()
		if path == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		store := watchtowercredits.Store{DatabasePath: absolute}
		movies := endpoint == watchtowerMovieCreditsEndpoint || endpoint == watchtowerMovieCreditsUploadEndpoint
		if upload {
			uploadWatchtowerCredits(w, r, &store, movies)
			return
		}
		if r.Method == http.MethodPut {
			publishWatchtowerCredits(w, r, &store, movies)
			return
		}
		scope, missing, limit, offset, ok := creditPageQuery(r.URL.RawQuery)
		if !ok {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		var page any
		if movies {
			page, err = store.ReadMovies(r.Context(), scope, missing, limit, offset)
		} else {
			page, err = store.Read(r.Context(), scope, missing, limit, offset)
		}
		if err != nil {
			w.WriteHeader(creditsStatus(err))
			return
		}
		writeWatchtowerJSON(w, page)
	}
}

func creditPageQuery(raw string) (scope string, missing bool, limit, offset int, ok bool) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return
	}
	limit = 24
	for key, v := range values {
		if len(v) != 1 {
			return
		}
		switch key {
		case "scope":
			scope = v[0]
		case "include_missing":
			if v[0] != "false" && v[0] != "true" {
				return
			}
			missing = v[0] == "true"
		case "limit":
			limit, err = strconv.Atoi(v[0])
			if err != nil || limit < 1 || limit > 200 {
				return
			}
		case "offset":
			offset, err = strconv.Atoi(v[0])
			if err != nil || offset < 0 || offset > 2_147_483_646 {
				return
			}
		default:
			return
		}
	}
	ok = creditScope.MatchString(scope)
	return
}

func publishWatchtowerCredits(w http.ResponseWriter, r *http.Request, store *watchtowercredits.Store, movies bool) {
	if r.URL.RawQuery != "" {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	var scenes watchtowercredits.Snapshot
	var films watchtowercredits.MovieSnapshot
	var snapshot any = &scenes
	if movies {
		snapshot = &films
	}
	if !decodeCreditsBody(w, r, snapshot, maxCreditsBody) {
		return
	}
	var err error
	if movies {
		err = store.PublishMovies(r.Context(), films)
	} else {
		err = store.Publish(r.Context(), scenes)
	}
	if err != nil {
		w.WriteHeader(creditsStatus(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func decodeCreditsBody(w http.ResponseWriter, r *http.Request, target any, maxSize int64) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return false
	}
	if r.ContentLength > maxSize {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return false
	}
	body := http.MaxBytesReader(w, r.Body, maxSize)
	defer body.Close()
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err = dec.Decode(target); err == nil {
		var extra json.RawMessage
		err = dec.Decode(&extra)
		if err == nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return false
		}
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		} else {
			w.WriteHeader(http.StatusUnprocessableEntity)
		}
		return false
	}
	return true
}

func uploadWatchtowerCredits(w http.ResponseWriter, r *http.Request, store *watchtowercredits.Store, movies bool) {
	kind := "scenes"
	if movies {
		kind = "movies"
	}
	var receipt *watchtowercredits.UploadReceipt
	var err error
	switch r.Method {
	case http.MethodPost:
		var manifest struct {
			watchtowercredits.UploadSpec
			Total            *int    `json:"total"`
			ExpectedRevision *string `json:"expected_revision"`
		}
		if !decodeCreditsBody(w, r, &manifest, maxCreditChunkBody) {
			return
		}
		if manifest.Total == nil || manifest.ExpectedRevision == nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		manifest.UploadSpec.Total = *manifest.Total
		manifest.UploadSpec.ExpectedRevision = *manifest.ExpectedRevision
		receipt, err = store.BeginUpload(r.Context(), kind, manifest.UploadSpec)
	case http.MethodPut:
		type chunkPosition struct {
			watchtowercredits.UploadRef
			Offset *int `json:"offset"`
		}
		var scenes struct {
			chunkPosition
			Scenes []watchtowercredits.Scene `json:"scenes"`
		}
		var films struct {
			chunkPosition
			Movies []watchtowercredits.Movie `json:"movies"`
		}
		var chunk any = &scenes
		if movies {
			chunk = &films
		}
		if !decodeCreditsBody(w, r, chunk, maxCreditChunkBody) {
			return
		}
		position, rows := scenes.chunkPosition, len(scenes.Scenes)
		if movies {
			position, rows = films.chunkPosition, len(films.Movies)
		}
		if position.Offset == nil || rows < 1 || rows > watchtowercredits.MaxChunkRows {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		spec := watchtowercredits.ChunkSpec{UploadRef: position.UploadRef, Offset: *position.Offset}
		if movies {
			receipt, err = store.AppendMovies(r.Context(), spec, films.Movies)
		} else {
			receipt, err = store.AppendScenes(r.Context(), spec, scenes.Scenes)
		}
	case http.MethodPatch:
		var ref watchtowercredits.UploadRef
		if !decodeCreditsBody(w, r, &ref, maxCreditChunkBody) {
			return
		}
		receipt, err = store.CommitUpload(r.Context(), kind, ref)
	}
	if err != nil {
		w.WriteHeader(creditsStatus(err))
		return
	}
	writeWatchtowerJSON(w, receipt)
}

func writeWatchtowerJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		logger.Warnf("Error writing WatchTower response: %v", err)
	}
}

func creditsStatus(err error) int {
	switch {
	case errors.Is(err, watchtowercredits.ErrInvalid):
		return http.StatusUnprocessableEntity
	case errors.Is(err, watchtowercredits.ErrConflict):
		return http.StatusConflict
	case errors.Is(err, watchtowercredits.ErrNotFound):
		return http.StatusNotFound
	default:
		return http.StatusServiceUnavailable
	}
}
