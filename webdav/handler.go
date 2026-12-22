// Package webdav adapts GoCloud's user namespace to x/net/webdav.
package webdav

import (
	"database/sql"
	"errors"
	"goCloudStorage/auth"
	"goCloudStorage/db"
	"goCloudStorage/files"
	"io"
	"net/http"
	"os"
	"path"
	"strings"

	dav "golang.org/x/net/webdav"
)

type server struct {
	base    string
	proxy   bool
	limiter limiter
	uploads chan struct{}
}

const allow = "OPTIONS, PROPFIND, PROPPATCH, GET, HEAD, PUT, DELETE, MKCOL, COPY, MOVE, LOCK, UNLOCK"

// Wrap dispatches DAV before ServeMux can clean dot segments or redirect a
// non-idempotent request. Other paths keep the original routing behavior.
func Wrap(mux *http.ServeMux) (http.Handler, error) {
	if err := files.Configure(); err != nil {
		return nil, err
	}
	if os.Getenv("WEBDAV_ENABLED") != "true" {
		mux.HandleFunc("GET /api/users/me/webdav", auth.RequireAuth(func(w http.ResponseWriter, r *http.Request, u auth.User) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"enabled":false}`)
		}))
		return mux, nil
	}
	if b := os.Getenv("WEBDAV_LOCK_BACKEND"); b != "" && b != "memory" {
		return nil, errors.New("only single-instance memory locks are supported")
	}
	base := strings.TrimSuffix(os.Getenv("WEBDAV_PREFIX"), "/")
	if base == "" {
		base = "/dav"
	}
	if !files.ValidPath(base) || base == "/" || strings.ContainsAny(base, "?#% ") {
		return nil, errors.New("invalid WEBDAV_PREFIX")
	}
	for _, p := range []string{"/api", "/assets", "/file"} {
		if base == p || strings.HasPrefix(base, p+"/") {
			return nil, errors.New("WebDAV prefix conflicts with REST routes")
		}
	}
	s := &server{base: base, proxy: os.Getenv("WEBDAV_TRUST_PROXY") == "true", uploads: make(chan struct{}, 4)}
	const manage = "/api/users/me/app-passwords"
	for route, handler := range map[string]auth.Handler{
		"GET " + manage:                         credentials,
		"POST " + manage:                        credentials,
		"DELETE " + manage + "/{id}":            credentials,
		"GET /api/users/me/webdav":              s.settings,
		"POST /api/users/me/webdav/directories": s.settings,
	} {
		mux.HandleFunc(route, auth.RequireAuth(func(w http.ResponseWriter, r *http.Request, u auth.User) {
			if !s.secure(r) {
				http.Error(w, "HTTPS required", 403)
				return
			}
			if r.Method != "GET" && r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				fail(w, os.ErrPermission)
				return
			}
			handler(w, r, u)
		}))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == base || strings.HasPrefix(r.URL.Path, base+"/") {
			s.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func fail(w http.ResponseWriter, err error) {
	var limit *http.MaxBytesError
	status := 500
	switch {
	case errors.As(err, &limit):
		status = 413
	case errors.Is(err, os.ErrNotExist):
		status = 404
	case errors.Is(err, os.ErrInvalid), errors.Is(err, io.ErrUnexpectedEOF):
		status = 400
	case errors.Is(err, os.ErrPermission), errors.Is(err, db.ErrInvalidCredentials):
		status = 403
	case errors.Is(err, os.ErrExist):
		status = 405
	case errors.Is(err, dav.ErrLocked):
		status = 423
	case errors.Is(err, db.ErrPrecondition):
		status = 412
	case errors.Is(err, db.ErrConflict), errors.Is(err, sql.ErrNoRows):
		status = 409
	case errors.Is(err, db.ErrQuota), errors.Is(err, db.ErrLimit):
		status = 507
	}
	http.Error(w, http.StatusText(status), status)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = s.authenticate(w, r)
	if r == nil {
		return
	}
	p, err := s.resource(r.URL)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// User content must not run scripts with the origin's REST cookies.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	ctx := r.Context()
	access := ctx.Value(userKey{}).(db.DAVAccess)
	fs := newFS(access)
	fs.base = s.base
	fs.change = files.Change{Source: p, Method: r.Method, Conditions: s.conditions(r, p)}
	r.URL.Path = s.base + p
	r.URL.RawPath = ""
	h := dav.Handler{Prefix: s.base, FileSystem: fs, LockSystem: dav.NewMemLS()}
	depth := r.Header.Get("Depth")
	switch r.Method {
	case "OPTIONS":
		w.Header().Set("Allow", allow)
		w.Header().Set("DAV", "1, 2")
		w.Header().Set("MS-Author-Via", "DAV")
		w.WriteHeader(200)
		return
	case "PROPPATCH":
		if p == "/" {
			fail(w, os.ErrPermission)
			return
		}
		if err = propertyBody(w, r); err != nil {
			fail(w, err)
			return
		}
		// Use x/net for parsing and multistatus. Apply the original conditions
		// under the shared transaction guard in Patch, including tagged lists.
		parsed := r.Clone(ctx)
		parsed.Header.Del("If")
		resp := &bufferedResponse{header: w.Header().Clone(), status: 200}
		h.ServeHTTP(resp, parsed)
		if fs.patchErr != nil {
			fail(w, fs.patchErr)
			return
		}
		resp.send(w)
		return
	case "GET", "HEAD":
		fi, err := fs.Stat(ctx, p)
		if err != nil {
			fail(w, err)
			return
		}
		fs.serveFile(w, r, p, fi.(info))
		return
	case "PROPFIND":
		if err = propertyBody(w, r); err != nil {
			fail(w, err)
			return
		}
		if depth != "" && depth != "0" && depth != "1" && depth != "infinity" {
			fail(w, os.ErrInvalid)
			return
		}
		if err = fs.prepareList(ctx, p, depth); err != nil {
			fail(w, err)
			return
		}
		h.ServeHTTP(w, r)
		return
	case "LOCK", "UNLOCK":
		s.lock(w, r, fs, p, &h)
		return
	case "MKCOL":
		if r.ContentLength != 0 {
			n, readErr := io.Copy(io.Discard, io.LimitReader(r.Body, 1))
			if n != 0 || readErr != nil {
				http.Error(w, "collection body unsupported", 415)
				return
			}
		}
		err = fs.Mkdir(ctx, p, 0700)
	case "DELETE":
		if depth != "" && depth != "infinity" {
			fail(w, os.ErrInvalid)
			return
		}
		err = fs.RemoveAll(ctx, p)
	case "PUT":
		if r.Header.Get("Content-Range") != "" || strings.HasSuffix(r.RequestURI, "/") {
			fail(w, os.ErrInvalid)
			return
		}
		err = s.put(w, r, fs, p)
	case "COPY", "MOVE":
		if depth != "" && depth != "infinity" && !(depth == "0" && r.Method == "COPY") {
			fail(w, os.ErrInvalid)
			return
		}
		overwrite := r.Header.Get("Overwrite")
		if overwrite != "" && overwrite != "T" && overwrite != "F" {
			fail(w, os.ErrInvalid)
			return
		}
		dst, e := s.destination(r, r.Header.Get("Destination"))
		if e != nil {
			fail(w, e)
			return
		}
		fs.change.NoOverwrite = overwrite == "F"
		fs.change.Shallow = depth == "0"
		fs.change.Target = dst
		if r.Method == "MOVE" {
			err = fs.Rename(ctx, p, dst)
		} else {
			err = fs.apply(ctx, fs.change)
		}
	default:
		w.Header().Set("Allow", allow)
		http.Error(w, "method not allowed", 405)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	if fs.created {
		w.WriteHeader(201)
	} else {
		w.WriteHeader(204)
	}
}

func (s *server) put(w http.ResponseWriter, r *http.Request, fs *filesystem, p string) error {
	if r.ContentLength > maxUpload {
		return &http.MaxBytesError{Limit: maxUpload}
	}
	select {
	case s.uploads <- struct{}{}:
		defer func() { <-s.uploads }()
	case <-r.Context().Done():
		return r.Context().Err()
	}
	ctx := r.Context()
	parent, err := fs.Stat(ctx, path.Dir(p))
	if errors.Is(err, os.ErrNotExist) || err == nil && !parent.IsDir() {
		return db.ErrConflict
	}
	if err != nil {
		return err
	}
	target, err := fs.OpenFile(ctx, p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer target.Close()
	f := target.(*file)
	old, existed := fs.cache[p]
	if err = preconditions(r, old.Entry); err != nil {
		return err
	}
	// Prevent a long-running upload from replacing a different version or
	// writing into a recreated parent. The final check is inside the transaction.
	check := fs.change.Conditions
	fs.change.Conditions = func(t db.Tree, l *files.Locks, current db.Entry) (map[string]bool, error) {
		if existed != (current.ID != 0) || current.ID != old.ID || current.Hash != old.Hash {
			return nil, db.ErrPrecondition
		}
		dir, err := t.Lookup(ctx, path.Dir(p))
		if err != nil || dir.ID != parent.(info).ID {
			return nil, db.ErrPrecondition
		}
		return check(t, l, current)
	}
	n, err := io.Copy(f, http.MaxBytesReader(w, r.Body, maxUpload))
	if err != nil {
		return err
	}
	if r.ContentLength >= 0 && n != r.ContentLength {
		return io.ErrUnexpectedEOF
	}
	if err = f.commit(); err != nil {
		return err
	}
	tag, _ := f.meta.ETag(ctx)
	w.Header().Set("ETag", tag)
	return nil
}
