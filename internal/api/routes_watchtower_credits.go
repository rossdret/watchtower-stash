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

	"github.com/stashapp/stash/pkg/session"
	"github.com/stashapp/stash/pkg/watchtowercredits"
)

const watchtowerCreditsEndpoint = "/watchtower/performer-scenes"
const watchtowerMovieCreditsEndpoint = "/watchtower/performer-movies"
const maxCreditsBody = 32 << 20

var creditScope = regexp.MustCompile(`^[0-9a-f]{64}$`)

// This route is a server-to-server integration. A Stash browser session or
// a key in the URL cannot authorize it. Successful requests still pass through
// the normal Stash authentication and external-access checks.
func watchtowerCreditsAccess(apiKey func() string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimRight(r.URL.Path, "/")
			if path == watchtowerCreditsEndpoint || path == watchtowerMovieCreditsEndpoint {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-WatchTower-Credits", "1")
				keys := r.Header.Values(session.ApiKeyHeader)
				expected := apiKey()
				if expected == "" || len(keys) != 1 || subtle.ConstantTimeCompare([]byte(keys[0]), []byte(expected)) != 1 {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func watchtowerCreditsHandler(databasePath func() string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPut {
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
		movies := strings.TrimRight(r.URL.Path, "/") == watchtowerMovieCreditsEndpoint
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
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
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
			if err != nil || offset < 0 || offset > 500000 {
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
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > maxCreditsBody {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxCreditsBody)
	defer body.Close()
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	var scenes watchtowercredits.Snapshot
	var films watchtowercredits.MovieSnapshot
	var snapshot any = &scenes
	if movies {
		snapshot = &films
	}
	if err = dec.Decode(snapshot); err == nil {
		var extra json.RawMessage
		switch err = dec.Decode(&extra); err {
		case nil:
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		case io.EOF:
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
		return
	}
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
