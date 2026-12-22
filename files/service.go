package files

import (
	"context"
	"errors"
	"goCloudStorage/db"
	"os"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var quota int64

func Configure() error {
	raw := os.Getenv("STORAGE_QUOTA_BYTES")
	if raw == "" {
		quota = 0
		return nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return errors.New("invalid STORAGE_QUOTA_BYTES")
	}
	quota = n
	return nil
}

// REST always adds a distinct root entry, even for duplicate display names.
func Add(ctx context.Context, uid int64, display string, f db.StoredFile) error {
	return WithLocks(uid, func(l *Locks) error {
		return db.Update(ctx, uid, quota, func(w *db.Write) error {
			if err := w.Content(f); err != nil {
				return err
			}
			id, err := w.NewFile(display, f)
			if err != nil {
				return err
			}
			name, err := w.FreeName(ctx, 0, id, display)
			if err != nil {
				return err
			}
			if err = l.Check("/", false, nil); err != nil {
				return err
			}
			if err = l.Check("/"+name, false, nil); err != nil {
				return err
			}
			_, err = w.Bind(0, name, id)
			return err
		})
	})
}

// ChangeByID handles REST rename and delete using the current DAV path.
func ChangeByID(ctx context.Context, uid, id int64, rename string) error {
	return WithLocks(uid, func(l *Locks) error {
		return db.Update(ctx, uid, 0, func(w *db.Write) error {
			e, p, err := w.ByFile(ctx, id)
			if errors.Is(err, os.ErrNotExist) {
				return db.ErrUserFileNotFound
			}
			if err != nil {
				return err
			}
			if err = l.Check(p, false, nil); err != nil {
				return err
			}
			if err = l.Check(path.Dir(p), false, nil); err != nil {
				return err
			}
			if rename == "" {
				return w.Delete(e)
			}
			if rename == e.Display {
				return nil
			}
			name, err := w.FreeName(ctx, e.Parent, id, rename)
			if err != nil {
				return err
			}
			dst := path.Join(path.Dir(p), name)
			if err = l.Check(dst, false, nil); err != nil {
				return err
			}
			return w.Relocate(e, e.Parent, dst, rename, false, false)
		})
	})
}

type Change struct {
	Method, Source, Target string
	NoOverwrite, Shallow   bool
	Content                db.StoredFile
	Patch                  func([]byte) ([]byte, error)
	// Conditions run under the same guard as the final database update.
	Conditions func(db.Tree, *Locks, db.Entry) (map[string]bool, error)
}

func lookup(ctx context.Context, t db.Tree, p string) (db.Entry, error) {
	e, err := t.Lookup(ctx, p)
	if errors.Is(err, os.ErrNotExist) {
		return db.Entry{}, nil
	}
	return e, err
}

// Apply runs inside WithLocks, after any network transfer.
func (c Change) Apply(ctx context.Context, access db.DAVAccess, l *Locks) (created bool, err error) {
	src, dst := c.Source, c.Target
	if src == "/" || dst == "/" {
		return false, os.ErrPermission
	}
	if dst != "" && (src == dst || below(dst, src) || below(src, dst)) {
		return false, db.ErrConflict
	}
	cap := quota
	if c.Method == "DELETE" || c.Method == "MOVE" || c.Method == "MKCOL" || c.Method == "PROPPATCH" {
		cap = 0
	}
	var sourcePath, targetPath string
	err = db.Update(ctx, access.User, cap, func(w *db.Write) error {
		if err := w.Authorize(access); err != nil {
			return err
		}
		sourcePath = w.AccountPath(src)
		if dst != "" {
			targetPath = w.AccountPath(dst)
		}
		if !ValidPath(sourcePath) || (targetPath != "" && !ValidPath(targetPath)) {
			return os.ErrInvalid
		}
		e, err := lookup(ctx, w.Tree, src)
		if err != nil {
			return err
		}
		var tokens map[string]bool
		if c.Conditions != nil {
			tokens, err = c.Conditions(w.Tree, l, e)
			if err != nil {
				return err
			}
		}
		if c.Method != "COPY" {
			if err = l.Check(sourcePath, c.Method == "MOVE" || c.Method == "DELETE", tokens); err != nil {
				return err
			}
			if e.ID == 0 || c.Method == "MOVE" || c.Method == "DELETE" {
				if err = l.Check(path.Dir(sourcePath), false, tokens); err != nil {
					return err
				}
			}
		}
		if c.Method == "PROPPATCH" {
			if e.ID == 0 {
				return os.ErrNotExist
			}
			data, err := c.Patch(e.Properties)
			if err != nil {
				return err
			}
			return w.SetProperties(e.ID, data)
		}
		if c.Method == "DELETE" {
			if e.ID == 0 {
				return os.ErrNotExist
			}
			return w.Delete(e)
		}
		dest := e
		if dst == "" {
			dst = src
		} else {
			if e.ID == 0 {
				return os.ErrNotExist
			}
			dest, err = lookup(ctx, w.Tree, dst)
			if err != nil {
				return err
			}
			if err = l.Check(targetPath, true, tokens); err != nil {
				return err
			}
			if err = l.Check(path.Dir(targetPath), false, tokens); err != nil {
				return err
			}
		}
		parent, err := w.Lookup(ctx, path.Dir(dst))
		if errors.Is(err, os.ErrNotExist) || err == nil && !parent.Dir() {
			return db.ErrConflict
		}
		if err != nil {
			return err
		}
		created = dest.ID == 0
		if !created && c.NoOverwrite {
			return db.ErrPrecondition
		}
		name := path.Base(dst)
		switch c.Method {
		case "MKCOL":
			if !created {
				return os.ErrExist
			}
			_, err = w.Bind(parent.ID, name, 0)
			return err
		case "PUT":
			return w.Put(parent.ID, name, e, c.Content)
		case "COPY", "MOVE":
			if !created {
				if err = w.Delete(dest); err != nil {
					return err
				}
			}
			display := name
			if name == e.Name {
				display = e.Display
			}
			return w.Relocate(e, parent.ID, dst, display, c.Method == "COPY", c.Shallow)
		}
		return os.ErrInvalid
	})
	if err == nil {
		if c.Method == "DELETE" || c.Method == "MOVE" {
			l.Forget(sourcePath)
		}
		if !created && (c.Method == "COPY" || c.Method == "MOVE") {
			l.Forget(targetPath)
		}
	}
	return
}

// EnsureDirectory is only for account settings. DAV MKCOL remains single-level.
func EnsureDirectory(ctx context.Context, uid int64, p string) (dir db.Directory, err error) {
	if !ValidPath(p) || p == "/" || strings.Count(p, "/") >= db.MaxDepth {
		return dir, os.ErrInvalid
	}
	err = WithLocks(uid, func(l *Locks) error {
		return db.Update(ctx, uid, 0, func(w *db.Write) error {
			for _, name := range strings.Split(p[1:], "/") {
				parent := dir.ID
				dir.Path += "/" + name
				e, err := w.Child(ctx, parent, name)
				if err == nil {
					if !e.Dir() {
						return db.ErrConflict
					}
					dir.ID = e.ID
					continue
				}
				if !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if err = l.Check(path.Dir(dir.Path), false, nil); err != nil {
					return err
				}
				if err = l.Check(dir.Path, false, nil); err != nil {
					return err
				}
				dir.ID, err = w.Bind(parent, name, 0)
				if err != nil {
					return err
				}
			}
			return nil
		})
	})
	return
}

func ValidPath(p string) bool {
	if p == "/" {
		return true
	}
	if !strings.HasPrefix(p, "/") || strings.Count(p, "/") > db.MaxDepth || !utf8.ValidString(p) || strings.IndexFunc(p, unicode.IsControl) >= 0 || strings.ContainsAny(p, "\ufffe\uffff") {
		return false
	}
	for _, name := range strings.Split(p[1:], "/") {
		if name == "" || name == "." || name == ".." || len(name) > 255 || strings.ContainsAny(name, "\\\x00") {
			return false
		}
	}
	return true
}
