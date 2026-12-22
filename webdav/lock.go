package webdav

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"goCloudStorage/db"
	"goCloudStorage/files"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	dav "golang.org/x/net/webdav"
)

// Buffer a bounded LOCK or PROPPATCH response so no slow client can hold a write guard.
type bufferedResponse struct {
	bytes.Buffer
	header http.Header
	status int
}

func (w *bufferedResponse) Header() http.Header    { return w.header }
func (w *bufferedResponse) WriteHeader(status int) { w.status = status }

func (s *server) lock(w http.ResponseWriter, r *http.Request, fs *filesystem, p string, h *dav.Handler) {
	ctx := r.Context()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		fail(w, err)
		return
	}
	if r.Method == "UNLOCK" {
		out := &bufferedResponse{header: w.Header().Clone(), status: 200}
		err = files.WithLocks(fs.access.User, func(l *files.Locks) error {
			view, err := fs.access.OpenView(ctx)
			if err != nil {
				return err
			}
			defer view.Close()
			l.Resource = view.AccountPath(p)
			h.LockSystem = l
			h.ServeHTTP(out, r)
			return nil
		})
		if err != nil {
			fail(w, err)
			return
		}
		out.send(w)
		return
	}
	create := len(body) > 0
	timeout := strings.Split(r.Header.Get("Timeout"), ",")[0]
	if timeout == "" || timeout == "Infinite" {
		timeout = "Second-3600"
	}
	seconds, err := strconv.ParseUint(strings.TrimPrefix(timeout, "Second-"), 10, 32)
	if !strings.HasPrefix(timeout, "Second-") || err != nil || seconds == 0 {
		fail(w, os.ErrInvalid)
		return
	}
	duration := time.Duration(min(seconds, 3600)) * time.Second
	depth := r.Header.Get("Depth")
	if depth != "" && depth != "0" && depth != "infinity" {
		fail(w, os.ErrInvalid)
		return
	}
	var request struct {
		XMLName   xml.Name  `xml:"DAV: lockinfo"`
		Exclusive *struct{} `xml:"lockscope>exclusive"`
		Shared    *struct{} `xml:"lockscope>shared"`
		Write     *struct{} `xml:"locktype>write"`
		Owner     struct {
			Href string `xml:"href"`
			Text string `xml:",chardata"`
		} `xml:"owner"`
	}
	if create && (xml.Unmarshal(body, &request) != nil || request.Write == nil || (request.Shared == nil) == (request.Exclusive == nil)) {
		fail(w, os.ErrInvalid)
		return
	}
	owner := html.EscapeString(request.Owner.Text)
	if request.Owner.Href != "" {
		owner = "<D:href>" + html.EscapeString(request.Owner.Href) + "</D:href>"
	}
	if len(owner) > 2048 {
		fail(w, db.ErrLimit)
		return
	}
	var empty db.StoredFile
	if create {
		_, err = fs.Stat(ctx, p)
		if errors.Is(err, os.ErrNotExist) {
			sum := sha256.Sum256(nil)
			empty, err = files.Stage(ctx, hex.EncodeToString(sum[:]), 0, bytes.NewReader(nil), "")
			defer files.Finish(empty)
		}
		if err != nil {
			fail(w, err)
			return
		}
	}
	var active files.ActiveLock
	status := http.StatusOK
	err = files.WithLocks(fs.access.User, func(l *files.Locks) error {
		var acquired string
		err := db.Update(ctx, fs.access.User, 0, func(tx *db.Write) error {
			if err := tx.Authorize(fs.access); err != nil {
				return err
			}
			l.Resource = tx.AccountPath(p)
			if !files.ValidPath(l.Resource) {
				return os.ErrInvalid
			}
			current, err := tx.Lookup(ctx, p)
			missing := errors.Is(err, os.ErrNotExist)
			if err != nil && !missing {
				return err
			}
			tokens, err := s.conditions(r, p)(tx.Tree, l, current)
			if err != nil {
				return err
			}
			if !create {
				if len(tokens) != 1 {
					return db.ErrPrecondition
				}
				for token := range tokens {
					if _, err = l.Refresh(time.Now(), token, duration); err != nil {
						return db.ErrPrecondition
					}
					active = l.Describe(token)
					active.Root, _ = tx.ClientPath(active.Root)
				}
				return nil
			}
			token, err := l.Acquire(time.Now(), dav.LockDetails{Root: l.Resource, ZeroDepth: depth == "0", Duration: duration, OwnerXML: owner}, request.Shared != nil)
			if err != nil {
				return err
			}
			acquired = token
			active = l.Describe(token)
			active.Root = p
			if missing {
				if empty.Hash == "" {
					return db.ErrConflict
				}
				parent, err := tx.Lookup(ctx, path.Dir(p))
				if err != nil || !parent.Dir() {
					return db.ErrConflict
				}
				if err = l.Check(path.Dir(l.Resource), false, tokens); err != nil {
					return err
				}
				status = 201
				return tx.Put(parent.ID, path.Base(p), db.Entry{}, empty)
			}
			return nil
		})
		if err != nil && acquired != "" {
			l.Unlock(time.Now(), acquired)
		}
		return err
	})
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	if create {
		w.Header().Set("Lock-Token", "<"+active.Token+">")
	}
	w.WriteHeader(status)
	fmt.Fprintf(w, `<D:prop xmlns:D="DAV:"><D:lockdiscovery>%s</D:lockdiscovery></D:prop>`, lockXML(s.base, active))
}
func lockXML(base string, a files.ActiveLock) string {
	scope, depth := "exclusive", "infinity"
	if a.Shared {
		scope = "shared"
	}
	if a.DepthZero {
		depth = "0"
	}
	href := (&url.URL{Path: base + a.Root}).EscapedPath()
	seconds := max(0, int((time.Until(a.Expires)+time.Second-1)/time.Second))
	return fmt.Sprintf(`<D:activelock xmlns:D="DAV:"><D:locktype><D:write/></D:locktype><D:lockscope><D:%s/></D:lockscope><D:depth>%s</D:depth><D:owner>%s</D:owner><D:timeout>Second-%d</D:timeout><D:locktoken><D:href>%s</D:href></D:locktoken><D:lockroot><D:href>%s</D:href></D:lockroot></D:activelock>`, scope, depth, a.OwnerXML, seconds, html.EscapeString(a.Token), html.EscapeString(href))
}

func (out *bufferedResponse) send(w http.ResponseWriter) {
	for key, v := range out.header {
		w.Header()[key] = v
	}
	w.WriteHeader(out.status)
	if out.Len() > 0 {
		w.Write(out.Bytes())
	}
}
