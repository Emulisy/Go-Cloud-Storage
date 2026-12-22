package files

import (
	"context"
	"errors"
	"goCloudStorage/db"
	"golang.org/x/net/webdav"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSyncPathsAndProtectedRoot(t *testing.T) {
	ctx := context.Background()
	for _, p := range []string{"/", "/a//b", "/a/../b", "/a/", "/a\x00b", "/bad\xff", "/a\n", "/" + strings.Repeat("中", 86), strings.Repeat("/x", db.MaxDepth)} {
		if _, err := EnsureDirectory(ctx, 1, p); !errors.Is(err, os.ErrInvalid) {
			t.Errorf("accepted %q", p)
		}
	}
	if !ValidPath("/Apps/阅读 备份") || !ValidPath(strings.Repeat("/x", db.MaxDepth)) {
		t.Error("valid path rejected")
	}
	for _, c := range []Change{{Method: "DELETE", Source: "/"}, {Method: "MOVE", Source: "/", Target: "/x"}, {Method: "COPY", Source: "/x", Target: "/"}} {
		if _, err := c.Apply(ctx, db.DAVAccess{}, nil); !errors.Is(err, os.ErrPermission) {
			t.Errorf("root mutation %+v", c)
		}
	}
}

func TestScopedLockDiscovery(t *testing.T) {
	WithLocks(444, func(l *Locks) error {
		for _, p := range []string{"/Apps", "/Apps/Notes/a", "/Apps/Notes2/b"} {
			if _, err := l.Create(time.Now(), webdav.LockDetails{Root: p, ZeroDepth: true}); err != nil {
				t.Fatal(err)
			}
		}
		defer l.Forget("/")
		locks := l.Snapshot(func(p string) (string, bool) {
			suffix, ok := strings.CutPrefix(p, "/Apps/Notes/")
			return "/" + suffix, ok
		})
		if len(locks) != 1 || len(locks["/a"]) != 1 || locks["/a"][0].Root != "/a" || l.Check("/Apps/Notes/a", false, nil) != webdav.ErrLocked {
			t.Fatal("invalid snapshot or lost lock")
		}
		return nil
	})
}

func TestLockScopeAndExpiry(t *testing.T) {
	var token string
	WithLocks(111, func(l *Locks) error {
		d := webdav.LockDetails{Root: "/dir", Duration: time.Minute}
		var err error
		token, err = l.Create(time.Now(), d)
		if err != nil {
			t.Fatal(err)
		}
		if l.Check("/dir/file", false, nil) != webdav.ErrLocked || l.Check("/dir2", false, nil) != nil || l.Check("/", true, nil) != webdav.ErrLocked {
			t.Fatal("bad hierarchy")
		}
		if l.Check("/dir/file", false, map[string]bool{token: true}) != nil {
			t.Fatal("token rejected")
		}
		return nil
	})
	WithLocks(222, func(l *Locks) error {
		if l.Matches(token, "/dir") || l.Check("/dir", true, nil) != nil {
			t.Fatal("lock crosses user boundary")
		}
		return nil
	})
	WithLocks(111, func(l *Locks) error {
		l.Resource = "/other"
		if !errors.Is(l.Unlock(time.Now(), token), webdav.ErrNoSuchLock) {
			t.Fatal("wrong root accepted")
		}
		l.Resource = "/dir"
		if err := l.Unlock(time.Now(), token); err != nil {
			t.Fatal(err)
		}
		_, err := l.Create(time.Now().Add(-time.Minute), webdav.LockDetails{Root: "/expired", Duration: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return nil
	})
	WithLocks(111, func(l *Locks) error {
		if l.Check("/expired", false, nil) != nil {
			t.Fatal("expired lock still active")
		}
		return nil
	})
}

func TestSharedLockOwnership(t *testing.T) {
	WithLocks(333, func(l *Locks) error {
		d := webdav.LockDetails{Root: "/shared", Duration: time.Minute}
		one, err := l.Acquire(time.Now(), d, true)
		if err != nil {
			t.Fatal(err)
		}
		two, err := l.Acquire(time.Now(), d, true)
		if err != nil || one == two {
			t.Fatal("shared leases not independent")
		}
		if _, err = l.Create(time.Now(), d); err != webdav.ErrLocked {
			t.Fatal("exclusive lock overlapped shared locks")
		}
		if l.Check("/shared/file", false, map[string]bool{one: true}) != nil {
			t.Fatal("shared holder denied")
		}
		l.Resource = "/shared"
		if err = l.Unlock(time.Now(), one); err != nil {
			t.Fatal(err)
		}
		if l.Check("/shared", false, map[string]bool{one: true}) != webdav.ErrLocked {
			t.Fatal("stale token accepted")
		}
		return l.Unlock(time.Now(), two)
	})
}
