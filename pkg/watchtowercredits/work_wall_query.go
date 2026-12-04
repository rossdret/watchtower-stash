package watchtowercredits

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/cases"
)

type WorkWallQuery struct {
	Scope     string         `json:"scope"`
	Revision  string         `json:"revision,omitempty"`
	Q         string         `json:"q"`
	Criteria  map[string]any `json:"criteria"`
	Sort      string         `json:"sort"`
	Direction string         `json:"direction"`
	Page      int            `json:"page"`
	PerPage   int            `json:"per_page"`
	Context   struct {
		Filters  map[string]any `json:"filters"`
		Networks bool           `json:"networks"`
	} `json:"context"`
}

type WorkWallPage struct {
	Revision   string        `json:"revision"`
	Page       int           `json:"page"`
	PerPage    int           `json:"per_page"`
	Total      int           `json:"total"`
	HasMore    bool          `json:"has_more"`
	Items      []WorkWallRow `json:"items"`
	Categories []string      `json:"categories"`
}

type wallWhere struct {
	clauses []string
	args    []any
}

func (w *wallWhere) add(clause string, args ...any) {
	w.clauses = append(w.clauses, clause)
	w.args = append(w.args, args...)
}
func (w *wallWhere) sql() string { return strings.Join(w.clauses, " AND ") }

func (w *wallWhere) terms(token, field string, values []string, exclude, all bool) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(values)), ",")
	clause := "id IN (SELECT id FROM work_wall_terms WHERE token=? AND field=? AND value IN (" + placeholders + ")"
	if exclude {
		clause = "NOT (" + clause
	}
	args := []any{token, field}
	for _, v := range values {
		args = append(args, v)
	}
	if all && !exclude && len(values) > 1 {
		clause += " GROUP BY id HAVING count(*)=?"
		args = append(args, len(values))
	}
	clause += ")"
	if exclude {
		clause += ")"
	}
	w.add(clause, args...)
}

func wallRelation(key string) (string, bool) {
	key = strings.TrimPrefix(key, "exclude_")
	field := strings.TrimSuffix(strings.TrimSuffix(key, "_ids"), "_id")
	switch field {
	case "performer", "tag", "studio", "group":
		return field, key != field
	}
	return "", false
}

func (w *wallWhere) filters(ctx context.Context, tx *sql.Tx, token, kind string, f map[string]any) error {
	if kind == "movies" && f["include_unmatched"] != true {
		w.add("exhausted=0")
	}
	for k, v := range f {
		switch k {
		case "compact", "scenes_only":
			if _, ok := v.(bool); kind != "scenes" || !ok {
				return ErrInvalid
			}
		case "include_unmatched":
			if _, ok := v.(bool); kind != "movies" || !ok {
				return ErrInvalid
			}
		case "include_child_studios":
			// Descendant and alias resolution need the issuing household.
			if v != false {
				return ErrInvalid
			}
		case "tag_mode", "performer_mode":
			if v != "all" && v != "any" {
				return ErrInvalid
			}
		case "availability":
			switch v {
			case "all":
			case "owned":
				w.add("status IN ('local','provider','duplicate')")
			case "local", "provider":
				w.add("status IN (?, 'duplicate')", v)
			case "missing", "duplicate":
				w.add("status=?", v)
			default:
				return ErrInvalid
			}
		case "favorite", "organized":
			b, ok := v.(bool)
			if !ok {
				return ErrInvalid
			}
			w.add(k+"=?", b)
		case "unrated":
			b, ok := v.(bool)
			if !ok {
				return ErrInvalid
			}
			if b {
				w.add("(rating IS NULL OR rating=0)")
			} else if kind == "scenes" {
				w.add("rating>0")
			}
		case "rating", "min_rating", "min_height", "min_duration", "max_duration", "runtime_min", "runtime_max", "year":
			n, ok := v.(float64)
			if !ok {
				return ErrInvalid
			}
			expr := map[string]string{"rating": "rating=?", "min_rating": "rating>=?", "min_height": "height>=?",
				"min_duration": "duration>=?", "max_duration": "duration<=?", "runtime_min": "catalog_duration>=?", "runtime_max": "catalog_duration<=?", "year": "year=?"}[k]
			switch k {
			case "rating":
				n *= 20
			case "runtime_min", "runtime_max":
				n *= 60
			}
			w.add(expr, n)
		case "date_from", "date_to":
			val, ok := v.(string)
			if !ok {
				return ErrInvalid
			}
			if _, err := time.Parse("2006-01-02", val); err != nil {
				return ErrInvalid
			}
			if k == "date_from" {
				w.add("date>=?", val)
			} else {
				w.add("date<=?", val)
			}
		case "category", "quality", "language":
			val, ok := v.(string)
			if !ok || !named(val, 150) {
				return ErrInvalid
			}
			if k == "category" {
				w.terms(token, "category", []string{cases.Fold().String(val)}, false, false)
			} else {
				w.add(k+"=?", val)
			}
		default:
			field, ok := wallRelation(k)
			if !ok {
				return ErrInvalid
			}
			if k == "studio_id" && f["include_child_studios"] != false {
				return ErrInvalid
			}
			text, ok := v.(string)
			if !ok {
				return ErrInvalid
			}
			if text == "" {
				continue
			}
			values := strings.Split(text, ",")
			if len(values) > 20 {
				return ErrInvalid
			}
			unique := make([]string, 0, len(values))
			seen := map[string]bool{}
			for _, id := range values {
				if !wallReferenceID(id) {
					return ErrInvalid
				}
				if !seen[id] {
					unique = append(unique, id)
					seen[id] = true
				}
			}
			// A saved performer or studio ID may be an unexported alias. The
			// complete household resolver owns that case; do not answer from
			// an empty posting list as if it proved no membership.
			if field == "performer" || field == "studio" {
				for _, id := range unique {
					var present bool
					err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM work_wall_terms WHERE token=? AND field=? AND value=?)", token, field, id).Scan(&present)
					if err != nil {
						return err
					}
					if !present {
						return ErrInvalid
					}
				}
			}
			w.terms(token, field, unique, strings.HasPrefix(k, "exclude_"), f[field+"_mode"] == "all")
		}
	}
	return nil
}

// Restrict native criteria to facts actually carried by the publication. A
// caller can delegate the entire original request on ErrInvalid.
func (w *wallWhere) criteria(node map[string]any, depth int, budget *int) error {
	if depth > 16 {
		return ErrInvalid
	}
	var child map[string]any
	var logical string
	for k, v := range node {
		*budget--
		if *budget < 0 {
			return ErrInvalid
		}
		if k == "AND" || k == "OR" || k == "NOT" {
			nested, ok := v.(map[string]any)
			if !ok || child != nil {
				return ErrInvalid
			}
			child = nested
			logical = k
			continue
		}
		if err := w.scalar(k, v); err != nil {
			return err
		}
	}
	if len(child) != 0 {
		nested := wallWhere{}
		if err := nested.criteria(child, depth+1, budget); err != nil {
			return err
		}
		if len(nested.clauses) == 0 {
			return ErrInvalid
		}
		expr := "(" + nested.sql() + ")"
		if logical == "NOT" {
			expr = "NOT " + expr
			logical = "AND"
		}
		if len(w.clauses) == 0 {
			w.add(expr, nested.args...)
		} else {
			w.clauses = []string{"((" + w.sql() + ") " + logical + " " + expr + ")"}
			w.args = append(w.args, nested.args...)
		}
	}
	return nil
}

func (w *wallWhere) scalar(key string, spec any) error {
	if key == "favorite" || key == "organized" {
		value, ok := spec.(bool)
		if !ok {
			return ErrInvalid
		}
		w.add(key+"=?", value)
		return nil
	}
	numbers := map[string]string{"rating100": "rating", "duration": "CAST(duration AS INTEGER)", "width": "width", "height": "height"}
	texts := map[string]string{"title": "title", "name": "title", "director": "director", "code": "code"}
	column, isNumber := numbers[key]
	if !isNumber {
		column = texts[key]
	}
	rule, ok := spec.(map[string]any)
	if column == "" || !ok {
		return ErrInvalid
	}
	for k := range rule {
		if k != "value" && k != "value2" && k != "modifier" {
			return ErrInvalid
		}
	}
	modifier, ok := rule["modifier"].(string)
	if !ok {
		return ErrInvalid
	}
	// An omitted source fact may be unknown, distinct from a verified NULL.
	// Resolve explicit null tests against the complete source projection.
	if isNumber {
		first, ok := rule["value"].(float64)
		if !ok {
			return ErrInvalid
		}
		op := map[string]string{"EQUALS": "=", "NOT_EQUALS": "!=", "GREATER_THAN": ">", "LESS_THAN": "<"}[modifier]
		if op != "" {
			w.add(column+op+"?", first)
			return nil
		}
		if modifier != "BETWEEN" && modifier != "NOT_BETWEEN" {
			return ErrInvalid
		}
		second, ok := rule["value2"].(float64)
		if !ok {
			return ErrInvalid
		}
		if modifier == "NOT_BETWEEN" {
			column += " NOT"
		}
		w.add(column+" BETWEEN ? AND ?", first, second)
		return nil
	}
	value, ok := rule["value"].(string)
	if !ok || !validText(value, 4000) {
		return ErrInvalid
	}
	switch modifier {
	case "EQUALS", "NOT_EQUALS":
		op := " LIKE ?"
		if modifier == "NOT_EQUALS" {
			op = " NOT LIKE ?"
		}
		w.add(column+op, value)
	case "INCLUDES", "EXCLUDES":
		query := strings.TrimSpace(value)
		words := strings.Fields(query)
		if trimmed := strings.Trim(query, "\""); trimmed != query {
			words = []string{trimmed}
		}
		if len(words) == 0 {
			words = []string{""}
		}
		if len(words) > 64 {
			return ErrInvalid
		}
		pieces := make([]string, len(words))
		args := make([]any, len(words))
		for i, word := range words {
			pieces[i] = column + " LIKE ?"
			args[i] = "%" + word + "%"
		}
		expr := "(" + strings.Join(pieces, " OR ") + ")"
		if modifier == "EXCLUDES" {
			expr = "NOT " + expr
		}
		w.add(expr, args...)
	default:
		return ErrInvalid
	}
	return nil
}

func wallOrder(kind, key, direction string, reverse bool) (string, error) {
	if direction == "" {
		direction = "ASC"
	}
	if direction != "ASC" && direction != "DESC" {
		return "", ErrInvalid
	}
	if key == "" {
		if kind == "movies" {
			key = "artwork"
		} else {
			key = "title"
		}
	}
	if kind == "movies" {
		switch key {
		case "artwork":
			// WatchTower's artwork-first order always puts rank zero first.
			direction = "ASC"
		case "title_desc":
			key = "title"
			direction = "DESC"
		case "year_newest":
			key = "year"
			direction = "DESC"
		case "year_oldest":
			key = "year"
			direction = "ASC"
		case "duration_longest":
			key = "catalog_duration_seconds"
			direction = "DESC"
		case "duration_shortest":
			key = "catalog_duration_seconds"
			direction = "ASC"
		case "added_asc", "added_desc", "rating_asc", "rating_desc", "studio_asc", "studio_desc", "date_asc", "date_desc", "updated_asc", "updated_desc":
			k, d, _ := strings.Cut(key, "_")
			key = k
			direction = strings.ToUpper(d)
		}
	}
	columns := map[string]string{"title": "title_key", "name": "name_key", "date": "date", "duration": "duration", "rating": "rating", "rating100": "rating", "organized": "organized", "year": "year", "catalog_duration_seconds": "catalog_duration", "studio": "studio", "director": "director", "code": "code", "height": "height", "width": "width",
		"library": "CASE WHEN status IN ('local','duplicate') THEN 0 WHEN status='provider' THEN 1 ELSE 2 END", "artwork": "artwork_rank",
		"added": "created_at", "created_at": "created_at", "updated": "updated_at", "updated_at": "updated_at"}
	col := columns[key]
	if col == "" {
		return "", ErrInvalid
	}
	boundDirection := func(d string) string {
		if !reverse {
			return d
		}
		if d == "DESC" {
			return "ASC"
		}
		return "DESC"
	}
	primary := boundDirection(direction)
	tie := boundDirection("ASC")
	nulls := " NULLS LAST"
	if reverse {
		nulls = " NULLS FIRST"
	}
	order := col + " " + primary + nulls
	if key == "library" {
		order += ", title_key " + primary
	} else if col != "title_key" && kind == "movies" {
		order += ", title_key " + tie
	}
	if kind == "scenes" {
		order += ", length(id) " + tie
	}
	return order + ", id " + tie, nil
}

func (s Store) WorkWallPage(ctx context.Context, kind string, q WorkWallQuery) (_ *WorkWallPage, resultErr error) {
	if !wallKind(kind) || !keyPattern.MatchString(q.Scope) || q.Revision != "" && !keyPattern.MatchString(q.Revision) ||
		q.Context.Networks || !validText(q.Q, 200) || q.Page < 1 || q.Page > 2147483647 || q.PerPage < 1 || q.PerPage > 200 ||
		int64(q.Page)*int64(q.PerPage) > 2147483647 || len(q.Context.Filters) > 64 {
		return nil, ErrInvalid
	}
	order, err := wallOrder(kind, q.Sort, q.Direction, false)
	if err != nil {
		return nil, err
	}
	s.workWalls = true
	db, err := s.open(false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer finishTransaction(tx, &resultErr)
	if err := checkDatabaseSchema(ctx, tx, false, wallAppID, workWallSchema); err != nil {
		return nil, err
	}
	page := &WorkWallPage{Page: q.Page, PerPage: q.PerPage, Items: []WorkWallRow{}, Categories: []string{}}
	var token string
	err = tx.QueryRowContext(ctx, "SELECT token,revision,total FROM directory_runs WHERE scope=? AND state='active'", kind+":"+q.Scope).Scan(&token, &page.Revision, &page.Total)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if q.Revision != "" && q.Revision != page.Revision {
		return nil, ErrConflict
	}
	where := wallWhere{}
	where.add("token=?", token)
	term := cases.Fold().String(strings.TrimSpace(q.Q))
	if err = where.filters(ctx, tx, token, kind, q.Context.Filters); err != nil {
		return nil, err
	}
	if len(q.Criteria) > 0 {
		criteria := wallWhere{}
		budget := 256
		if err := criteria.criteria(q.Criteria, 0, &budget); err != nil {
			return nil, err
		}
		if len(criteria.clauses) > 0 {
			where.add("("+criteria.sql()+")", criteria.args...)
		}
	}
	from := " FROM work_wall_rows w WHERE " + where.sql()
	catalogSize := page.Total
	facetOnly := len(q.Criteria) == 0
	for k := range q.Context.Filters {
		switch k {
		case "availability", "compact", "scenes_only", "include_unmatched":
		default:
			facetOnly = false
		}
	}
	if term != "" {
		match := wallMatch(token, term)
		availability, _ := q.Context.Filters["availability"].(string)
		switch availability {
		case "local", "provider":
			match += " a" + availability
		case "owned":
			match += " owned"
		case "missing", "duplicate":
			match += " s" + availability
		}
		if kind == "movies" && q.Context.Filters["include_unmatched"] != true {
			match += " visible"
		}
		countFrom := " FROM work_wall_grams CROSS JOIN work_wall_rows w ON w.docid=work_wall_grams.docid WHERE work_wall_grams MATCH ? AND " + where.sql()
		countArgs := append([]any{match}, where.args...)
		if facetOnly {
			countFrom = " FROM work_wall_grams WHERE work_wall_grams MATCH ?"
			countArgs = []any{match}
		}
		if err := tx.QueryRowContext(ctx, "SELECT count(*)"+countFrom, countArgs...).Scan(&page.Total); err != nil {
			return nil, err
		}
		// A common term fills a short page via its existing sort index. Rare
		// terms probe primary keys from FTS; neither needs to order all works.
		if page.Total > 1000 && page.Total > catalogSize/12 {
			from += " AND instr(search_text,?)>0"
			where.args = append(where.args, term)
		} else {
			from = " FROM work_wall_grams CROSS JOIN work_wall_rows w ON w.docid=work_wall_grams.docid WHERE work_wall_grams MATCH ? AND " + where.sql()
			where.args = append([]any{match}, where.args...)
		}
	} else if len(where.clauses) > 1 {
		countSQL := "SELECT count(*)" + from
		if facetOnly {
			var present bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='work_wall_counts')").Scan(&present); err != nil {
				return nil, err
			}
			if present {
				var counted int
				if err := tx.QueryRowContext(ctx, "SELECT coalesce(sum(amount),0) FROM work_wall_counts WHERE token=?", token).Scan(&counted); err != nil {
					return nil, err
				}
				if counted == catalogSize {
					countSQL = "SELECT coalesce(sum(amount),0) FROM work_wall_counts WHERE " + where.sql()
				}
			}
		}
		if err := tx.QueryRowContext(ctx, countSQL, where.args...).Scan(&page.Total); err != nil {
			return nil, err
		}
	}
	offset := (q.Page - 1) * q.PerPage
	if offset < page.Total {
		limit := min(q.PerPage, page.Total-offset)
		fromEnd := page.Total - offset - limit
		reverse := fromEnd < offset
		skip := offset
		if reverse {
			order, err = wallOrder(kind, q.Sort, q.Direction, true)
			if err != nil {
				return nil, err
			}
			skip = fromEnd
		}
		where.args = append(where.args, limit, skip)
		rows, err := tx.QueryContext(ctx, "SELECT (SELECT card FROM work_wall_cards c WHERE c.token=w.token AND c.id=w.id)"+from+" ORDER BY "+order+" LIMIT ? OFFSET ?", where.args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var wire []byte
			if err := rows.Scan(&wire); err != nil {
				return nil, err
			}
			var item WorkWallRow
			if err := json.Unmarshal(wire, &item); err != nil {
				return nil, fmt.Errorf("invalid prepared work card: %w", err)
			}
			page.Items = append(page.Items, item)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if reverse {
			slices.Reverse(page.Items)
		}
	}
	page.HasMore = offset+len(page.Items) < page.Total
	if kind == "movies" {
		rows, err := tx.QueryContext(ctx, "SELECT name FROM work_wall_categories WHERE token=? ORDER BY value LIMIT 500", token)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			page.Categories = append(page.Categories, name)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return page, nil
}
