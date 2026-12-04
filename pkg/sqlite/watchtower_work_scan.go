package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/stashapp/stash/pkg/txn"
)

type fileEvidence struct {
	assetSignature
	Folder string
	Name   string
}

// Keep every associated file. The user's choice of primary viewing copy may
// change independently of the identity and classification of the work.
type assetSignature struct {
	FileID int `db:"file_id"`
	Size   int64
	MD5    string
	SHA256 string
	Oshash string
	Phash  string
	Stamp  string
}

func sceneFileEvidence(ctx context.Context, tx *sqlx.Tx, scene int) ([]fileEvidence, error) {
	var files []fileEvidence
	err := tx.SelectContext(ctx, &files, `SELECT f.id file_id,f.size,CAST(f.mod_time AS TEXT) stamp,d.path folder,f.basename name,
        coalesce(max(CASE WHEN p.type='sha256' THEN hex(p.fingerprint) END),'') sha256,
        coalesce(max(CASE WHEN p.type='md5' THEN hex(p.fingerprint) END),'') md5,
        coalesce(max(CASE WHEN p.type='oshash' THEN hex(p.fingerprint) END),'') oshash,
        coalesce(max(CASE WHEN p.type='phash' THEN hex(p.fingerprint) END),'') phash
        FROM scenes_files sf JOIN files f ON f.id=sf.file_id JOIN folders d ON d.id=f.parent_folder_id
        LEFT JOIN video_files video ON video.file_id=f.id
        LEFT JOIN files_fingerprints p ON p.file_id=f.id AND p.type IN ('sha256','md5','oshash','phash')
        WHERE sf.scene_id=? GROUP BY f.id,sf."primary" ORDER BY coalesce(video.height,0) DESC,coalesce(video.width,0) DESC,sf."primary" DESC,f.id`, scene)
	return files, err
}

func (a assetSignature) matches(b assetSignature, sameScene bool) bool {
	if a.Size != b.Size {
		return false
	}
	if a.SHA256 != "" && b.SHA256 != "" {
		return a.SHA256 == b.SHA256
	}
	if a.MD5 != "" && b.MD5 != "" {
		return a.MD5 == b.MD5
	}
	if a.Oshash != "" && b.Oshash != "" && a.Phash != "" && b.Phash != "" {
		return a.Size > 0 && a.Oshash == b.Oshash && a.Phash == b.Phash
	}
	if !sameScene || a.FileID != b.FileID {
		return false
	}
	if a.Oshash != "" && b.Oshash != "" {
		return a.Oshash == b.Oshash
	}
	return a.Stamp != "" && a.Stamp == b.Stamp
}

func storedAssets(ctx context.Context, tx *sqlx.Tx, work int) (map[int]assetSignature, error) {
	var rows []assetSignature
	err := tx.SelectContext(ctx, &rows, `SELECT file_id,size,sha256,md5,oshash,phash,stamp FROM wt_work_assets WHERE work_id=?`, work)
	result := make(map[int]assetSignature, len(rows))
	for _, a := range rows {
		result[a.FileID] = a
	}
	return result, err
}

func stillSameWork(files []fileEvidence, old map[int]assetSignature) bool {
	if len(old) == 0 && len(files) == 0 {
		return true
	}
	for _, f := range files {
		for _, prev := range old {
			if prev.matches(f.assetSignature, true) {
				return true
			}
		}
	}
	return false
}

func saveAssets(ctx context.Context, tx *sqlx.Tx, work int, files []fileEvidence, previous map[int]assetSignature) error {
	for _, f := range files {
		old, found := previous[f.FileID]
		delete(previous, f.FileID)
		a := f.assetSignature
		if old == a && found {
			continue
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO wt_work_assets(work_id,file_id,size,sha256,md5,oshash,phash,stamp) VALUES(?,?,?,?,?,?,?,?)
            ON CONFLICT(work_id,file_id) DO UPDATE SET size=excluded.size,sha256=excluded.sha256,md5=excluded.md5,oshash=excluded.oshash,phash=excluded.phash,stamp=excluded.stamp`,
			work, a.FileID, a.Size, a.SHA256, a.MD5, a.Oshash, a.Phash, a.Stamp)
		if err != nil {
			return err
		}
	}
	for fileID := range previous {
		if _, err := tx.ExecContext(ctx, `DELETE FROM wt_work_assets WHERE work_id=? AND file_id=?`, work, fileID); err != nil {
			return err
		}
	}
	return nil
}

// Recover a detached classification only when every strong matching signature
// points to one historical work and no existing native scene owns that work.
func detachedWork(ctx context.Context, tx *sqlx.Tx, scene int, files []fileEvidence) (workRecord, error) {
	var w workRecord
	var id int
	for _, f := range files {
		if f.SHA256 == "" && f.MD5 == "" && (f.Oshash == "" || f.Phash == "" || f.Size == 0) {
			continue
		}
		type candidate struct {
			assetSignature
			WorkID int `db:"work_id"`
		}
		var rows []candidate
		err := tx.SelectContext(ctx, &rows, `SELECT work_id,file_id,size,sha256,md5,oshash,phash,stamp FROM wt_work_assets
            WHERE (sha256<>'' AND sha256=? AND size=?) OR (md5<>'' AND md5=? AND size=?)
               OR (oshash<>'' AND phash<>'' AND oshash=? AND phash=? AND size=?)`,
			f.SHA256, f.Size, f.MD5, f.Size, f.Oshash, f.Phash, f.Size)
		if err != nil {
			return w, err
		}
		for _, c := range rows {
			if !c.assetSignature.matches(f.assetSignature, false) {
				continue
			}
			if id != 0 && id != c.WorkID {
				return w, nil
			}
			id = c.WorkID
		}
	}
	if id == 0 {
		return w, nil
	}
	err := tx.GetContext(ctx, &w, "SELECT * FROM wt_work_types WHERE id=? AND scene_id IS NULL", id)
	if errors.Is(err, sql.ErrNoRows) {
		return workRecord{}, nil
	}
	if err != nil {
		return w, err
	}
	// An inventory may not have reached another live matching scene yet.
	// Consult native, indexed fingerprints before attaching a past correction.
	for _, f := range files {
		var collision bool
		err = tx.GetContext(ctx, &collision, `SELECT EXISTS(SELECT 1 FROM files_fingerprints original
           JOIN files_fingerprints matches ON matches.type=original.type AND matches.fingerprint=original.fingerprint
           JOIN files other ON other.id=matches.file_id AND other.size=?
           JOIN scenes_files sf ON sf.file_id=other.id AND sf.scene_id<>?
           WHERE original.file_id=? AND (original.type IN ('sha256','md5') OR
             (original.type='oshash' AND EXISTS(SELECT 1 FROM files_fingerprints p JOIN files_fingerprints p2
               ON p2.file_id=other.id AND p2.type='phash' AND p2.fingerprint=p.fingerprint
               WHERE p.file_id=original.file_id AND p.type='phash'))))`, f.Size, scene, f.FileID)
		if err != nil || collision {
			return workRecord{}, err
		}
	}
	return w, nil
}

var movieURL = regexp.MustCompile(`^https://(?:www\.)?(?:themoviedb\.org/movie/([1-9][0-9]{0,9})(?:-[A-Za-z0-9-]+)?|theporndb\.net/movies/([1-9][0-9]{0,17}|[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}))$`)
var sceneURL = regexp.MustCompile(`^https://(?:www\.)?(?:stashdb\.org|theporndb\.net)/scenes/[0-9A-Fa-f-]+/?$`)
var componentName = regexp.MustCompile(`(?i)\b(?:(?:scene|chapter|part|disc|disk|cd|pt)\s*[-.# ]*\d+|trailer|teaser|sample|behind the scenes)\b`)

func inferSceneWork(ctx context.Context, tx *sqlx.Tx, scene int, files []fileEvidence) (string, string, error) {
	root, err := configuredMovieRoot(ctx, tx)
	if err != nil {
		return "", "", err
	}
	var f fileEvidence
	if len(files) > 0 {
		f = files[0]
	}
	browser, feature := classifyWorkPath(root, f)
	if browser != "" {
		return browser, "", nil
	}
	var info struct {
		Title    string
		Chapter  bool
		Registry bool
	}
	err = tx.GetContext(ctx, &info, `SELECT coalesce(s.title,'') title,
        EXISTS(SELECT 1 FROM groups_scenes g WHERE g.scene_id=s.id AND g.scene_index>0) chapter,
        EXISTS(SELECT 1 FROM scene_stash_ids x WHERE x.scene_id=s.id AND rtrim(lower(x.endpoint),'/')='https://stashdb.org/graphql' AND length(x.stash_id)>0) registry
        FROM scenes s WHERE s.id=?`, scene)
	if err != nil {
		return "", "", err
	}
	var links []string
	if err = tx.SelectContext(ctx, &links, `SELECT url FROM scene_urls WHERE scene_id=? ORDER BY position,url`, scene); err != nil {
		return "", "", err
	}
	films := map[string]string{}
	possibleMovieLink := false
	for _, link := range links {
		low := strings.ToLower(link)
		if strings.Contains(low, "/scenes/") {
			if sceneURL.MatchString(link) || info.Chapter || info.Registry {
				return "scene", "", nil
			}
			return "unclassified", "", nil
		}
		possibleMovieLink = possibleMovieLink || strings.Contains(low, "/movie/") || strings.Contains(low, "/movies/")
		if m := movieURL.FindStringSubmatch(link); m != nil {
			source, id := "tmdb", m[1]
			if id == "" {
				source, id = "theporndb", strings.ToLower(m[2])
			}
			if other := films[source]; other != "" && other != id {
				return "unclassified", "", nil
			}
			films[source] = id
		}
	}
	// A numbered chapter is positively a scene even if it shares the film's
	// group or feature tag. An ambiguous supplier identity is left unresolved.
	if info.Chapter {
		return "scene", "", nil
	}
	if len(films) > 0 {
		for _, s := range []string{"theporndb", "tmdb"} {
			if id := films[s]; id != "" {
				return "movie", s + ":" + id, nil
			}
		}
	}
	component := componentName.MatchString(workWords(info.Title))
	singleFile := len(files) == 1 && f.FileID > 0 && f.Size > 0 && f.Size <= 9999999999999999
	if info.Registry && (component || possibleMovieLink || !feature || !singleFile || !singleOriginalMovie(links)) {
		return "scene", "", nil
	}
	if possibleMovieLink || component {
		return "unclassified", "", nil
	}
	if feature {
		return "movie", "", nil
	}
	var tags []string
	if err = tx.SelectContext(ctx, &tags, `SELECT t.name FROM scenes_tags st JOIN tags t ON t.id=st.tag_id WHERE st.scene_id=?`, scene); err != nil {
		return "", "", err
	}
	for _, tag := range tags {
		switch workWords(tag) {
		case "full movie", "full movies", "full film", "full length movie", "full length film", "full feature", "full feature film", "feature film", "feature length movie", "feature length film":
			return "movie", "", nil
		}
	}
	if name := workWords(info.Title); name != "" && f.FileID != 0 {
		var groups []string
		err = tx.SelectContext(ctx, &groups, `SELECT coalesce(g.name,'') FROM groups_scenes gs JOIN groups g ON g.id=gs.group_id
			JOIN video_files v ON v.file_id=? WHERE gs.scene_id=? AND coalesce(gs.scene_index,0)=0
			AND g.duration>=2400 AND abs(v.duration-g.duration)<=min(120,g.duration*.03)`, f.FileID, scene)
		if err != nil {
			return "", "", err
		}
		for _, group := range groups {
			if name == workWords(group) {
				return "movie", "", nil
			}
		}
	}
	return "unclassified", "", nil
}

func reconcileSceneWork(ctx context.Context, tx *sqlx.Tx, scene int) (workRecord, error) {
	var w workRecord
	files, err := sceneFileEvidence(ctx, tx, scene)
	if err != nil {
		return w, err
	}
	w, err = findWork(ctx, tx, WorkTypeInput{Source: "stash", SourceID: strconv.Itoa(scene)})
	if err != nil {
		return w, err
	}
	var previous map[int]assetSignature
	if w.ID != 0 {
		previous, err = storedAssets(ctx, tx, w.ID)
		if err != nil {
			return w, err
		}
		// A fileless record represents a logical work. Its first native file
		// association fills that placeholder; it cannot displace a prior file.
		if len(previous) > 0 && !stillSameWork(files, previous) {
			if _, err = tx.ExecContext(ctx, `UPDATE wt_work_types SET scene_id=NULL,revision=lower(hex(randomblob(16))) WHERE id=?`, w.ID); err != nil {
				return w, err
			}
			w, previous = workRecord{}, nil
		}
	}
	if w.ID == 0 {
		w, err = detachedWork(ctx, tx, scene, files)
		if err != nil {
			return w, err
		}
		if w.ID == 0 {
			err = tx.GetContext(ctx, &w, `INSERT INTO wt_work_types(scene_id,was_native) SELECT id,1 FROM scenes WHERE id=? RETURNING *`, scene)
		} else {
			previous, err = storedAssets(ctx, tx, w.ID)
			if err == nil {
				err = tx.GetContext(ctx, &w, `UPDATE wt_work_types SET scene_id=?,revision=lower(hex(randomblob(16))) WHERE id=? RETURNING *`, scene, w.ID)
			}
		}
		if err != nil {
			return w, err
		}
	}
	if err = saveAssets(ctx, tx, w.ID, files, previous); err != nil {
		return w, err
	}
	if w.Authority == "unset" || w.Authority == "scan" {
		protected, e := isEditoriallyProtected(ctx, tx, "scene", scene)
		if e != nil || protected {
			return w, e
		}
		kind, edition, e := inferSceneWork(ctx, tx, scene, files)
		if e != nil {
			return w, e
		}
		if err = persistWork(ctx, tx, &w, kind, "scan", edition); err != nil {
			return w, err
		}
	}
	return w, mirrorWork(ctx, tx, w)
}

// ReconcileScannedScene participates in the file handler's write transaction.
func (db *Database) ReconcileScannedScene(ctx context.Context, scene int) error {
	tx, err := getTx(ctx)
	if err != nil {
		return err
	}
	if err = installWorkTypes(ctx, tx); err != nil {
		return err
	}
	_, err = reconcileSceneWork(ctx, tx, scene)
	return err
}

func (db *Database) ReconcileUnchangedVideo(ctx context.Context, file int) error {
	return txn.WithTxn(ctx, db, func(ctx context.Context) error {
		tx, err := getTx(ctx)
		if err != nil {
			return err
		}
		var scenes []int
		if err = tx.SelectContext(ctx, &scenes, `SELECT scene_id FROM scenes_files WHERE file_id=? ORDER BY scene_id`, file); err != nil {
			return err
		}
		for _, id := range scenes {
			if err = db.ReconcileScannedScene(ctx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

type WorkInventoryPage struct {
	After     int            `json:"after"`
	Processed int            `json:"processed"`
	Done      bool           `json:"done"`
	Counts    map[string]int `json:"counts"`
}

func (db *Database) InventoryWorkTypes(ctx context.Context, after, limit int, movieRoot *string) (WorkInventoryPage, error) {
	out := WorkInventoryPage{After: after, Counts: map[string]int{"scene": 0, "movie": 0, "unclassified": 0}}
	if after < 0 || limit < 1 || limit > 500 {
		return out, ErrInvalidWorkType
	}
	err := txn.WithTxn(ctx, db, func(ctx context.Context) error {
		tx, err := getTx(ctx)
		if err != nil {
			return err
		}
		if err = installWorkTypes(ctx, tx); err != nil {
			return err
		}
		if movieRoot != nil {
			root, valid := normalizedWorkPath(*movieRoot)
			if !valid {
				return ErrInvalidWorkType
			}
			current, e := configuredMovieRoot(ctx, tx)
			if e != nil {
				return e
			}
			if root != current {
				if after != 0 {
					return ErrWorkTypeConflict
				}
				if _, err = tx.ExecContext(ctx, `INSERT INTO wt_work_policy(id,movie_root) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET movie_root=excluded.movie_root`, root); err != nil {
					return err
				}
			}
		}
		var ids []int
		if err = tx.SelectContext(ctx, &ids, "SELECT id FROM scenes WHERE id>? ORDER BY id LIMIT ?", after, limit+1); err != nil {
			return err
		}
		out.Done = len(ids) <= limit
		if !out.Done {
			ids = ids[:limit]
		}
		for _, scene := range ids {
			w, err := reconcileSceneWork(ctx, tx, scene)
			if err != nil {
				return err
			}
			out.Counts[w.Kind]++
			out.After = scene
			out.Processed++
		}
		return nil
	})
	return out, err
}
