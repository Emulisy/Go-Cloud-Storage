package webdav

import (
	"context"
	"errors"
	"goCloudStorage/auth"
	"goCloudStorage/db"
	"goCloudStorage/files"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestResourceAndDestination(t *testing.T) {
	s := server{base: "/dav"}
	r := httptest.NewRequest("MOVE", "https://example.test/dav/src", nil)
	for _, raw := range []string{"/dav/%2E%2e/a", "/dav/a%2fb", "/dav/a%5Cb", "/dav/a%00b", "/dav/a//b", "/dav/not/./here", "/dav-other/x", "//example.test/dav/a", "http://example.test/dav/a", "https://bad.test/dav/a", "https://user@example.test/dav/a", "/dav/q?x", "/dav/" + strings.Repeat("a", 256)} {
		if _, err := s.destination(r, raw); err == nil {
			t.Errorf("unsafe destination %q", raw)
		}
	}
	for raw, want := range map[string]string{"/dav/": "/", "/dav/a%20b": "/a b", "/dav/%252f": "/%2f", "https://example.test/dav/报告": "/报告"} {
		if p, err := s.destination(r, raw); err != nil || p != want {
			t.Errorf("path %s %s %v", raw, p, err)
		}
	}
}

func TestIfConditions(t *testing.T) {
	s := server{base: "/dav"}
	e := db.Entry{ID: 1, FileID: 1, StoredFile: db.StoredFile{Hash: "00"}}
	files.WithLocks(10, func(l *files.Locks) error {
		for h, ok := range map[string]bool{`(["AA"])`: true, `(Not ["b"])`: true, `(["b"])(["AA"])`: true, `(<bad> ["AA"])`: false, `(Not ["AA"])`: false, "()": false, "(": false} {
			r := httptest.NewRequest("PUT", "https://example.test/dav/test", nil)
			r.Header.Set("If", h)
			if _, err := s.conditions(r, "/test")(db.Tree{}, l, e); (err == nil) != ok {
				t.Errorf("If %s: %v", h, err)
			}
		}
		return nil
	})
}

func TestCloseOnlyDiscardsAndReaddir(t *testing.T) {
	fs := newFS(db.DAVAccess{User: 1})
	fs.cache["/a"] = info{db.Entry{Name: "a", FileID: 1}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := fs.OpenFile(ctx, "/a", os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	if _, err := fs.OpenFile(ctx, "/a", os.O_WRONLY|os.O_APPEND, 0); !errors.Is(err, os.ErrInvalid) {
		t.Fatal(err)
	}
	f, err := fs.OpenFile(ctx, "/a", os.O_TRUNC|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	tmp := f.(*file).tmp.Name()
	if _, err = f.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err = f.Write([]byte("late")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if f.Close() != nil || f.Close() != nil {
		t.Fatal("close")
	}
	if _, err = os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatal("temporary file survived Close")
	}
	fs.lists["/"] = []os.FileInfo{fs.cache["/a"]}
	d := file{fs: fs, ctx: context.Background(), p: "/"}
	if entries, err := d.Readdir(1); len(entries) != 1 || err != nil {
		t.Fatal(err)
	}
	if _, err := d.Readdir(1); err != io.EOF {
		t.Fatal(err)
	}
}

func TestSecurityAndDisabledRoute(t *testing.T) {
	t.Setenv("WEBDAV_ENABLED", "false")
	t.Setenv("STORAGE_QUOTA_BYTES", "0")
	mux := http.NewServeMux()
	h, err := Wrap(mux)
	if err != nil || h != mux {
		t.Fatal("disabled route changed REST")
	}
	s := server{base: "/dav"}
	r := httptest.NewRequest("GET", "http://example.test/dav/", nil)
	r.Header.Set("X-Forwarded-Proto", "https")
	if s.secure(r) {
		t.Fatal("trusted forwarded header by default")
	}
	for i := 0; i < 15; i++ {
		s.limiter.limited("a", true)
	}
	if !s.limiter.limited("a", false) || s.limiter.limited("b", false) {
		t.Fatal("IP throttling")
	}
	u, _ := url.Parse("/dav/" + strings.Repeat("x/", 65))
	if _, err = s.resource(u); err == nil {
		t.Fatal("unbounded directory depth")
	}
}

func TestSettingsAccess(t *testing.T) {
	t.Setenv("JWT_SECRET", strings.Repeat("t", 32))
	t.Setenv("STORAGE_QUOTA_BYTES", "0")
	t.Setenv("WEBDAV_TRUST_PROXY", "false")
	t.Setenv("WEBDAV_ENABLED", "false")
	token, err := auth.GenerateToken(1)
	if err != nil {
		t.Fatal(err)
	}
	do := func(h http.Handler, method, url, body string, loggedIn bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if loggedIn {
			r.AddCookie(&http.Cookie{Name: "access_token", Value: token})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	h, err := Wrap(http.NewServeMux())
	if err != nil {
		t.Fatal(err)
	}
	const api = "https://example.test/api/users/me/"
	if w := do(h, "GET", api+"webdav", "", false); w.Code != 401 {
		t.Fatalf("anonymous status %d", w.Code)
	}
	if w := do(h, "GET", api+"webdav", "", true); w.Code != 200 || w.Body.String() != `{"enabled":false}` {
		t.Fatal("disabled settings")
	}
	t.Setenv("WEBDAV_ENABLED", "true")
	t.Setenv("WEBDAV_PREFIX", "/test/dav")
	t.Setenv("WEBDAV_LOCK_BACKEND", "memory")
	h, err = Wrap(http.NewServeMux())
	if err != nil {
		t.Fatal(err)
	}
	if w := do(h, "GET", "http://example.test/api/users/me/webdav", "", true); w.Code != 403 {
		t.Fatal("insecure settings")
	}
	for _, scope := range []string{"null", "0", "-1", `"5"`, "1.5"} {
		w := do(h, "POST", api+"app-passwords", `{"label":"reader","scopeEntryId":`+scope+`}`, true)
		if w.Code != 400 {
			t.Errorf("invalid scope %s got %d", scope, w.Code)
		}
	}
	if w := do(h, "POST", api+"app-passwords", `{"label":"reader","wrongScope":1}`, true); w.Code != 400 {
		t.Fatal("unknown scope silently accepted")
	}
	if w := do(h, "POST", api+"webdav/directories", `{"path":"Apps/../Notes"}`, true); w.Code != 400 {
		t.Fatal("unsafe folder path")
	}
}

func TestBoundedPropertyXML(t *testing.T) {
	for body, want := range map[string]bool{
		`<propfind xmlns="DAV:"><allprop/></propfind>`:                  true,
		`<D:propfind xmlns:D="DAV:"><x:value/></D:propfind>`:            false,
		`<D:propfind xmlns:D="DAV:" xmlns:x=""><x:value/></D:propfind>`: false,
		`<x/><y/>`: false,
	} {
		r := httptest.NewRequest("PROPFIND", "https://example.test/dav/", strings.NewReader(body))
		if err := propertyBody(httptest.NewRecorder(), r); (err == nil) != want {
			t.Errorf("XML %q: %v", body, err)
		}
	}
}
