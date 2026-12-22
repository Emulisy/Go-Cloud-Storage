package db

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"strings"
	"time"
)

type Credential struct {
	ID      int64     `json:"id"`
	Label   string    `json:"label"`
	Created time.Time `json:"created"`
	ScopeID *int64    `json:"scopeEntryId"`
}

// These are high entropy, server-generated bearer secrets, not human passwords.
// No secret or digest is returned by the listing endpoint.
func NewCredential(ctx context.Context, uid int64, label string, scope *int64) (int64, string, error) {
	secret := "dav_" + rand.Text() + rand.Text()
	digest := sha256.Sum256([]byte(secret))
	var id int64
	err := Update(ctx, uid, 0, func(w *Write) error {
		if scope != nil {
			_, p, err := w.directory(ctx, *scope)
			if err != nil {
				return err
			}
			if strings.Count(p, "/") >= MaxDepth {
				return os.ErrInvalid
			}
		}
		res, err := w.exec("INSERT INTO tbl_app_password(user_id,label,secret_hash,scope_entry_id) VALUES(?,?,?,?)", uid, label, digest[:], scope)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, secret, err
}
func Credentials(ctx context.Context, uid int64) ([]Credential, error) {
	rows, err := DBConn().QueryContext(ctx, "SELECT id,label,created,scope_entry_id FROM tbl_app_password WHERE user_id=? ORDER BY id DESC", uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Credential{}
	for rows.Next() {
		var a Credential
		if err = rows.Scan(&a.ID, &a.Label, &a.Created, &a.ScopeID); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
func RevokeCredential(ctx context.Context, uid, id int64) error {
	_, err := DBConn().ExecContext(ctx, "DELETE FROM tbl_app_password WHERE user_id=? AND id=?", uid, id)
	return err
}

// DAVAccess is revalidated in the transaction using it, including after a slow upload.
type DAVAccess struct {
	User, CredentialID, ScopeID int64
}

func AuthenticateDAV(ctx context.Context, email, secret string) (DAVAccess, error) {
	var a DAVAccess
	email, err := NormalizeEmail(email)
	if err != nil || secret == "" || len(secret) > 128 {
		return a, ErrInvalidCredentials
	}
	digest := sha256.Sum256([]byte(secret))
	err = DBConn().QueryRowContext(ctx, `SELECT u.id,a.id,COALESCE(a.scope_entry_id,0) FROM tbl_user u JOIN tbl_app_password a ON a.user_id=u.id
 WHERE u.email=? AND u.status=0 AND a.secret_hash=?`, email, digest[:]).Scan(&a.User, &a.CredentialID, &a.ScopeID)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrInvalidCredentials
	}
	return a, err
}

func (t Tree) directory(ctx context.Context, id int64) (Entry, string, error) {
	e, err := scanEntry(t.q.QueryRowContext(ctx, entrySQL+"e.id=? AND e.user_file_id IS NULL", t.User, id))
	if err != nil {
		return Entry{}, "", err
	}
	return t.entryPath(ctx, e)
}

// Lookup starts at the authorized entry, never by re-resolving a mutable path.
func (t *Tree) authorize(ctx context.Context, a DAVAccess, write bool) error {
	if t.User != a.User || a.CredentialID <= 0 {
		return ErrInvalidCredentials
	}
	query := "SELECT id FROM tbl_app_password WHERE user_id=? AND id=? AND scope_entry_id <=> NULLIF(?,0)"
	if write {
		query += " FOR UPDATE"
	}
	var id int64
	err := t.q.QueryRowContext(ctx, query, a.User, a.CredentialID, a.ScopeID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidCredentials
	}
	if err != nil {
		return err
	}
	if a.ScopeID != 0 {
		t.root, t.prefix, err = t.directory(ctx, a.ScopeID)
	}
	return err
}

func (w *Write) Authorize(a DAVAccess) error { return w.Tree.authorize(w.ctx, a, true) }

// DAVView pins one metadata snapshot. Close it before streaming to a client.
type DAVView struct {
	Tree
	tx *sql.Tx
}

func (v *DAVView) Close() { v.tx.Rollback() }

func (a DAVAccess) OpenView(ctx context.Context) (*DAVView, error) {
	tx, err := DBConn().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	v := &DAVView{Tree: Tree{User: a.User, q: tx}, tx: tx}
	if err = v.authorize(ctx, a, false); err != nil {
		v.Close()
		return nil, err
	}
	return v, nil
}

// AccountPath is for shared locks and physical depth checks only.
func (t Tree) AccountPath(p string) string {
	if p == "/" && t.prefix != "" {
		return t.prefix
	}
	return t.prefix + p
}
func (t Tree) ClientPath(p string) (string, bool) {
	if p == t.prefix {
		return "/", true
	}
	if !strings.HasPrefix(p, t.prefix+"/") {
		return "", false
	}
	return strings.TrimPrefix(p, t.prefix), true
}
