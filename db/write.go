package db

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
)

// All file writers lock the owner first. READ COMMITTED ensures the reference
// check after locking a shared content row includes concurrent commits.
type Write struct {
	Tree
	ctx      context.Context
	tx       *sql.Tx
	released map[string]bool
	quota    int64
}

func Update(ctx context.Context, uid, quota int64, fn func(*Write) error) error {
	tx, err := DBConn().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	if err = tx.QueryRowContext(ctx, "SELECT id FROM tbl_user WHERE id=? AND status=0 FOR UPDATE", uid).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidCredentials
		}
		return err
	}
	w := &Write{Tree: Tree{User: uid, q: tx}, ctx: ctx, tx: tx, released: make(map[string]bool), quota: quota}
	if err = fn(w); err != nil {
		return err
	}
	if w.quota > 0 {
		var used int64
		if err = tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(file_size),0) FROM tbl_user_file WHERE user_id=? AND status=0", uid).Scan(&used); err != nil {
			return err
		}
		if used > quota {
			return ErrQuota
		}
	}
	for _, hash := range slices.Sorted(maps.Keys(w.released)) {
		if err = w.release(hash); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (w *Write) exec(q string, a ...any) (sql.Result, error) { return w.tx.ExecContext(w.ctx, q, a...) }
func (w *Write) touch(parent int64) error {
	if parent == 0 {
		return nil
	}
	_, err := w.exec("UPDATE tbl_entry SET modified=CURRENT_TIMESTAMP(6) WHERE user_id=? AND id=?", w.User, parent)
	return err
}

// Adopt a new object or link a previously verified one (empty Addr).
func (w *Write) Content(f StoredFile) error {
	if f.Addr != "" {
		_, err := w.exec(`INSERT INTO tbl_file(file_sha,file_size,file_addr,status) VALUES(?,?,?,1)
    ON DUPLICATE KEY UPDATE file_sha=file_sha`, f.Hash, f.Size, f.Addr)
		if err != nil {
			return err
		}
	}
	var addr string
	var size int64
	if err := w.tx.QueryRowContext(w.ctx, "SELECT file_addr,file_size FROM tbl_file WHERE file_sha=? AND status=1 FOR UPDATE", f.Hash).Scan(&addr, &size); err != nil {
		return err
	}
	if size != f.Size {
		return ErrConflict
	}
	if f.Addr == addr {
		_, err := w.exec("DELETE FROM tbl_object_gc WHERE addr=?", addr)
		return err
	}
	return nil
}

func (w *Write) release(hash string) error {
	var addr string
	if err := w.tx.QueryRowContext(w.ctx, "SELECT file_addr FROM tbl_file WHERE file_sha=? FOR UPDATE", hash).Scan(&addr); err != nil {
		return err
	}
	var used bool
	if err := w.tx.QueryRowContext(w.ctx, "SELECT EXISTS(SELECT 1 FROM tbl_user_file WHERE file_sha256=?)", hash).Scan(&used); err != nil || used {
		return err
	}
	if _, err := w.exec("DELETE FROM tbl_file WHERE file_sha=?", hash); err != nil {
		return err
	}
	_, err := w.exec("INSERT INTO tbl_object_gc(addr,file_sha,due) VALUES(?,?,'1970-01-01') ON DUPLICATE KEY UPDATE due='1970-01-01'", addr, hash)
	return err
}

func (w *Write) NewFile(display string, f StoredFile) (int64, error) {
	result, err := w.exec("INSERT INTO tbl_user_file(user_id,file_sha256,file_size,file_name) VALUES(?,?,?,?)", w.User, f.Hash, f.Size, display)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}
func (w *Write) Bind(parent int64, name string, id int64) (int64, error) {
	result, err := w.exec("INSERT INTO tbl_entry(user_id,parent_id,name,user_file_id) VALUES(?,?,?,NULLIF(?,0))", w.User, parent, name, id)
	if err != nil {
		return 0, err
	}
	if err = w.touch(parent); err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (w *Write) Put(parent int64, name string, old Entry, f StoredFile) error {
	if old.ID != 0 && old.Dir() {
		return ErrConflict
	}
	if err := w.Content(f); err != nil {
		return err
	}
	if old.ID == 0 {
		id, err := w.NewFile(name, f)
		if err != nil {
			return err
		}
		_, err = w.Bind(parent, name, id)
		return err
	}
	if old.Hash == f.Hash {
		return nil
	}
	w.released[old.Hash] = true
	_, err := w.exec("UPDATE tbl_user_file SET file_sha256=?,file_size=? WHERE user_id=? AND id=?", f.Hash, f.Size, w.User, old.FileID)
	return err
}

// Visit only actual descendants, with a hard cap even for broad trees.
type item struct {
	Entry
	depth int
}

func (w *Write) subtree(root Entry, shallow bool) ([]item, error) {
	list := []item{{root, 0}}
	for i := 0; !shallow && i < len(list); i++ {
		a := list[i]
		if !a.Dir() {
			continue
		}
		if a.depth >= MaxDepth {
			return nil, ErrLimit
		}
		kids, err := w.Children(w.ctx, a.ID, MaxEntries-len(list))
		if err != nil {
			return nil, err
		}
		for _, e := range kids {
			list = append(list, item{e, a.depth + 1})
		}
	}
	return list, nil
}
func (w *Write) Delete(root Entry) error {
	if root.ID == 0 {
		return os.ErrPermission
	}
	items, err := w.subtree(root, false)
	if err != nil {
		return err
	}
	for i := len(items) - 1; i >= 0; i-- {
		e := items[i]
		if e.Dir() {
			_, err = w.exec("DELETE FROM tbl_entry WHERE user_id=? AND id=?", w.User, e.ID)
		} else {
			w.released[e.Hash] = true
			_, err = w.exec("DELETE FROM tbl_user_file WHERE user_id=? AND id=?", w.User, e.FileID)
		}
		if err != nil {
			return err
		}
	}
	return w.touch(root.Parent)
}

func (w *Write) Relocate(src Entry, parent int64, dst, display string, copyTree, shallow bool) error {
	items, err := w.subtree(src, shallow)
	if err != nil {
		return err
	}
	if strings.Count(w.AccountPath(dst), "/")+items[len(items)-1].depth > MaxDepth {
		return ErrLimit
	}
	name := path.Base(dst)
	if !copyTree {
		if _, err = w.exec("UPDATE tbl_entry SET parent_id=?,name=? WHERE user_id=? AND id=?", parent, name, w.User, src.ID); err != nil {
			return err
		}
		if !src.Dir() && display != src.Display {
			if _, err = w.exec("UPDATE tbl_user_file SET file_name=? WHERE user_id=? AND id=?", display, w.User, src.FileID); err != nil {
				return err
			}
		}
		if err = w.touch(src.Parent); err != nil {
			return err
		}
		return w.touch(parent)
	}
	ids := map[int64]int64{src.Parent: parent}
	for i, a := range items {
		if i == 0 {
			a.Name = name
			a.Display = display
		}
		var id int64
		if !a.Dir() {
			id, err = w.NewFile(a.Display, a.StoredFile)
			if err != nil {
				return err
			}
		}
		ids[a.ID], err = w.Bind(ids[a.Parent], a.Name, id)
		if err == nil && len(a.Properties) > 0 {
			err = w.SetProperties(ids[a.ID], a.Properties)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Track records intent before uploading under a fresh random key. Adoption
// removes that record in the metadata transaction. A NULL due date marks
// active transfers, and a restart can immediately reconcile stale intents.
func Track(ctx context.Context, f StoredFile) error {
	_, err := DBConn().ExecContext(ctx, "INSERT INTO tbl_object_gc(addr,file_sha,due) VALUES(?,?,NULL)", f.Addr, f.Hash)
	return err
}
func Schedule(ctx context.Context, addr string) error {
	_, err := DBConn().ExecContext(ctx, "UPDATE tbl_object_gc SET due='1970-01-01' WHERE addr=?", addr)
	return err
}
func (w *Write) SetProperties(id int64, data []byte) error {
	if id == 0 {
		return os.ErrPermission
	}
	_, err := w.exec("UPDATE tbl_entry SET properties=? WHERE id=? AND user_id=?", data, id, w.User)
	return err
}

// TrackMultipart outlives the 24-hour Redis retry window, including restarts.
func TrackMultipart(ctx context.Context, addr, hash string) error {
	_, err := DBConn().ExecContext(ctx, `INSERT INTO tbl_object_gc(addr,file_sha,due) VALUES(?,?,UTC_TIMESTAMP()+INTERVAL 25 HOUR)
 ON DUPLICATE KEY UPDATE due=UTC_TIMESTAMP()+INTERVAL 25 HOUR`, addr, hash)
	return err
}
