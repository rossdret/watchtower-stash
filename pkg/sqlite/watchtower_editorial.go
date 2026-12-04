package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/stashapp/stash/pkg/models"
	"github.com/stashapp/stash/pkg/txn"
)

// Only the interactive mutation resolver sets this intent. Scans, imports,
// scraper jobs and ordinary GraphQL clients use their normal transactions.
type editorialIntentKey struct{}

func WithEditorialIntent(ctx context.Context, kind string) context.Context {
	return context.WithValue(ctx, editorialIntentKey{}, kind)
}

func EditorialIntent(ctx context.Context) string {
	kind, _ := ctx.Value(editorialIntentKey{}).(string)
	return kind
}

var ErrEditorialRecord = errors.New("invalid editorial record")
var ErrEditorialPromotion = errors.New("editorial promotion precondition failed")

// The ordinary publication and the conditional save share the same native
// identity inputs. The writer holds SQLite's write transaction for the claim
// check, metadata update and receipt, so a competing human Save wins intact.
func checkPromotionIdentity(ctx context.Context, tx *sqlx.Tx, id int, claim string) error {
	source, foreign, ok := strings.Cut(claim, ":")
	if !ok || (source != "stashdb" && source != "theporndb") || foreign == "" || id <= 0 {
		return ErrEditorialPromotion
	}
	const sql = nativeDiscoveryCandidates + ` SELECT
		EXISTS(SELECT 1 FROM candidates WHERE performer_id=? AND claim=?) AND
		NOT EXISTS(SELECT 1 FROM candidates WHERE performer_id<>? AND claim=?) AND
		NOT EXISTS(SELECT 1 FROM candidates WHERE performer_id=? AND claim<>? AND substr(claim,1,?)=?)`
	var valid bool
	if err := tx.GetContext(ctx, &valid, sql, id, claim, id, claim, id, claim, len(source)+1, source+":"); err != nil {
		return err
	}
	if !valid {
		return ErrEditorialPromotion
	}
	return nil
}

func CheckEditorialPromotion(ctx context.Context, id int, claim string) error {
	tx, err := getTx(ctx)
	if err != nil {
		return err
	}
	claimed, err := isEditoriallyProtected(ctx, tx, "performer", id)
	if err != nil {
		return err
	}
	if claimed || EditorialIntent(ctx) != "performer" {
		return ErrEditorialPromotion
	}
	return checkPromotionIdentity(ctx, tx, id, claim)
}

func RecordEditorialPromotion(ctx context.Context, id int, claim string) error {
	tx, err := getTx(ctx)
	if err != nil {
		return err
	}
	// Reject a patch that removed/changed the very identity being promoted.
	if err = checkPromotionIdentity(ctx, tx, id, claim); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS wt_editorial_promotions(
		performer_id INTEGER PRIMARY KEY REFERENCES performers(id) ON DELETE CASCADE,
		claim TEXT NOT NULL,revision INTEGER NOT NULL)`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO wt_editorial_claims(kind,record_id) VALUES('performer',?) ON CONFLICT DO NOTHING", id); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO wt_editorial_promotions(performer_id,claim,revision)
		SELECT record_id,?,revision FROM wt_editorial_claims WHERE kind='performer' AND record_id=?`, claim, id)
	return err
}

type EditorialRecord struct {
	Kind string `json:"kind"`
	ID   int    `json:"id"`
}

type editorialOwner struct {
	kind, table, columns, operational string
}

var editorialOwners = []editorialOwner{
	{"scene", "scenes", "title,details,date,date_precision,studio_id,code,director,cover_blob", "resume_time,play_duration,rating,organized"},
	{"performer", "performers", "name,disambiguation,gender,birthdate,birthdate_precision,ethnicity,country,eye_color,height,measurements,fake_tits,tattoos,piercings,details,death_date,death_date_precision,hair_color,weight,penis_length,circumcised,career_start,career_start_precision,career_end,career_end_precision,image_blob", "rating,favorite,ignore_auto_tag"},
	{"group", "groups", "name,aliases,duration,date,date_precision,studio_id,director,description,front_image_blob,back_image_blob", "rating"},
	{"studio", "studios", "name,parent_id,details,image_blob", "rating,favorite,ignore_auto_tag,organized"},
}

func editorialTable(kind string) string {
	for _, owner := range editorialOwners {
		if owner.kind == kind {
			return owner.table
		}
	}
	return ""
}

func editorialInstalled(ctx context.Context, tx *sqlx.Tx) (bool, error) {
	var installed bool
	err := tx.GetContext(ctx, &installed, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='wt_editorial_claims')")
	return installed, err
}

// The authority row exists only inside the active manual transaction. SQLite
// serializes writers, so another connection never observes it. The deferred FK
// also prevents a commit if a future transaction path forgets to remove it.
func ensureEditorial(ctx context.Context, tx *sqlx.Tx) error {
	if installed, err := editorialInstalled(ctx, tx); err != nil || installed {
		return err
	}
	var schema strings.Builder
	schema.WriteString(`CREATE TABLE wt_editorial_claims(kind TEXT NOT NULL,record_id INTEGER NOT NULL,revision INTEGER NOT NULL DEFAULT 1,PRIMARY KEY(kind,record_id)) WITHOUT ROWID;
CREATE TABLE wt_editorial_no_commit(id INTEGER PRIMARY KEY);
CREATE TABLE wt_editorial_manual(kind TEXT PRIMARY KEY,permit INTEGER NOT NULL DEFAULT 1 REFERENCES wt_editorial_no_commit(id) DEFERRABLE INITIALLY DEFERRED) WITHOUT ROWID;
`)
	trigger := func(name, timing, event, table, condition, body string) {
		fmt.Fprintf(&schema, "CREATE TRIGGER wt_editorial_%s %s %s ON %s WHEN %s BEGIN %s; END;\n", name, timing, event, table, condition, body)
	}
	const automated = "NOT EXISTS(SELECT 1 FROM wt_editorial_manual)"
	claimed := func(kind, id string) string {
		return "EXISTS(SELECT 1 FROM wt_editorial_claims WHERE kind='" + kind + "' AND record_id=" + id + ")"
	}
	human := func(kind string) string { return "EXISTS(SELECT 1 FROM wt_editorial_manual WHERE kind='" + kind + "')" }
	claim := func(kind, id string) string {
		return "INSERT INTO wt_editorial_claims(kind,record_id) VALUES ('" + kind + "'," + id + ") ON CONFLICT(kind,record_id) DO UPDATE SET revision=revision+1"
	}

	for _, o := range editorialOwners {
		cols := strings.Split(o.columns, ",")
		changed := make([]string, 0, len(cols))
		for _, col := range cols {
			changed = append(changed, "OLD."+col+" IS NOT NEW."+col)
		}
		condition := automated + " AND " + claimed(o.kind, "OLD.id")
		// Importers may submit full row updates. Keep mutable preferences
		// and playback activity even when that same statement proposes a
		// conflicting title, date, photo or other protected field.
		var assignments, operationalChanges []string
		for _, col := range strings.Split(o.operational, ",") {
			assignments = append(assignments, col+"=NEW."+col)
			operationalChanges = append(operationalChanges, "OLD."+col+" IS NOT NEW."+col)
		}
		block := "UPDATE " + o.table + " SET " + strings.Join(assignments, ",") + ",updated_at=NEW.updated_at WHERE id=OLD.id AND (" + strings.Join(operationalChanges, " OR ") + "); SELECT RAISE(IGNORE)"
		event := "UPDATE OF " + o.columns
		trigger(o.kind+"_update", "BEFORE", event, o.table, condition+" AND ("+strings.Join(changed, " OR ")+")", block)
		trigger(o.kind+"_protect", "AFTER", event, o.table, human(o.kind), claim(o.kind, "NEW.id"))
		// INSERT OR REPLACE need not fire delete triggers in SQLite. Guard
		// explicit ID replacement as well as the ordinary update path.
		trigger(o.kind+"_replace", "BEFORE", "INSERT", o.table, automated+" AND "+claimed(o.kind, "NEW.id"), "SELECT RAISE(ABORT,'manually maintained library record')")
		trigger(o.kind+"_create", "AFTER", "INSERT", o.table, human(o.kind), claim(o.kind, "NEW.id"))
		trigger(o.kind+"_delete", "BEFORE", "DELETE", o.table, condition, "SELECT RAISE(ABORT,'manually maintained library record')")
		trigger(o.kind+"_forget", "AFTER", "DELETE", o.table, claimed(o.kind, "OLD.id"), "DELETE FROM wt_editorial_claims WHERE kind='"+o.kind+"' AND record_id=OLD.id")
	}

	// Membership is owned by the work. Locking a performer profile must still
	// allow a newly imported movie to credit that performer.
	type relation struct{ table, kind, id string }
	relations := []relation{
		{"performers_scenes", "scene", "%.scene_id"}, {"scenes_tags", "scene", "%.scene_id"}, {"scenes_galleries", "scene", "%.scene_id"},
		{"scene_urls", "scene", "%.scene_id"}, {"scene_stash_ids", "scene", "%.scene_id"}, {"scene_custom_fields", "scene", "%.scene_id"},
		{"groups_scenes", "scene", "%.scene_id"}, {"groups_scenes", "group", "%.group_id"},
		{"scene_markers", "scene", "%.scene_id"}, {"scene_markers_tags", "scene", "(SELECT scene_id FROM scene_markers WHERE id=%.scene_marker_id)"},
		{"performer_aliases", "performer", "%.performer_id"}, {"performer_urls", "performer", "%.performer_id"}, {"performer_stash_ids", "performer", "%.performer_id"},
		{"performers_tags", "performer", "%.performer_id"}, {"performer_custom_fields", "performer", "%.performer_id"},
		{"group_urls", "group", "%.group_id"}, {"groups_tags", "group", "%.group_id"}, {"group_custom_fields", "group", "%.group_id"},
		{"groups_relations", "group", "%.containing_id"}, {"groups_relations", "group", "%.sub_id"},
		{"studio_aliases", "studio", "%.studio_id"}, {"studio_urls", "studio", "%.studio_id"}, {"studio_stash_ids", "studio", "%.studio_id"},
		{"studios_tags", "studio", "%.studio_id"}, {"studio_custom_fields", "studio", "%.studio_id"},
	}
	for index, rel := range relations {
		oldID := strings.ReplaceAll(rel.id, "%", "OLD")
		newID := strings.ReplaceAll(rel.id, "%", "NEW")
		for _, event := range []string{"INSERT", "DELETE", "UPDATE"} {
			id := newID
			if event == "DELETE" {
				id = oldID
			}
			guard := claimed(rel.kind, id)
			if event == "UPDATE" {
				guard = "(" + guard + " OR " + claimed(rel.kind, oldID) + ")"
			}
			name := fmt.Sprintf("rel_%d_%s", index, strings.ToLower(event))
			block := "SELECT RAISE(IGNORE)"
			if rel.table == "scene_markers" {
				// A marker has its own ID. An ignored INSERT must never return a
				// stale last_insert_rowid to a caller creating dependent tag links.
				block = "SELECT RAISE(ABORT,'manually maintained scene markers')"
			}
			trigger(name, "BEFORE", event, rel.table, automated+" AND "+guard, block)
			trigger(name+"_protect", "AFTER", event, rel.table, human(rel.kind)+" AND "+id+" IS NOT NULL", claim(rel.kind, id))
		}
	}
	_, err := tx.ExecContext(ctx, schema.String())
	return err
}

// Ignore automated artwork replacements before writing a new content-addressed
// blob (including a filesystem blob that would otherwise become orphaned).
func (qb *blobJoinQueryBuilder) editorialImageProtected(ctx context.Context, id int) (bool, error) {
	if EditorialIntent(ctx) != "" {
		return false, nil
	}
	for _, o := range editorialOwners {
		if o.table == qb.joinTable {
			tx, err := getTx(ctx)
			if err != nil {
				return false, err
			}
			return isEditoriallyProtected(ctx, tx, o.kind, id)
		}
	}
	return false, nil
}

func isEditoriallyProtected(ctx context.Context, tx *sqlx.Tx, kind string, id int) (bool, error) {
	exists, err := editorialInstalled(ctx, tx)
	if err != nil || !exists {
		return false, err
	}
	var protected bool
	err = tx.GetContext(ctx, &protected, "SELECT EXISTS(SELECT 1 FROM wt_editorial_claims WHERE kind=? AND record_id=?)", kind, id)
	return protected, err
}

type EditorialStatus struct {
	Protected         bool   `json:"protected"`
	Revision          int64  `json:"revision"`
	PromotedFrom      string `json:"promoted_from,omitempty"`
	PromotionRevision int64  `json:"promotion_revision,omitempty"`
}

// Only the GraphQL bulk read model includes this engine-owned fact. It is
// not persisted as a Stash custom field or exported as editable metadata.
func (s *customFieldsStore) projectEditorialRevisions(ctx context.Context, ids []int, fields []models.CustomFieldMap) error {
	kind := strings.TrimSuffix(s.table.GetTable(), "_custom_fields")
	if editorialTable(kind) == "" || len(ids) == 0 {
		return nil
	}
	const key = "watchtower_editorial_revision"
	for _, entry := range fields {
		delete(entry, key)
	}
	db, err := getDBReader(ctx)
	if err != nil {
		return err
	}
	var installed bool
	if err = db.GetContext(ctx, &installed, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='wt_editorial_claims')"); err != nil || !installed {
		return err
	}
	query, args, err := sqlx.In("SELECT record_id,revision FROM wt_editorial_claims WHERE kind=? AND record_id IN (?)", kind, ids)
	if err != nil {
		return err
	}
	var entries []struct {
		ID       int   `db:"record_id"`
		Revision int64 `db:"revision"`
	}
	if err = db.SelectContext(ctx, &entries, query, args...); err != nil {
		return err
	}
	revisions := make(map[int]int64, len(entries))
	for _, entry := range entries {
		revisions[entry.ID] = entry.Revision
	}
	for i, id := range ids {
		if revision, ok := revisions[id]; ok {
			fields[i][key] = revision
		}
	}
	return nil
}

func (db *Database) EditorialRecord(ctx context.Context, record EditorialRecord, protect bool) (EditorialStatus, error) {
	return db.updateEditorialRecord(ctx, record, protect, false)
}

func (db *Database) ReleaseEditorialRecord(ctx context.Context, record EditorialRecord) (EditorialStatus, error) {
	return db.updateEditorialRecord(ctx, record, false, true)
}

func (db *Database) updateEditorialRecord(ctx context.Context, record EditorialRecord, protect, release bool) (EditorialStatus, error) {
	table := editorialTable(record.Kind)
	if table == "" || record.ID <= 0 {
		return EditorialStatus{}, ErrEditorialRecord
	}
	var status EditorialStatus
	run := func(ctx context.Context) error {
		tx, err := getTx(ctx)
		if err != nil {
			return err
		}
		var exists bool
		if err = tx.GetContext(ctx, &exists, "SELECT EXISTS(SELECT 1 FROM "+table+" WHERE id=?)", record.ID); err != nil {
			return err
		}
		if !exists {
			return sql.ErrNoRows
		}
		if protect {
			if err = ensureEditorial(ctx, tx); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO wt_editorial_claims(kind,record_id) VALUES(?,?) ON CONFLICT DO NOTHING", record.Kind, record.ID); err != nil {
				return err
			}
		}
		installed, err := editorialInstalled(ctx, tx)
		if err != nil || !installed {
			return err
		}
		if release {
			if _, err = tx.ExecContext(ctx, "DELETE FROM wt_editorial_claims WHERE kind=? AND record_id=?", record.Kind, record.ID); err != nil {
				return err
			}
			if record.Kind == "performer" {
				var receipts bool
				if err = tx.GetContext(ctx, &receipts, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='wt_editorial_promotions' AND type='table')"); err != nil {
					return err
				}
				if receipts {
					_, err = tx.ExecContext(ctx, "DELETE FROM wt_editorial_promotions WHERE performer_id=?", record.ID)
				}
			}
			return err
		}
		err = tx.GetContext(ctx, &status.Revision, "SELECT coalesce((SELECT revision FROM wt_editorial_claims WHERE kind=? AND record_id=?),0)", record.Kind, record.ID)
		status.Protected = status.Revision > 0
		if err == nil && status.Protected && record.Kind == "performer" {
			var receipts bool
			if err = tx.GetContext(ctx, &receipts, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='wt_editorial_promotions' AND type='table')"); err == nil && receipts {
				err = tx.QueryRowxContext(ctx, "SELECT claim,revision FROM wt_editorial_promotions WHERE performer_id=?", record.ID).Scan(&status.PromotedFrom, &status.PromotionRevision)
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
			}
		}
		return err
	}
	var err error
	if protect || release {
		err = txn.WithTxn(ctx, db, run)
	} else {
		err = txn.WithReadTxn(ctx, db, run)
	}
	return status, err
}
