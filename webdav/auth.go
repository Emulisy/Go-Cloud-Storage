package webdav

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"goCloudStorage/auth"
	"goCloudStorage/db"
	"goCloudStorage/files"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	dav "golang.org/x/net/webdav"
)

type userKey struct{}

func jsonBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]) != "application/json" {
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil || !utf8.Valid(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst) == nil && dec.Decode(new(any)) == io.EOF
}

func (s *server) settings(w http.ResponseWriter, r *http.Request, u auth.User) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	if r.Method == "POST" {
		var input struct {
			Path string `json:"path"`
		}
		if !jsonBody(w, r, &input) || strings.TrimSpace(input.Path) == "" {
			fail(w, os.ErrInvalid)
			return
		}
		p := "/" + strings.TrimPrefix(input.Path, "/")
		dir, err := files.EnsureDirectory(r.Context(), u.UserID, p)
		switch {
		case errors.Is(err, db.ErrConflict):
			http.Error(w, "A file already exists at "+dir.Path, 409)
		case errors.Is(err, dav.ErrLocked):
			http.Error(w, "Cannot create a folder here while it is locked ("+dir.Path+").", 423)
		case errors.Is(err, os.ErrInvalid):
			http.Error(w, "Use 1–63 folder names separated by /, up to 255 bytes each. Avoid empty names, . and ..", 400)
		case err != nil:
			fail(w, err)
		default:
			json.NewEncoder(w).Encode(dir)
		}
		return
	}
	dirs, err := db.Files(u.UserID).Directories(r.Context())
	limited := errors.Is(err, db.ErrLimit)
	if limited {
		// Allow manual path selection and revocation even on very large accounts.
		dirs = []db.Directory{}
	} else if err != nil {
		fail(w, err)
		return
	}
	json.NewEncoder(w).Encode(map[string]any{
		"enabled": true, "prefix": s.base + "/", "directories": dirs,
		"manualSelection": limited, "maxFolderDepth": db.MaxDepth - 1,
	})
}

func credentials(w http.ResponseWriter, r *http.Request, u auth.User) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	ctx := r.Context()
	switch r.Method {
	case "POST":
		var input struct {
			Label string          `json:"label"`
			Scope json.RawMessage `json:"scopeEntryId"`
		}
		if !jsonBody(w, r, &input) || utf8.RuneCountInString(input.Label) > 100 || strings.TrimSpace(input.Label) == "" {
			http.Error(w, "Enter a name of up to 100 characters.", 400)
			return
		}
		// Only omission means full access (legacy clients). Never promote a bad directory ID.
		var scope *int64
		if input.Scope != nil && (json.Unmarshal(input.Scope, &scope) != nil || scope == nil || *scope <= 0) {
			fail(w, os.ErrInvalid)
			return
		}
		id, secret, err := db.NewCredential(ctx, u.UserID, strings.TrimSpace(input.Label), scope)
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "Folder unavailable. Refresh the page and choose a folder again.", 404)
			return
		}
		if err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"id": id, "password": secret})
	case "GET":
		list, err := db.Credentials(ctx, u.UserID)
		if err != nil {
			fail(w, err)
			return
		}
		json.NewEncoder(w).Encode(list)
	case "DELETE":
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			http.Error(w, "invalid id", 400)
			return
		}
		if err = db.RevokeCredential(ctx, u.UserID, id); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(204)
	}
}

type limiter struct {
	sync.Mutex
	until    time.Time
	failures map[string]int
}

func (l *limiter) limited(ip string, failed bool) bool {
	l.Lock()
	defer l.Unlock()
	now := time.Now()
	if now.After(l.until) {
		l.until = now.Add(time.Minute)
		l.failures = make(map[string]int)
	}
	if l.failures[ip] >= 15 {
		return true
	}
	if failed {
		if len(l.failures) >= 10000 {
			return true
		}
		l.failures[ip]++
	}
	return false
}

// Trust forwarded headers only on the private Caddy-to-application network.
func (s *server) secure(r *http.Request) bool {
	return r.TLS != nil || s.proxy && r.Header.Get("X-Forwarded-Proto") == "https"
}
func (s *server) authenticate(w http.ResponseWriter, r *http.Request) *http.Request {
	if !s.secure(r) {
		http.Error(w, "HTTPS required", 403)
		return nil
	}
	email, secret, ok := r.BasicAuth()
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if s.proxy {
		parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		if forwarded := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); forwarded != nil {
			ip = forwarded.String()
		}
	}
	if s.limiter.limited(ip, false) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many failures", 429)
		return nil
	}
	if ok {
		access, err := db.AuthenticateDAV(r.Context(), email, secret)
		if err == nil {
			return r.WithContext(context.WithValue(r.Context(), userKey{}, access))
		}
		if !errors.Is(err, db.ErrInvalidCredentials) {
			http.Error(w, "authentication unavailable", 503)
			return nil
		}
	}
	if email != "" || secret != "" {
		s.limiter.limited(ip, true)
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="GoCloud", charset="UTF-8"`)
	http.Error(w, "authentication required", 401)
	return nil
}
