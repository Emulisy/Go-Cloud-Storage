package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const MaxEntries = 10000
const MaxDepth = 64

var (
	ErrLimit        = errors.New("directory operation too large")
	ErrConflict     = errors.New("path conflict")
	ErrQuota        = errors.New("quota exceeded")
	ErrPrecondition = errors.New("precondition failed")
)

// Entry ID 0 represents the per-user root. FileID 0 denotes a collection.
type Entry struct {
	ID, Parent, FileID int64
	Name, Display      string
	Properties         []byte
	StoredFile
	Modified time.Time
}

func (e Entry) Dir() bool { return e.FileID == 0 }

type reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type Tree struct {
	User   int64
	q      reader
	root   Entry
	prefix string
}

func Files(uid int64) Tree { return Tree{User: uid, q: DBConn()} }

const entrySQL = `SELECT e.id,e.parent_id,e.name,e.properties,COALESCE(f.id,0),COALESCE(f.file_name,''),
 COALESCE(f.file_sha256,''),COALESCE(f.file_size,0),COALESCE(b.file_addr,''),
 GREATEST(e.modified,COALESCE(f.last_update,e.modified))
 FROM tbl_entry e LEFT JOIN tbl_user_file f ON f.id=e.user_file_id AND f.user_id=e.user_id AND f.status=0
 LEFT JOIN tbl_file b ON b.file_sha=f.file_sha256 AND b.status=1
 WHERE e.user_id=? AND (e.user_file_id IS NULL OR b.id IS NOT NULL) AND `

func scanEntry(s interface{ Scan(...any) error }) (e Entry, err error) {
	err = s.Scan(&e.ID, &e.Parent, &e.Name, &e.Properties, &e.FileID, &e.Display, &e.Hash, &e.Size, &e.Addr, &e.Modified)
	if errors.Is(err, sql.ErrNoRows) {
		err = os.ErrNotExist
	}
	return
}

func (t Tree) Lookup(ctx context.Context, p string) (Entry, error) {
	e := t.root
	e.Name = "/"
	if p == "/" {
		return e, nil
	}
	for _, name := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if !e.Dir() {
			return Entry{}, os.ErrNotExist
		}
		var err error
		e, err = t.Child(ctx, e.ID, name)
		if err != nil {
			return Entry{}, err
		}
	}
	return e, nil
}

func (t Tree) ByFile(ctx context.Context, id int64) (Entry, string, error) {
	e, err := scanEntry(t.q.QueryRowContext(ctx, entrySQL+"e.user_file_id=?", t.User, id))
	if err != nil {
		return Entry{}, "", err
	}
	return t.entryPath(ctx, e)
}

func (t Tree) Child(ctx context.Context, parent int64, name string) (Entry, error) {
	return scanEntry(t.q.QueryRowContext(ctx, entrySQL+"e.parent_id=? AND e.name=?", t.User, parent, name))
}

func (t Tree) entryPath(ctx context.Context, e Entry) (Entry, string, error) {
	p := "/" + e.Name
	var err error
	for parent, d := e.Parent, 1; parent != 0; d++ {
		if d >= MaxDepth {
			return Entry{}, "", ErrLimit
		}
		var name string
		if err = t.q.QueryRowContext(ctx, "SELECT parent_id,name FROM tbl_entry WHERE user_id=? AND id=?", t.User, parent).Scan(&parent, &name); err != nil {
			return Entry{}, "", err
		}
		p = "/" + name + p
	}
	return e, p, nil
}

func (t Tree) Children(ctx context.Context, id int64, limit int) ([]Entry, error) {
	if limit < 0 {
		return nil, ErrLimit
	}
	rows, err := t.q.QueryContext(ctx, entrySQL+"e.parent_id=? ORDER BY e.name LIMIT ?", t.User, id, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Entry
	for rows.Next() {
		if len(list) >= limit {
			return nil, ErrLimit
		}
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, e)
	}
	return list, rows.Err()
}

type Directory struct {
	ID   int64  `json:"id"`
	Path string `json:"path"`
}

// Read names and parent links together so a concurrent MOVE cannot mix versions.
func (t Tree) Directories(ctx context.Context) ([]Directory, error) {
	rows, err := t.q.QueryContext(ctx, "SELECT id,parent_id,name FROM tbl_entry WHERE user_id=? AND user_file_id IS NULL LIMIT ?", t.User, MaxEntries+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type link struct {
		parent int64
		name   string
	}
	links := map[int64]link{}
	for rows.Next() {
		if len(links) >= MaxEntries {
			return nil, ErrLimit
		}
		var id int64
		var l link
		if err = rows.Scan(&id, &l.parent, &l.name); err != nil {
			return nil, err
		}
		links[id] = l
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Directory, 0, len(links))
	for id := range links {
		var parts []string
		for i := id; i != 0; {
			l, ok := links[i]
			if !ok || len(parts) >= MaxDepth {
				return nil, ErrConflict
			}
			parts = append(parts, l.name)
			i = l.parent
		}
		slices.Reverse(parts)
		out = append(out, Directory{id, "/" + strings.Join(parts, "/")})
	}
	slices.SortFunc(out, func(a, b Directory) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// Alias preserves the REST display name separately from the DAV component.
func alias(name string, id int64, attempt int) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '/' || r == '\\' || r == 0xfffe || r == 0xffff {
			return '_'
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		name = "_"
	}
	ext := path.Ext(name)
	if len(ext) > 64 || ext == name {
		ext = ""
	}
	base := strings.TrimSuffix(name, ext)
	suffix := ""
	if attempt == 1 {
		suffix = fmt.Sprintf(" (%d)", id)
	} else if attempt > 1 {
		suffix = fmt.Sprintf(" (%d-%d)", id, attempt)
	}
	for len(base)+len(suffix)+len(ext) > 255 {
		_, n := utf8.DecodeLastRuneInString(base)
		base = base[:len(base)-n]
	}
	return base + suffix + ext
}

func (t Tree) FreeName(ctx context.Context, parent, fileID int64, display string) (string, error) {
	for i := 0; i < MaxEntries; i++ {
		name := alias(display, fileID, i)
		var taken bool
		err := t.q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tbl_entry WHERE user_id=? AND parent_id=? AND name=? AND (user_file_id IS NULL OR user_file_id<>?))`, t.User, parent, name, fileID).Scan(&taken)
		if err != nil || !taken {
			return name, err
		}
	}
	return "", ErrLimit
}

// Backfill is restartable. Existing aliases are never reallocated on restart.
func Backfill(ctx context.Context) error {
	var after int64
	for {
		rows, err := DBConn().QueryContext(ctx, `SELECT f.id,f.user_id,f.file_name FROM tbl_user_file f
   LEFT JOIN tbl_entry e ON e.user_file_id=f.id
   WHERE f.status=0 AND e.id IS NULL AND f.id>? ORDER BY f.id LIMIT 500`, after)
		if err != nil {
			return fmt.Errorf("check WebDAV migration 002: %w", err)
		}
		type record struct {
			id, user int64
			name     string
		}
		var batch []record
		for rows.Next() {
			var r record
			if err = rows.Scan(&r.id, &r.user, &r.name); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		rows.Close()
		if err = rows.Err(); err != nil || len(batch) == 0 {
			return err
		}
		for _, r := range batch {
			name, err := Files(r.user).FreeName(ctx, 0, r.id, r.name)
			if err != nil {
				return err
			}
			_, err = DBConn().ExecContext(ctx, "INSERT INTO tbl_entry(user_id,name,user_file_id) VALUES(?,?,?)", r.user, name, r.id)
			if err != nil {
				return err
			}
			after = r.id
		}
	}
}
