package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"

	"github.com/jmoiron/sqlx"
	"github.com/stashapp/stash/pkg/models"
	"github.com/stashapp/stash/pkg/txn"
)

var (
	ErrInvalidWorkType  = errors.New("invalid work type or identity")
	ErrWorkTypeConflict = errors.New("work classification changed")
	workIdentity        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,159}$`)
)

type WorkTypeInput struct {
	Source    string `json:"source"`
	SourceID  string `json:"source_id"`
	SceneID   string `json:"scene_id,omitempty"`
	WorkType  string `json:"work_type,omitempty"`
	Authority string `json:"authority,omitempty"`
	EditionID string `json:"edition_id,omitempty"`
	Revision  string `json:"revision,omitempty"`
}

func (q WorkTypeInput) valid(write bool) bool {
	switch q.Source {
	case "stash", "iptv", "whisparr", "browser":
	default:
		return false
	}
	if !workIdentity.MatchString(q.SourceID) {
		return false
	}
	if q.SceneID != "" && !nativeWorkID(q.SceneID) {
		return false
	}
	if q.Source != "stash" && q.SceneID != "" && q.Authority != "intake" {
		return false
	}
	if q.Source == "stash" && (!nativeWorkID(q.SourceID) || (q.SceneID != "" && q.SceneID != q.SourceID)) {
		return false
	}
	if !write {
		return q.WorkType == "" && q.Authority == "" && q.EditionID == "" && q.Revision == "" && q.SceneID == ""
	}
	if q.WorkType != "scene" && q.WorkType != "movie" && q.WorkType != "unclassified" {
		return false
	}
	if q.EditionID != "" && (q.WorkType != "movie" || !workIdentity.MatchString(q.EditionID)) {
		return false
	}
	return (q.Authority == "manual" && q.Revision != "" || q.Authority == "intake") && len(q.Revision) <= 32
}

func nativeWorkID(id string) bool {
	n, err := strconv.Atoi(id)
	return err == nil && n > 0 && strconv.Itoa(n) == id
}

// Installed inside the first classification write transaction. An ordinary read
// of a v85 library never installs tables or changes user_version.
const workTypeSchema = `
CREATE TABLE IF NOT EXISTS wt_work_types (
    id INTEGER PRIMARY KEY,
    scene_id INTEGER UNIQUE REFERENCES scenes(id) ON DELETE SET NULL,
    work_type TEXT NOT NULL DEFAULT 'unclassified',
    authority TEXT NOT NULL DEFAULT 'unset',
    edition TEXT NOT NULL DEFAULT '',
    revision TEXT NOT NULL DEFAULT (lower(hex(randomblob(16)))),
    was_native INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS wt_work_assets (
    work_id INTEGER NOT NULL REFERENCES wt_work_types(id) ON DELETE CASCADE,
    file_id INTEGER NOT NULL, size INTEGER NOT NULL, md5 TEXT NOT NULL, sha256 TEXT NOT NULL,
    oshash TEXT NOT NULL, phash TEXT NOT NULL, stamp TEXT NOT NULL,
    PRIMARY KEY(work_id,file_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS wt_work_asset_md5 ON wt_work_assets(md5,size) WHERE md5<>'';
CREATE INDEX IF NOT EXISTS wt_work_asset_sha256 ON wt_work_assets(sha256,size) WHERE sha256<>'';
CREATE INDEX IF NOT EXISTS wt_work_asset_sample ON wt_work_assets(oshash,phash,size) WHERE oshash<>'' AND phash<>'';
CREATE TABLE IF NOT EXISTS wt_work_policy (
    id INTEGER PRIMARY KEY CHECK(id=1),
    movie_root TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS wt_work_sources (
    source TEXT NOT NULL, source_id TEXT NOT NULL,
    work_id INTEGER NOT NULL REFERENCES wt_work_types(id),
    PRIMARY KEY(source, source_id)
) WITHOUT ROWID;`

type workRecord struct {
	ID        int
	Scene     sql.NullInt64 `db:"scene_id"`
	Kind      string        `db:"work_type"`
	Authority string
	Edition   string
	Revision  string
	WasNative bool `db:"was_native"`
}

func installWorkTypes(ctx context.Context, tx *sqlx.Tx) error {
	var exists bool
	if err := tx.GetContext(ctx, &exists, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='wt_work_policy' AND type='table')"); err != nil || exists {
		return err
	}
	_, err := tx.ExecContext(ctx, workTypeSchema)
	return err
}

func findWork(ctx context.Context, tx *sqlx.Tx, q WorkTypeInput) (workRecord, error) {
	var w workRecord
	var err error
	if q.Source == "stash" {
		err = tx.GetContext(ctx, &w, "SELECT * FROM wt_work_types WHERE scene_id=?", q.SourceID)
	} else {
		err = tx.GetContext(ctx, &w, "SELECT w.* FROM wt_work_sources s JOIN wt_work_types w ON w.id=s.work_id WHERE s.source=? AND s.source_id=?", q.Source, q.SourceID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return w, nil
	}
	return w, err
}

func (w workRecord) result(q WorkTypeInput) WorkTypeInput {
	q.WorkType, q.Authority, q.EditionID, q.Revision = w.Kind, w.Authority, w.Edition, w.Revision
	q.SceneID = ""
	if w.Scene.Valid {
		q.SceneID = strconv.FormatInt(w.Scene.Int64, 10)
	}
	if w.ID == 0 {
		q.WorkType, q.Authority, q.Revision = "unclassified", "unset", "0"
		if q.Source == "stash" {
			q.SceneID = q.SourceID
		}
	}
	return q
}

func (db *Database) ReadWorkType(ctx context.Context, q WorkTypeInput) (WorkTypeInput, error) {
	if !q.valid(false) {
		return q, ErrInvalidWorkType
	}
	var w workRecord
	err := txn.WithReadTxn(ctx, db, func(ctx context.Context) error {
		tx, err := getTx(ctx)
		if err != nil {
			return err
		}
		if q.Source == "stash" {
			var id int
			if err = tx.GetContext(ctx, &id, `SELECT id FROM scenes WHERE id=?`, q.SourceID); err != nil {
				return err
			}
		}
		var exists bool
		if err = tx.GetContext(ctx, &exists, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='wt_work_types' AND type='table')"); err != nil || !exists {
			return err
		}
		w, err = findWork(ctx, tx, q)
		return err
	})
	return w.result(q), err
}

func persistWork(ctx context.Context, tx *sqlx.Tx, w *workRecord, kind, authority, edition string) error {
	if w.Kind == kind && w.Authority == authority && w.Edition == edition {
		return nil
	}
	err := tx.GetContext(ctx, &w.Revision, `UPDATE wt_work_types SET work_type=?,authority=?,edition=?,revision=lower(hex(randomblob(16))) WHERE id=? RETURNING revision`, kind, authority, edition, w.ID)
	if err == nil {
		w.Kind, w.Authority, w.Edition = kind, authority, edition
	}
	return err
}

func mirrorWork(ctx context.Context, tx *sqlx.Tx, w workRecord) error {
	if !w.Scene.Valid {
		return nil
	}
	const set = `INSERT INTO scene_custom_fields(scene_id,field,value) VALUES (?, 'watchtower_work_type',?),(?,'watchtower_work_type_authority',?)
        ON CONFLICT(scene_id,field) DO UPDATE SET value=excluded.value WHERE value<>excluded.value`
	if _, err := tx.ExecContext(ctx, set, w.Scene.Int64, w.Kind, w.Scene.Int64, w.Authority); err != nil {
		return err
	}
	if w.Edition == "" {
		_, err := tx.ExecContext(ctx, `DELETE FROM scene_custom_fields WHERE scene_id=? AND field='watchtower_edition_id'`, w.Scene.Int64)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO scene_custom_fields(scene_id,field,value) VALUES (?,'watchtower_edition_id',?)
        ON CONFLICT(scene_id,field) DO UPDATE SET value=excluded.value WHERE value<>excluded.value`, w.Scene.Int64, w.Edition)
	return err
}

// Preserve reserved mirrors when a normal Stash bulk edit, scraper or metadata
// import replaces an entire scene's custom fields.
func (s *SceneStore) SetCustomFields(ctx context.Context, id int, fields models.CustomFieldsInput) error {
	if err := s.customFieldsStore.SetCustomFields(ctx, id, fields); err != nil {
		return err
	}
	tx, err := getTx(ctx)
	if err != nil {
		return err
	}
	var installed bool
	if err = tx.GetContext(ctx, &installed, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='wt_work_types' AND type='table')"); err != nil || !installed {
		return err
	}
	w, err := findWork(ctx, tx, WorkTypeInput{Source: "stash", SourceID: strconv.Itoa(id)})
	if err != nil || w.ID == 0 {
		return err
	}
	return mirrorWork(ctx, tx, w)
}

func (db *Database) SetWorkType(ctx context.Context, q WorkTypeInput) (WorkTypeInput, error) {
	if !q.valid(true) {
		return WorkTypeInput{}, ErrInvalidWorkType
	}
	var result WorkTypeInput
	err := txn.WithTxn(ctx, db, func(ctx context.Context) error {
		tx, err := getTx(ctx)
		if err != nil {
			return err
		}
		if err = installWorkTypes(ctx, tx); err != nil {
			return err
		}
		old, err := findWork(ctx, tx, q)
		if err != nil {
			return err
		}
		if q.Revision != "" && old.result(q).Revision != q.Revision {
			return ErrWorkTypeConflict
		}
		if intakeConflict(old, q) && (q.Revision == "" || q.SceneID != "" || old.WasNative) {
			return ErrWorkTypeConflict
		}
		native := q.SceneID
		if q.Source == "stash" {
			native = q.SourceID
		}
		w := old
		if native != "" {
			sceneID, _ := strconv.Atoi(native)
			w, err = reconcileSceneWork(ctx, tx, sceneID)
			if err != nil {
				return err
			}
			if q.Source == "stash" && old.ID != 0 && old.ID != w.ID {
				return ErrWorkTypeConflict
			}
			if q.Source != "stash" && old.ID != 0 && old.ID != w.ID {
				// A previously bound asset is never silently rebound on a replay.
				if old.WasNative {
					return ErrWorkTypeConflict
				}
				if old.Authority == "manual" {
					if w.Authority == "manual" && (w.Kind != old.Kind || w.Edition != old.Edition) {
						return ErrWorkTypeConflict
					}
					if err = persistWork(ctx, tx, &w, old.Kind, old.Authority, old.Edition); err != nil {
						return err
					}
				}
				if _, err = tx.ExecContext(ctx, `UPDATE wt_work_sources SET work_id=? WHERE work_id=?`, w.ID, old.ID); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, `DELETE FROM wt_work_types WHERE id=?`, old.ID); err != nil {
					return err
				}
			}
		}
		if w.ID == 0 {
			if err = tx.GetContext(ctx, &w, `INSERT INTO wt_work_types DEFAULT VALUES RETURNING *`); err != nil {
				return err
			}
		}
		if q.Source != "stash" {
			if _, err = tx.ExecContext(ctx, `INSERT INTO wt_work_sources(source,source_id,work_id) VALUES(?,?,?) ON CONFLICT(source,source_id) DO NOTHING`, q.Source, q.SourceID, w.ID); err != nil {
				return err
			}
		}
		protected := false
		if w.Scene.Valid && EditorialIntent(ctx) != "scene" {
			protected, err = isEditoriallyProtected(ctx, tx, "scene", int(w.Scene.Int64))
			if err != nil {
				return err
			}
		}
		if protected && q.Authority == "manual" {
			return ErrWorkTypeConflict
		}
		if !protected && (q.Authority == "manual" || w.Authority != "manual") {
			if intakeConflict(w, q) && (q.Revision == "" || w.WasNative) {
				return ErrWorkTypeConflict
			}
			edition := q.EditionID
			if edition == "" && q.Authority == "intake" && w.Kind == q.WorkType {
				edition = w.Edition
			}
			if err = persistWork(ctx, tx, &w, q.WorkType, q.Authority, edition); err != nil {
				return err
			}
		}
		result = w.result(q)
		return mirrorWork(ctx, tx, w)
	})
	return result, err
}

func intakeConflict(w workRecord, q WorkTypeInput) bool {
	return q.Authority == "intake" && w.Authority == "intake" && w.Kind != "unclassified" &&
		(q.WorkType != w.Kind || q.EditionID != "" && w.Edition != "" && q.EditionID != w.Edition)
}
