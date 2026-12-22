package webdav

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"goCloudStorage/db"
	"goCloudStorage/files"
	"mime"
	"os"
	"path"
	"strings"
	"time"

	dav "golang.org/x/net/webdav"
)

type info struct{ db.Entry }

func (i info) Name() string { return i.Entry.Name }
func (i info) Size() int64  { return i.Entry.Size }
func (i info) IsDir() bool  { return i.Dir() }
func (i info) Mode() os.FileMode {
	if i.Dir() {
		return os.ModeDir | 0700
	}
	return 0600
}
func (i info) ModTime() time.Time { return i.Modified }
func (i info) Sys() any           { return nil }
func (i info) ETag(context.Context) (string, error) {
	if i.Dir() {
		return fmt.Sprintf(`"dir-%d-%d"`, i.ID, i.Modified.UnixMicro()), nil
	}
	// Keep the full content digest while allowing clients with short
	// If-header buffers to combine multiple ETags and a lock token.
	digest, err := hex.DecodeString(i.Hash)
	if err != nil {
		return "", err
	}
	return `"` + base64.RawURLEncoding.EncodeToString(digest) + `"`, nil
}
func (i info) ContentType(context.Context) (string, error) {
	t := mime.TypeByExtension(path.Ext(i.Name()))
	if t == "" {
		t = "application/octet-stream"
	}
	return t, nil
}

// One instance per request. PROPFIND can repeatedly OpenFile and Stat the
// same path; populate all siblings from one query before writing any XML.
type filesystem struct {
	access        db.DAVAccess
	cache         map[string]info
	lists         map[string][]os.FileInfo
	change        files.Change
	created       bool
	base          string
	locks         map[string][]files.ActiveLock
	propertyBytes int
	patchErr      error
}

var _ dav.FileSystem = (*filesystem)(nil)

func newFS(access db.DAVAccess) *filesystem {
	return &filesystem{access: access, cache: map[string]info{}, lists: map[string][]os.FileInfo{}}
}

// Capture the lock roots and database snapshot together, then release the
// account guard before walking a potentially large directory tree.
func (fs *filesystem) prepareList(ctx context.Context, p, depth string) error {
	var view *db.DAVView
	err := files.WithLocks(fs.access.User, func(l *files.Locks) error {
		var err error
		view, err = fs.access.OpenView(ctx)
		if err != nil {
			return err
		}
		fs.locks = l.Snapshot(view.ClientPath)
		return nil
	})
	if err != nil {
		return err
	}
	defer view.Close()
	e, err := view.Lookup(ctx, p)
	if err != nil {
		return err
	}
	fs.cache[p] = info{e}
	if e.Dir() && depth != "0" {
		return fs.list(ctx, view.Tree, p, info{e}, depth != "1")
	}
	return nil
}

func (fs *filesystem) Stat(ctx context.Context, p string) (os.FileInfo, error) {
	if !files.ValidPath(p) {
		return nil, os.ErrInvalid
	}
	if i, ok := fs.cache[p]; ok {
		return i, nil
	}
	view, err := fs.access.OpenView(ctx)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	e, err := view.Lookup(ctx, p)
	if err != nil {
		return nil, err
	}
	i := info{e}
	fs.cache[p] = i
	return i, nil
}
func (fs *filesystem) list(ctx context.Context, tree db.Tree, p string, i info, recursive bool) error {
	if _, ok := fs.lists[p]; ok {
		return nil
	}
	entries, err := tree.Children(ctx, i.ID, db.MaxEntries+1-len(fs.cache))
	if err != nil {
		return err
	}
	list := make([]os.FileInfo, 0, len(entries))
	for _, e := range entries {
		fs.propertyBytes += len(e.Properties)
		if fs.propertyBytes > 16<<20 {
			return db.ErrLimit
		}
		child := path.Join(p, e.Name)
		fs.cache[child] = info{e}
		list = append(list, info{e})
	}
	fs.lists[p] = list
	if recursive {
		for _, e := range entries {
			if e.Dir() {
				if err = fs.list(ctx, tree, path.Join(p, e.Name), info{e}, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (fs *filesystem) apply(ctx context.Context, c files.Change) error {
	err := files.WithLocks(fs.access.User, func(l *files.Locks) error {
		var err error
		fs.created, err = c.Apply(ctx, fs.access, l)
		return err
	})
	if err == nil {
		clear(fs.cache)
		clear(fs.lists)
	}
	return err
}
func (fs *filesystem) Mkdir(ctx context.Context, p string, _ os.FileMode) error {
	c := fs.change
	c.Method = "MKCOL"
	c.Source = p
	return fs.apply(ctx, c)
}
func (fs *filesystem) RemoveAll(ctx context.Context, p string) error {
	c := fs.change
	c.Method = "DELETE"
	c.Source = p
	return fs.apply(ctx, c)
}
func (fs *filesystem) Rename(ctx context.Context, src, dst string) error {
	c := fs.change
	c.Method = "MOVE"
	c.Source = src
	c.Target = dst
	return fs.apply(ctx, c)
}

func (fs *filesystem) OpenFile(ctx context.Context, p string, flag int, _ os.FileMode) (dav.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fi, err := fs.Stat(ctx, p)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && (!missing || flag&os.O_CREATE == 0) {
		return nil, err
	}
	if !missing && flag&(os.O_CREATE|os.O_EXCL) == os.O_CREATE|os.O_EXCL {
		return nil, os.ErrExist
	}
	f := &file{fs: fs, ctx: ctx, p: p, end: -1}
	if missing {
		f.meta = info{db.Entry{Name: path.Base(p), FileID: -1}}
	} else {
		f.meta = fi.(info)
	}
	if flag == os.O_RDONLY || flag == os.O_RDWR && fs.change.Method == "PROPPATCH" {
		return f, nil
	}
	// Only complete replacement streams are supported. Never silently
	// truncate on append, read/write without truncate, or unknown flags.
	if flag&os.O_TRUNC == 0 || flag&(os.O_WRONLY|os.O_RDWR) == 0 || flag&^(os.O_CREATE|os.O_TRUNC|os.O_EXCL|os.O_WRONLY|os.O_RDWR) != 0 {
		return nil, os.ErrInvalid
	}
	if f.meta.Dir() {
		return nil, db.ErrConflict
	}
	f.hash = sha256.New()
	f.tmp, err = os.CreateTemp("", "gocloud-dav-*")
	if err != nil {
		return nil, err
	}
	return f, nil
}

func cleanPath(p string) string {
	if p == "" || p == "/" {
		return "/"
	}
	return strings.TrimSuffix(p, "/")
}
