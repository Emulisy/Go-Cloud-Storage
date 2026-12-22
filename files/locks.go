// Package files coordinates REST and DAV mutations in one server process.
package files

import (
	"crypto/rand"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/webdav"
)

type lock struct {
	token   string
	shared  bool
	backend webdav.LockSystem
	details webdav.LockDetails
	expires time.Time
}

// Locks wraps the library's lock tree. Expose opaque tokens, track expiration
// and roots for cross-protocol checks, including locked descendants.
type Locks struct {
	webdav.LockSystem
	active   map[string]lock
	Resource string
}

type shard struct {
	sync.Mutex
	users map[int64]*Locks
}

var groups [128]shard

// WithLocks keeps lock creation, refresh, validation and metadata commit
// indivisible. Never call it while streaming a request or a download.
func WithLocks(uid int64, fn func(*Locks) error) error {
	g := &groups[uid%int64(len(groups))]
	g.Lock()
	defer g.Unlock()
	if g.users == nil {
		g.users = make(map[int64]*Locks)
	}
	now := time.Now()
	for id, l := range g.users {
		for token, a := range l.active {
			if !now.Before(a.expires) {
				delete(l.active, token)
			}
		}
		if len(l.active) == 0 {
			delete(g.users, id)
		}
	}
	l := g.users[uid]
	if l == nil {
		l = &Locks{LockSystem: webdav.NewMemLS(), active: make(map[string]lock)}
	}
	l.Resource = ""
	err := fn(l)
	if len(l.active) > 0 {
		g.users[uid] = l
	} else {
		delete(g.users, uid)
	}
	return err
}

func lifetime(d time.Duration) time.Duration {
	if d <= 0 || d > time.Hour {
		return time.Hour
	}
	return d
}
func (l *Locks) Create(now time.Time, d webdav.LockDetails) (string, error) {
	return l.Acquire(now, d, false)
}

// x/net provides exclusive lock trees. Give each shared holder its own
// lease, rejecting overlap with any exclusive root in the account.
func (l *Locks) Acquire(now time.Time, d webdav.LockDetails, shared bool) (string, error) {
	if len(l.active) >= 1024 {
		return "", webdav.ErrLocked
	}
	d.Duration = lifetime(d.Duration)
	for _, a := range l.active {
		if shared && a.shared {
			continue
		}
		if applies(a, d.Root) || !d.ZeroDepth && below(a.details.Root, d.Root) {
			return "", webdav.ErrLocked
		}
	}
	backend := l.LockSystem
	if shared {
		backend = webdav.NewMemLS()
	}
	internal, err := backend.Create(now, d)
	if err != nil {
		return "", err
	}
	token := "opaquelocktoken:" + rand.Text()
	l.active[token] = lock{internal, shared, backend, d, now.Add(d.Duration)}
	return token, nil
}
func (l *Locks) Unlock(now time.Time, token string) error {
	a, ok := l.active[token]
	if !ok || a.details.Root != l.Resource {
		return webdav.ErrNoSuchLock
	}
	err := a.backend.Unlock(now, a.token)
	if err == nil {
		delete(l.active, token)
	}
	return err
}
func (l *Locks) Refresh(now time.Time, token string, d time.Duration) (webdav.LockDetails, error) {
	a, ok := l.active[token]
	if !ok || !applies(a, l.Resource) {
		return webdav.LockDetails{}, webdav.ErrNoSuchLock
	}
	details, err := a.backend.Refresh(now, a.token, lifetime(d))
	if err == nil {
		a.details = details
		a.expires = now.Add(details.Duration)
		l.active[token] = a
	}
	return details, err
}

func below(p, root string) bool { return strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/") }
func applies(a lock, p string) bool {
	return a.details.Root == p || (!a.details.ZeroDepth && below(p, a.details.Root))
}
func (l *Locks) Matches(token, p string) bool {
	a, ok := l.active[token]
	return ok && applies(a, p)
}
func (l *Locks) Check(p string, tree bool, tokens map[string]bool) error {
	// One valid token suffices for overlapping shared locks. A recursive
	// operation must also cover separately locked descendants.
	needed := map[string]bool{}
	for t, a := range l.active {
		root := a.details.Root
		if applies(a, p) {
			root = p
		} else if !tree || !below(root, p) {
			continue
		}
		needed[root] = needed[root] || tokens[t]
	}
	for _, covered := range needed {
		if !covered {
			return webdav.ErrLocked
		}
	}
	return nil
}
func (l *Locks) Forget(p string) {
	for t, a := range l.active {
		if a.details.Root == p || below(a.details.Root, p) {
			a.backend.Unlock(time.Now(), a.token)
			delete(l.active, t)
		}
	}
}

type ActiveLock struct {
	Token, Root, OwnerXML string
	Shared                bool
	DepthZero             bool
	Expires               time.Time
}

func (l *Locks) Describe(token string) ActiveLock {
	a := l.active[token]
	return ActiveLock{Token: token, Root: a.details.Root, OwnerXML: a.details.OwnerXML, Shared: a.shared, DepthZero: a.details.ZeroDepth, Expires: a.expires}
}

// Snapshot returns this account's locks without holding a mutex during XML output.
func (l *Locks) Snapshot(clientPath func(string) (string, bool)) map[string][]ActiveLock {
	result := map[string][]ActiveLock{}
	for token, a := range l.active {
		if root, ok := clientPath(a.details.Root); ok {
			lock := l.Describe(token)
			lock.Root = root
			result[root] = append(result[root], lock)
		}
	}
	return result
}
