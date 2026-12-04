package watchtowercredits

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/cases"
)

const wallAppID = 0x5754574C // WTWL

// Wide card JSON is read only for the final bounded page. Count, search and
// sort use narrow scalar rows and indexes prepared while the generation stages.
const workWallSchema = `
PRAGMA application_id=0x5754574C;
PRAGMA user_version=1;
CREATE TABLE work_wall_cards(token TEXT NOT NULL,id TEXT NOT NULL,card TEXT NOT NULL,PRIMARY KEY(token,id)) WITHOUT ROWID;
CREATE TABLE work_wall_rows(
  docid INTEGER PRIMARY KEY,token TEXT NOT NULL,id TEXT NOT NULL,title TEXT NOT NULL,title_key TEXT NOT NULL,name_key TEXT NOT NULL,
  search_text TEXT NOT NULL,status TEXT NOT NULL,date TEXT,year INTEGER,duration REAL,catalog_duration REAL,rating INTEGER,
  favorite INTEGER,organized INTEGER,studio TEXT,quality TEXT,language TEXT,width INTEGER,height INTEGER,
  exhausted INTEGER NOT NULL,artwork_rank INTEGER NOT NULL,created_at INTEGER,updated_at INTEGER,
  director TEXT,code TEXT, UNIQUE(token,id));
CREATE VIRTUAL TABLE work_wall_grams USING fts4(grams, tokenize=simple, matchinfo=fts3);
CREATE INDEX wall_visible ON work_wall_rows(token,exhausted);
CREATE INDEX wall_title ON work_wall_rows(token,title_key,id);
CREATE INDEX wall_scene_title ON work_wall_rows(token,title_key,length(id),id);
CREATE INDEX wall_source ON work_wall_rows(token,status,title_key,id);
CREATE INDEX wall_available_art ON work_wall_rows(token,exhausted,artwork_rank,title_key,id);
CREATE INDEX wall_available_source_art ON work_wall_rows(token,status,exhausted,artwork_rank,title_key,id);
CREATE INDEX wall_scene_source ON work_wall_rows(token,status,title_key,length(id),id);
CREATE INDEX wall_artwork ON work_wall_rows(token,artwork_rank,title_key,id);
CREATE INDEX wall_date ON work_wall_rows(token,date,title_key,id);
CREATE INDEX wall_rating ON work_wall_rows(token,rating,title_key,id);
CREATE INDEX wall_year ON work_wall_rows(token,year,title_key,id);
CREATE TABLE work_wall_terms(token TEXT NOT NULL,field TEXT NOT NULL,value TEXT NOT NULL,id TEXT NOT NULL,
  PRIMARY KEY(token,field,value,id)) WITHOUT ROWID;
CREATE INDEX wall_term_owner ON work_wall_terms(token,id);
CREATE TRIGGER wall_delete_work BEFORE DELETE ON work_wall_rows BEGIN
  DELETE FROM work_wall_grams WHERE docid=old.docid;
  DELETE FROM work_wall_cards WHERE token=old.token AND id=old.id;
  DELETE FROM work_wall_terms WHERE token=old.token AND id=old.id;
END;
CREATE TABLE work_wall_categories(token TEXT NOT NULL,value TEXT NOT NULL,name TEXT NOT NULL,
  PRIMARY KEY(token,value)) WITHOUT ROWID;
`

// Added on a publication write. An earlier pilot file can keep serving its
// active generation until a full refresh supplies the aggregate counts.
const workWallPageIndexes = `
CREATE TABLE IF NOT EXISTS work_wall_counts(token TEXT NOT NULL,status TEXT NOT NULL,
  exhausted INTEGER NOT NULL,amount INTEGER NOT NULL,PRIMARY KEY(token,status,exhausted)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS wall_scene_title_desc ON work_wall_rows(token,title_key DESC,length(id),id);
CREATE INDEX IF NOT EXISTS wall_scene_source_desc ON work_wall_rows(token,status,title_key DESC,length(id),id);
CREATE INDEX IF NOT EXISTS wall_title_desc ON work_wall_rows(token,title_key DESC,id);`

type WorkWallReference struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
}

type WorkWallRow struct {
	ID                     string              `json:"id"`
	Title                  string              `json:"title"`
	SourceStatus           string              `json:"source_status"`
	SourceLabel            string              `json:"source_label"`
	SortTitle              string              `json:"sort_title,omitempty"`
	Date                   string              `json:"date,omitempty"`
	Year                   *int                `json:"year,omitempty"`
	DurationSeconds        *float64            `json:"duration_seconds,omitempty"`
	CatalogDurationSeconds *float64            `json:"catalog_duration_seconds,omitempty"`
	Rating100              *int                `json:"rating100,omitempty"`
	Favorite               *bool               `json:"favorite,omitempty"`
	Organized              *bool               `json:"organized,omitempty"`
	Details                string              `json:"details,omitempty"`
	Director               string              `json:"director,omitempty"`
	Code                   string              `json:"code,omitempty"`
	CreatedAt              string              `json:"created_at,omitempty"`
	UpdatedAt              string              `json:"updated_at,omitempty"`
	Studio                 *WorkWallReference  `json:"studio,omitempty"`
	Performers             []WorkWallReference `json:"performers,omitempty"`
	Tags                   []WorkWallReference `json:"tags,omitempty"`
	Groups                 []WorkWallReference `json:"groups,omitempty"`
	Categories             []string            `json:"categories,omitempty"`
	SearchAliases          []string            `json:"search_aliases,omitempty"`
	Quality                string              `json:"quality,omitempty"`
	Language               string              `json:"language,omitempty"`
	Width                  *int                `json:"width,omitempty"`
	Height                 *int                `json:"height,omitempty"`
	MatchExhausted         bool                `json:"match_exhausted"`
	HasArtwork             bool                `json:"has_artwork"`
	ArtworkRank            *int                `json:"artwork_rank,omitempty"`
}

func wallKind(kind string) bool { return kind == "scenes" || kind == "movies" }
func wallReferenceID(id string) bool {
	return idPattern.MatchString(id) || strings.HasPrefix(id, "person:") && keyPattern.MatchString(strings.TrimPrefix(id, "person:"))
}
func boundedInt(value *int, low, high int) bool {
	return value == nil || (*value >= low && *value <= high)
}
func validDuration(n *float64) bool { return n == nil || (!math.IsNaN(*n) && *n >= 0 && *n <= 604800) }
func named(value string, limit int) bool {
	return strings.TrimSpace(value) != "" && validText(value, limit)
}

func (r WorkWallReference) valid() bool {
	return named(r.Name, 300) && (r.ID == "" || wallReferenceID(r.ID))
}

func (r WorkWallRow) valid(kind string) bool {
	if kind == "scenes" && !idPattern.MatchString(r.ID) || kind == "movies" && !moviePattern.MatchString(r.ID) ||
		!validCredit(creditRow{title: r.Title, status: r.SourceStatus, label: r.SourceLabel}) || !named(r.SourceLabel, 120) ||
		!validText(r.SortTitle, 300) || !validText(r.Date, 10) || !boundedInt(r.Year, 1, 9999) ||
		!boundedInt(r.Rating100, 0, 100) || !boundedInt(r.Width, 0, 32768) || !boundedInt(r.Height, 0, 32768) ||
		!boundedInt(r.ArtworkRank, 0, 6) || !validDuration(r.DurationSeconds) || !validDuration(r.CatalogDurationSeconds) ||
		!utf8.ValidString(r.Details) || utf8.RuneCountInString(r.Details) > 4000 || strings.IndexByte(r.Details, 0) >= 0 || len(r.Categories) > 100 || len(r.SearchAliases) > 200 ||
		(r.Studio != nil && !r.Studio.valid()) {
		return false
	}
	for _, v := range []string{r.Director, r.Code, r.UpdatedAt, r.CreatedAt, r.Quality, r.Language} {
		if !validText(v, 150) {
			return false
		}
	}
	for _, refs := range [][]WorkWallReference{r.Performers, r.Tags, r.Groups} {
		if len(refs) > 200 {
			return false
		}
		for _, ref := range refs {
			if !ref.valid() {
				return false
			}
		}
	}
	for _, v := range r.Categories {
		if !named(v, 100) {
			return false
		}
	}
	for _, v := range r.SearchAliases {
		if !named(v, 300) {
			return false
		}
	}
	return true
}

func (s Store) BeginWorkWall(ctx context.Context, kind string, spec DirectorySpec) (*UploadReceipt, error) {
	if !wallKind(kind) || !keyPattern.MatchString(spec.Scope) || !keyPattern.MatchString(spec.Revision) || spec.Total < 0 || spec.Total > 2147483647 {
		return nil, ErrInvalid
	}
	s.workWalls = true
	spec.Scope = kind + ":" + spec.Scope
	return s.beginPublication(ctx, spec)
}

func (s Store) CommitWorkWall(ctx context.Context, kind string, ref UploadRef) (*UploadReceipt, error) {
	if !wallKind(kind) || !ref.valid() {
		return nil, ErrInvalid
	}
	s.workWalls = true
	ref.Scope = kind + ":" + ref.Scope
	return s.commitPublication(ctx, ref)
}

func (s Store) AppendWorkWall(ctx context.Context, kind string, ref UploadRef, offset int, works []WorkWallRow) (*UploadReceipt, error) {
	if !wallKind(kind) || !ref.valid() || offset < 0 || len(works) == 0 || len(works) > MaxChunkRows {
		return nil, ErrInvalid
	}
	for _, r := range works {
		if !r.valid(kind) {
			return nil, ErrInvalid
		}
	}
	wire, err := json.Marshal(works)
	if err != nil {
		return nil, err
	}
	s.workWalls = true
	ref.Scope = kind + ":" + ref.Scope
	return s.appendPublication(ctx, ref, offset, len(works), wire, func(tx *sql.Tx) error {
		type bucket struct {
			status    string
			exhausted bool
		}
		counts := map[bucket]int{}
		for _, r := range works {
			if err := insertWorkWallRow(ctx, tx, ref.UploadID, r); err != nil {
				return err
			}
			counts[bucket{r.SourceStatus, r.MatchExhausted}]++
		}
		for key, count := range counts {
			if _, err := tx.ExecContext(ctx, `INSERT INTO work_wall_counts(token,status,exhausted,amount) VALUES(?,?,?,?)
                ON CONFLICT(token,status,exhausted) DO UPDATE SET amount=amount+excluded.amount`, ref.UploadID, key.status, key.exhausted, count); err != nil {
				return err
			}
		}
		return nil
	})
}

func insertWorkWallRow(ctx context.Context, tx *sql.Tx, token string, r WorkWallRow) error {
	fold := cases.Fold().String
	sortTitle := r.SortTitle
	if sortTitle == "" {
		sortTitle = r.Title
	}
	rank := 6
	if r.ArtworkRank != nil {
		rank = *r.ArtworkRank
	} else if r.HasArtwork {
		rank = 0
	}
	search := []string{r.Title, sortTitle}
	search = append(search, r.SearchAliases...)
	studio := ""
	relations := map[string][]WorkWallReference{"performer": r.Performers, "tag": r.Tags, "group": r.Groups}
	if r.Studio != nil {
		studio = fold(r.Studio.Name)
		relations["studio"] = []WorkWallReference{*r.Studio}
	}
	for field, refs := range relations {
		for _, ref := range refs {
			search = append(search, ref.Name)
			if ref.ID != "" {
				if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO work_wall_terms VALUES(?,?,?,?)", token, field, ref.ID, r.ID); err != nil {
					return err
				}
			}
		}
	}
	for _, v := range r.Categories {
		key := fold(v)
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO work_wall_terms VALUES(?,'category',?,?)", token, key, r.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO work_wall_categories VALUES(?,?,?)", token, key, v); err != nil {
			return err
		}
	}
	// Relations and aliases live in the index. The browser needs only card
	// scalars; a page never transports the full search projection.
	cardRow := r
	cardRow.Performers = r.Performers[:min(8, len(r.Performers))]
	cardRow.Tags = nil
	cardRow.Groups = nil
	cardRow.Categories = nil
	cardRow.SearchAliases = nil
	summary := []rune(r.Details)
	cardRow.Details = string(summary[:min(280, len(summary))])
	cardRow.SortTitle = ""
	cardRow.CatalogDurationSeconds = nil
	card, err := json.Marshal(cardRow)
	if err != nil {
		return err
	}
	rows, err := tx.ExecContext(ctx, `INSERT INTO work_wall_cards VALUES(?,?,?) ON CONFLICT(token,id) DO NOTHING`, token, r.ID, string(card))
	if err != nil {
		return err
	}
	n, err := rows.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrInvalid
	}
	text := fold(strings.Join(search, "\x1f"))
	inserted, err := tx.ExecContext(ctx, `INSERT INTO work_wall_rows(token,id,title,title_key,name_key,search_text,status,date,year,duration,catalog_duration,rating,favorite,organized,studio,quality,language,width,height,exhausted,artwork_rank,created_at,updated_at,director,code) VALUES (?,?,?,?,?,?,?,nullif(?,''),?,?,?,?,?,?,nullif(?,''),nullif(?,''),nullif(?,''),?,?,?,?,?,?,nullif(?,''),nullif(?,''))`,
		token, r.ID, r.Title, fold(sortTitle), fold(r.Title), text, r.SourceStatus, r.Date, r.Year, r.DurationSeconds, r.CatalogDurationSeconds, r.Rating100, r.Favorite, r.Organized,
		studio, r.Quality, r.Language, r.Width, r.Height, r.MatchExhausted, rank, timestampMicros(r.CreatedAt), timestampMicros(r.UpdatedAt), r.Director, r.Code)
	if err != nil {
		return err
	}
	docid, err := inserted.LastInsertId()
	if err != nil {
		return err
	}
	grams := wallGrams(token, text) + " s" + r.SourceStatus
	switch r.SourceStatus {
	case "local":
		grams += " alocal owned"
	case "provider":
		grams += " aprovider owned"
	case "duplicate":
		grams += " alocal aprovider owned"
	}
	if !r.MatchExhausted {
		grams += " visible"
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO work_wall_grams(docid,grams) VALUES(?,?)", docid, grams)
	return err
}

// Normalize UTC offsets before sorting. The zero value is a valid timestamp.
func timestampMicros(raw string) any {
	if raw == "" {
		return nil
	}
	value := strings.Replace(raw, " ", "T", 1)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
		if instant, err := time.Parse(layout, value); err == nil {
			return instant.UnixMicro()
		}
	}
	return nil
}

// Simple-tokenizer-safe encodings of Unicode codepoints. Contiguous overlapping
// trigrams are an exact FTS phrase for any substring of at least three runes.
// Distinct unigrams and bigrams cover shorter searches, including punctuation.
func gram(text string) string {
	for _, r := range text {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return "x" + hex.EncodeToString([]byte(text))
		}
	}
	return "t" + text
}

func wallGrams(token, text string) string {
	var out strings.Builder
	out.Grow(len(text) * 7)
	out.WriteString("g" + token)
	runes := []rune(text)
	small := map[string]bool{}
	for i := range runes {
		if i+3 <= len(runes) {
			out.WriteByte(' ')
			out.WriteString(gram(string(runes[i : i+3])))
		}
		small[gram(string(runes[i]))] = true
		if i+2 <= len(runes) {
			small[gram(string(runes[i:i+2]))] = true
		}
	}
	for g := range small {
		out.WriteByte(' ')
		out.WriteString(g)
	}
	return out.String()
}

func wallMatch(token, term string) string {
	runes := []rune(term)
	if len(runes) <= 3 {
		return "g" + token + " " + gram(term)
	}
	grams := make([]string, 0, len(runes)-2)
	for i := 0; i+3 <= len(runes); i++ {
		grams = append(grams, gram(string(runes[i:i+3])))
	}
	return "g" + token + " \"" + strings.Join(grams, " ") + "\""
}
