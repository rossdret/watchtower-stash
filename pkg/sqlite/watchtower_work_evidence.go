package sqlite

import (
	"context"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
)

const defaultMovieRoot = "/videos/Full Movies"

var windowsDrive = regexp.MustCompile(`^[A-Za-z]:[/\\]`)

// Use Stash's filesystem namespace even on a laptop testing a database copied
// from a Linux host. POSIX components are case sensitive. Drive and UNC paths
// compare case-insensitively. Never resolve or open the supplied path.
func normalizedWorkPath(value string) (string, bool) {
	if value == "" || utf8.RuneCountInString(value) > 4096 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", false
	}
	windows := windowsDrive.MatchString(value) || strings.HasPrefix(value, `\\`) || strings.HasPrefix(value, "//")
	if windows {
		value = strings.ToLower(strings.ReplaceAll(value, `\`, "/"))
	}
	if !windows && !strings.HasPrefix(value, "/") {
		return "", false
	}
	for _, component := range strings.Split(value, "/") {
		if component == ".." {
			return "", false
		}
	}
	if strings.HasPrefix(value, "//") {
		value = "//" + strings.TrimLeft(path.Clean(value), "/")
		parts := strings.Split(strings.TrimPrefix(value, "//"), "/")
		if len(parts) < 3 || parts[0] == "?" || parts[0] == "." {
			return "", false
		}
		return value, true
	}
	value = path.Clean(value)
	if value == "/" || (windows && (len(value) <= 3 || strings.Contains(value[2:], ":"))) {
		return "", false
	}
	return value, true
}

func configuredMovieRoot(ctx context.Context, tx *sqlx.Tx) (string, error) {
	var root string
	err := tx.GetContext(ctx, &root, `SELECT coalesce((SELECT movie_root FROM wt_work_policy WHERE id=1),?)`, defaultMovieRoot)
	return root, err
}

func classifyWorkPath(root string, f fileEvidence) (browserKind string, feature bool) {
	if f.FileID <= 0 || f.Name == "" || f.Name == "." || f.Name == ".." || strings.Contains(f.Name, "/") {
		return "", false
	}
	if (windowsDrive.MatchString(root) || strings.HasPrefix(root, "//")) && strings.Contains(f.Name, `\`) {
		return "", false
	}
	media, ok := normalizedWorkPath(strings.TrimRight(f.Folder, "/") + "/" + f.Name)
	if !ok || !strings.HasPrefix(media, root+"/") {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(media, root+"/"), "/")
	category := strings.ToLower(parts[0])
	if category == "watchtower scene imports" || category == "watchtower movie imports" {
		if len(parts) == 3 {
			if category == "watchtower scene imports" {
				return "scene", false
			}
			return "movie", true
		}
		return "", category == "watchtower movie imports"
	}
	for _, part := range parts {
		if componentName.MatchString(workWords(part)) {
			return "", false
		}
	}
	return "", true
}

func workWords(s string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " "))
}

var originalMovieSlug = regexp.MustCompile(`^/([a-z0-9]+(?:[-_][a-z0-9]+)*)/?$`)
var reservedMovieSlugs = map[string]bool{"search": true, "login": true, "logout": true, "register": true, "account": true, "page": true, "help": true,
	"movies": true, "films": true, "actors": true, "actresses": true, "categories": true, "studios": true, "favorites": true, "watch-later": true, "news": true, "verify": true, "age-verification": true}

func singleOriginalMovie(links []string) bool {
	slug := ""
	for _, raw := range links {
		u, err := url.Parse(raw)
		if err != nil {
			if strings.Contains(strings.ToLower(raw), "paradisehill.cc") {
				return false
			}
			continue
		}
		switch strings.ToLower(u.Host) {
		case "paradisehill.cc", "en.paradisehill.cc", "www.paradisehill.cc":
		default:
			continue
		}
		if u.Scheme != "https" || u.User != nil || len(raw) > 1024 || strings.ContainsAny(raw, `\?#`) || strings.IndexFunc(raw, func(r rune) bool { return r <= 32 || r == 127 }) >= 0 {
			return false
		}
		m := originalMovieSlug.FindStringSubmatch(u.EscapedPath())
		if m == nil || len(m[1]) > 300 || reservedMovieSlugs[strings.ReplaceAll(m[1], "_", "-")] || (slug != "" && slug != m[1]) {
			return false
		}
		slug = m[1]
	}
	return slug != ""
}
