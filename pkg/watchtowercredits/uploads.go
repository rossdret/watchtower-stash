package watchtowercredits

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"strings"
)

const MaxChunkRows = 200

type UploadSpec struct {
	Scope            string   `json:"scope"`
	Revision         string   `json:"revision"`
	ExpectedRevision string   `json:"expected_revision"`
	Coverage         Coverage `json:"coverage"`
	Total            int      `json:"total"`
}

type UploadRef struct {
	Scope    string `json:"scope"`
	Revision string `json:"revision"`
	UploadID string `json:"upload_id"`
}

type ChunkSpec struct {
	UploadRef
	Offset int `json:"offset"`
}

type UploadReceipt struct {
	Revision   string `json:"revision"`
	UploadID   string `json:"upload_id"`
	NextOffset int    `json:"next_offset"`
	Complete   bool   `json:"complete"`
}

// At most one unfinished upload and one current published receipt per kind and
// performer. Rows and their published metadata share one private generation
// scope. The complete receipt points at it. A pre-upload fork still sees the
// last ordinary v1 snapshot under the canonical scope, if one exists.
const uploadSchema = `
CREATE TABLE IF NOT EXISTS credit_uploads (
  scope TEXT NOT NULL, complete INTEGER NOT NULL, upload_id TEXT NOT NULL UNIQUE,
  revision TEXT NOT NULL, expected_revision TEXT NOT NULL, coverage TEXT NOT NULL,
  total INTEGER NOT NULL, target_owned INTEGER NOT NULL, next_offset INTEGER NOT NULL,
  owned INTEGER NOT NULL, sha_state BLOB NOT NULL,
  PRIMARY KEY(scope, complete)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS credit_upload_chunks (
  upload_id TEXT NOT NULL, offset INTEGER NOT NULL, size INTEGER NOT NULL, digest BLOB NOT NULL,
  PRIMARY KEY(upload_id, offset)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS credit_retired_uploads (
  upload_id TEXT PRIMARY KEY, scope TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS retire_uploads_on_legacy_publish AFTER INSERT ON publications
WHEN EXISTS (SELECT 1 FROM credit_uploads WHERE scope=NEW.scope)
BEGIN
  INSERT INTO credit_retired_uploads(upload_id,scope)
    SELECT upload_id,scope FROM credit_uploads WHERE scope=NEW.scope;
  DELETE FROM credit_uploads WHERE scope=NEW.scope;
END;`

func uploadLayout(kind string) (layout, error) {
	switch kind {
	case "movies":
		return movieLayout, nil
	case "scenes":
		return sceneLayout, nil
	default:
		return layout{}, ErrInvalid
	}
}

type uploadTxn struct {
	*sql.Tx
	layout
	scope       string // qualified publication scope
	active      string // committed revision observed under the write lock
	activeScope string
}

func publicationScope(ctx context.Context, tx *sql.Tx, scope string) (string, error) {
	var hasUploads bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type='table' AND name='credit_uploads')").Scan(&hasUploads)
	if err != nil || !hasUploads {
		return scope, err
	}
	return currentStorageScope(ctx, tx, scope)
}

func currentStorageScope(ctx context.Context, tx *sql.Tx, scope string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, "SELECT upload_id FROM credit_uploads WHERE scope=? AND complete=1", scope).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return scope, nil
	}
	return stageScope(id), err
}

// All changes and receipts share a SQLite IMMEDIATE transaction. A process
// crash can therefore only leave a previously acknowledged prefix or its successor.
func (s Store) writeUpload(ctx context.Context, l layout, scope string, fn func(uploadTxn) (*UploadReceipt, error)) (_ *UploadReceipt, resultErr error) {
	db, err := s.open(true)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer finishTransaction(tx, &resultErr)
	// Under the existing rollback journal, dirty pages fit into a bounded
	// write batch. Readers retain their snapshot until the short commit.
	if _, err := tx.ExecContext(ctx, "PRAGMA cache_spill=OFF"); err != nil {
		return nil, err
	}
	if err := checkSchema(ctx, tx, true); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, uploadSchema); err != nil {
		return nil, err
	}
	u := uploadTxn{Tx: tx, layout: l, scope: l.scopePrefix + scope}
	u.activeScope, err = currentStorageScope(ctx, tx, u.scope)
	if err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, "SELECT revision FROM publications WHERE scope=?", u.activeScope).Scan(&u.active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	receipt, err := fn(u)
	if err != nil {
		return nil, err
	}
	if err := u.collectRetired(ctx); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return receipt, nil
}

func stageScope(id string) string { return "upload:" + id }

func (u uploadTxn) discard(ctx context.Context, complete bool) error {
	_, err := u.ExecContext(ctx, `INSERT INTO credit_retired_uploads(upload_id,scope)
		SELECT upload_id,scope FROM credit_uploads WHERE scope=? AND complete=?`, u.scope, complete)
	if err != nil {
		return err
	}
	_, err = u.ExecContext(ctx, "DELETE FROM credit_uploads WHERE scope=? AND complete=?", u.scope, complete)
	return err
}

// Reclaim at most two upload pages per write. Neither abandoning a stage nor
// activating its replacement performs work proportional to the old filmography.
func (u uploadTxn) collectRetired(ctx context.Context) error {
	var id, scope string
	err := u.QueryRowContext(ctx, "SELECT upload_id,scope FROM credit_retired_uploads ORDER BY rowid LIMIT 1").Scan(&id, &scope)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	l := sceneLayout
	if strings.HasPrefix(scope, movieLayout.scopePrefix) {
		l = movieLayout
	}
	physical := stageScope(id)
	_, err = u.ExecContext(ctx, "DELETE FROM "+l.table+" WHERE scope=? AND ordinal IN (SELECT ordinal FROM "+
		l.table+" WHERE scope=? ORDER BY ordinal LIMIT ?)", physical, physical, 2*MaxChunkRows)
	if err != nil {
		return err
	}
	_, err = u.ExecContext(ctx, `DELETE FROM credit_upload_chunks WHERE upload_id=? AND offset IN
		(SELECT offset FROM credit_upload_chunks WHERE upload_id=? ORDER BY offset LIMIT ?)`, id, id, 2*MaxChunkRows)
	if err != nil {
		return err
	}
	var remaining bool
	err = u.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+l.table+" WHERE scope=?) OR "+
		"EXISTS(SELECT 1 FROM credit_upload_chunks WHERE upload_id=?)", physical, id).Scan(&remaining)
	if err != nil || remaining {
		return err
	}
	if _, err := u.ExecContext(ctx, "DELETE FROM publications WHERE scope=?", physical); err != nil {
		return err
	}
	_, err = u.ExecContext(ctx, "DELETE FROM credit_retired_uploads WHERE upload_id=?", id)
	return err
}

func (s Store) BeginUpload(ctx context.Context, kind string, spec UploadSpec) (*UploadReceipt, error) {
	l, err := uploadLayout(kind)
	if err != nil {
		return nil, err
	}
	count := spec.Coverage.Scenes
	if l == movieLayout {
		count = spec.Coverage.Movies.Count
	}
	if !keyPattern.MatchString(spec.Scope) || !keyPattern.MatchString(spec.Revision) ||
		(spec.ExpectedRevision != "" && !keyPattern.MatchString(spec.ExpectedRevision)) ||
		!validCoverage(spec.Coverage) || count.Total != spec.Total || spec.Total > 2147483647 {
		return nil, ErrInvalid
	}
	coverage, err := json.Marshal(spec.Coverage)
	if err != nil {
		return nil, err
	}
	return s.writeUpload(ctx, l, spec.Scope, func(u uploadTxn) (*UploadReceipt, error) {
		receipt := &UploadReceipt{Revision: spec.Revision}
		if u.active == spec.Revision {
			var saved string
			var owned int
			err := u.QueryRowContext(ctx, `SELECT p.coverage,p.total,p.owned,COALESCE(a.upload_id,'') FROM publications p
				LEFT JOIN credit_uploads a ON a.scope=? AND a.complete=1 AND a.revision=p.revision WHERE p.scope=?`,
				u.scope, u.activeScope).Scan(&saved, &receipt.NextOffset, &owned, &receipt.UploadID)
			if err != nil {
				return nil, err
			}
			if saved != string(coverage) || receipt.NextOffset != spec.Total || owned != count.InLibrary {
				return nil, ErrConflict
			}
			receipt.Complete = true
			return receipt, nil
		}
		if u.active != spec.ExpectedRevision {
			return nil, ErrConflict
		}
		var rev, expected, saved string
		var total int
		err := u.QueryRowContext(ctx, `SELECT upload_id,revision,expected_revision,coverage,total,next_offset
			FROM credit_uploads WHERE scope=? AND complete=0`, u.scope).Scan(&receipt.UploadID, &rev, &expected, &saved, &total, &receipt.NextOffset)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if rev == spec.Revision {
			if expected != spec.ExpectedRevision || saved != string(coverage) || total != spec.Total {
				return nil, ErrConflict
			}
			return receipt, nil
		}
		if l == movieLayout {
			if _, err := u.ExecContext(ctx, movieSchema); err != nil {
				return nil, err
			}
		}
		if err := u.discard(ctx, false); err != nil {
			return nil, err
		}
		var token [32]byte
		if _, err := rand.Read(token[:]); err != nil {
			return nil, err
		}
		receipt.UploadID, receipt.NextOffset = hex.EncodeToString(token[:]), 0
		digest := sha256.New()
		digest.Write(coverage)
		state, err := digest.(encoding.BinaryMarshaler).MarshalBinary()
		if err != nil {
			return nil, err
		}
		_, err = u.ExecContext(ctx, `INSERT INTO credit_uploads(scope,complete,upload_id,revision,expected_revision,
			coverage,total,target_owned,next_offset,owned,sha_state) VALUES(?,0,?,?,?,?,?,?,0,0,?)`,
			u.scope, receipt.UploadID, spec.Revision, spec.ExpectedRevision, string(coverage), spec.Total, count.InLibrary, state)
		return receipt, err
	})
}

func (r UploadRef) valid() bool {
	return keyPattern.MatchString(r.Scope) && keyPattern.MatchString(r.Revision) && keyPattern.MatchString(r.UploadID)
}

type uploadState struct {
	UploadReceipt
	expectedRevision          string
	total, targetOwned, owned int
	shaState                  []byte
}

func (u uploadTxn) lookup(ctx context.Context, ref UploadRef) (uploadState, error) {
	state := uploadState{UploadReceipt: UploadReceipt{Revision: ref.Revision, UploadID: ref.UploadID}}
	err := u.QueryRowContext(ctx, `SELECT complete,expected_revision,total,target_owned,next_offset,owned,sha_state
		FROM credit_uploads WHERE scope=? AND revision=? AND upload_id=?`, u.scope, ref.Revision, ref.UploadID).
		Scan(&state.Complete, &state.expectedRevision, &state.total, &state.targetOwned, &state.NextOffset, &state.owned, &state.shaState)
	if errors.Is(err, sql.ErrNoRows) {
		return state, ErrConflict
	}
	if err != nil {
		return state, err
	}
	if (state.Complete && u.active != ref.Revision) || (!state.Complete && u.active != state.expectedRevision) {
		return state, ErrConflict
	}
	return state, nil
}

func (state uploadState) digest() (hash.Hash, error) {
	digest := sha256.New()
	err := digest.(encoding.BinaryUnmarshaler).UnmarshalBinary(state.shaState)
	return digest, err
}

func (s Store) AppendScenes(ctx context.Context, chunk ChunkSpec, scenes []Scene) (*UploadReceipt, error) {
	return appendCredits(ctx, s, sceneLayout, chunk, scenes)
}

func (s Store) AppendMovies(ctx context.Context, chunk ChunkSpec, movies []Movie) (*UploadReceipt, error) {
	return appendCredits(ctx, s, movieLayout, chunk, movies)
}

func appendCredits[T interface{ row() (creditRow, bool) }](ctx context.Context, s Store, l layout, chunk ChunkSpec, items []T) (*UploadReceipt, error) {
	if !chunk.UploadRef.valid() || chunk.Offset < 0 || len(items) < 1 || len(items) > MaxChunkRows {
		return nil, ErrInvalid
	}
	var payload bytes.Buffer
	encoder := json.NewEncoder(&payload)
	rows := make([]creditRow, 0, len(items))
	owned := 0
	for _, item := range items {
		row, valid := item.row()
		if !valid || !validCredit(row) || !validMembership(row) {
			return nil, ErrInvalid
		}
		rows = append(rows, row)
		if row.owned {
			owned++
		}
		if err := encoder.Encode(item); err != nil {
			return nil, err
		}
	}
	chunkDigest := sha256.Sum256(payload.Bytes())
	return s.writeUpload(ctx, l, chunk.Scope, func(u uploadTxn) (*UploadReceipt, error) {
		state, err := u.lookup(ctx, chunk.UploadRef)
		if err != nil {
			return nil, err
		}
		if chunk.Offset < state.NextOffset {
			var size int
			var saved []byte
			err := u.QueryRowContext(ctx, "SELECT size,digest FROM credit_upload_chunks WHERE upload_id=? AND offset=?",
				chunk.UploadID, chunk.Offset).Scan(&size, &saved)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if size != len(items) || !bytes.Equal(saved, chunkDigest[:]) {
				return nil, ErrConflict
			}
			return &state.UploadReceipt, nil
		}
		if state.Complete || chunk.Offset != state.NextOffset {
			return nil, ErrConflict
		}
		if len(items) > state.total-chunk.Offset || owned > state.targetOwned-state.owned ||
			len(items)-owned > (state.total-state.targetOwned)-(state.NextOffset-state.owned) {
			return nil, ErrInvalid
		}
		insert, err := u.PrepareContext(ctx, "INSERT INTO "+l.table+"(scope,ordinal,id,title,source_status,source_label,"+
			l.detailColumn+",in_library) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(scope,id) DO NOTHING")
		if err != nil {
			return nil, err
		}
		defer insert.Close()
		for i, row := range rows {
			result, err := insert.ExecContext(ctx, stageScope(chunk.UploadID), chunk.Offset+i, row.id, row.title, row.status, row.label, row.dateOrYear, row.owned)
			if err != nil {
				return nil, err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return nil, err
			}
			if affected != 1 {
				return nil, ErrInvalid // duplicate identity in this chunk or an earlier one
			}
		}
		digest, err := state.digest()
		if err != nil {
			return nil, err
		}
		digest.Write(payload.Bytes())
		shaState, err := digest.(encoding.BinaryMarshaler).MarshalBinary()
		if err != nil {
			return nil, err
		}
		state.NextOffset += len(items)
		_, err = u.ExecContext(ctx, "UPDATE credit_uploads SET next_offset=?,owned=?,sha_state=? WHERE upload_id=?",
			state.NextOffset, state.owned+owned, shaState, state.UploadID)
		if err != nil {
			return nil, err
		}
		_, err = u.ExecContext(ctx, "INSERT INTO credit_upload_chunks(upload_id,offset,size,digest) VALUES(?,?,?,?)",
			chunk.UploadID, chunk.Offset, len(items), chunkDigest[:])
		return &state.UploadReceipt, err
	})
}

func (s Store) CommitUpload(ctx context.Context, kind string, ref UploadRef) (*UploadReceipt, error) {
	l, err := uploadLayout(kind)
	if err != nil || !ref.valid() {
		return nil, ErrInvalid
	}
	return s.writeUpload(ctx, l, ref.Scope, func(u uploadTxn) (*UploadReceipt, error) {
		state, err := u.lookup(ctx, ref)
		if err != nil {
			return nil, err
		}
		if state.Complete {
			return &state.UploadReceipt, nil
		}
		if state.NextOffset != state.total || state.owned != state.targetOwned {
			return nil, ErrConflict
		}
		digest, err := state.digest()
		if err != nil {
			return nil, err
		}
		_, err = u.ExecContext(ctx, `INSERT INTO publications(scope,revision,digest,coverage,total,owned)
			SELECT ?,revision,?,coverage,total,owned FROM credit_uploads WHERE upload_id=?`, stageScope(ref.UploadID), digest.Sum(nil), ref.UploadID)
		if err != nil {
			return nil, err
		}
		if err := u.discard(ctx, true); err != nil {
			return nil, err
		}
		if _, err := u.ExecContext(ctx, "UPDATE credit_uploads SET complete=1 WHERE upload_id=?", ref.UploadID); err != nil {
			return nil, err
		}
		state.Complete = true
		return &state.UploadReceipt, nil
	})
}
