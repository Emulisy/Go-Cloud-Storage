package webdav

import (
	"errors"
	"goCloudStorage/db"
	"goCloudStorage/files"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func (s *server) resource(u *url.URL) (string, error) {
	raw := strings.ToLower(u.EscapedPath())
	if strings.Contains(raw, "%2f") || strings.Contains(raw, "%5c") {
		return "", os.ErrInvalid
	}
	if u.Path != s.base && !strings.HasPrefix(u.Path, s.base+"/") {
		return "", os.ErrPermission
	}
	p := strings.TrimPrefix(u.Path, s.base)
	if strings.Contains(p, "//") {
		return "", os.ErrInvalid
	}
	p = cleanPath(p)
	if !files.ValidPath(p) {
		return "", os.ErrInvalid
	}
	return p, nil
}
func (s *server) destination(r *http.Request, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !strings.HasPrefix(u.Path, "/") {
		return "", os.ErrInvalid
	}
	if u.Host != "" || u.Scheme != "" {
		if u.Scheme != "https" || !strings.EqualFold(u.Host, r.Host) {
			return "", os.ErrPermission
		}
	}
	return s.resource(u)
}

func tagMatches(list, tag string, weak bool) bool {
	if tag == "" {
		return false
	}
	for _, item := range strings.Split(list, ",") {
		item = strings.TrimSpace(item)
		if weak {
			item = strings.TrimPrefix(item, "W/")
		}
		if item == "*" || item == tag {
			return true
		}
	}
	return false
}

func preconditions(r *http.Request, e db.Entry) error {
	tag := ""
	if e.ID != 0 {
		tag, _ = info{e}.ETag(r.Context())
	}
	if match := r.Header.Get("If-Match"); match != "" {
		if !tagMatches(match, tag, false) {
			return db.ErrPrecondition
		}
	} else if t, err := http.ParseTime(r.Header.Get("If-Unmodified-Since")); err == nil && e.Modified.Truncate(time.Second).After(t) {
		return db.ErrPrecondition
	}
	if tagMatches(r.Header.Get("If-None-Match"), tag, true) {
		return db.ErrPrecondition
	}
	return nil
}

// The library's in-memory Confirm only matches positive tokens. Evaluate
// tagged and untagged DAV If lists for the transactional write methods.
// Lists for one resource are alternatives. Conditions within a list all apply.
func (s *server) conditions(r *http.Request, src string) func(db.Tree, *files.Locks, db.Entry) (map[string]bool, error) {
	return func(tree db.Tree, l *files.Locks, e db.Entry) (map[string]bool, error) {
		if err := preconditions(r, e); err != nil {
			return nil, err
		}
		input := strings.TrimSpace(r.Header.Get("If"))
		if input == "" {
			return nil, nil
		}
		if len(input) > 8192 {
			return nil, os.ErrInvalid
		}
		tokens := map[string]bool{}
		tagged := input[0] == '<'
		for input != "" {
			p := src
			entry := e
			if tagged {
				raw, rest, ok := bracket(input, "<", ">")
				if !ok {
					return nil, os.ErrInvalid
				}
				input = rest
				var err error
				p, err = s.destination(r, raw)
				if err != nil {
					return nil, err
				}
				entry, err = tree.Lookup(r.Context(), p)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
			}
			tag := ""
			if entry.ID != 0 {
				tag, _ = info{entry}.ETag(r.Context())
			}
			if !strings.HasPrefix(input, "(") {
				return nil, os.ErrInvalid
			}
			matched := false
			for strings.HasPrefix(input, "(") {
				input = strings.TrimSpace(input[1:])
				valid, any := true, false
				var supplied []string
				for !strings.HasPrefix(input, ")") {
					negate := strings.HasPrefix(input, "Not ")
					if negate {
						input = strings.TrimSpace(input[4:])
					}
					var yes bool
					if token, rest, ok := bracket(input, "<", ">"); ok {
						input = rest
						_, visible := tree.ClientPath(l.Describe(token).Root)
						yes = visible && l.Matches(token, tree.AccountPath(p))
						if !negate && yes {
							supplied = append(supplied, token)
						}
					} else if etag, rest, ok := bracket(input, "[", "]"); ok {
						input = rest
						yes = tag != "" && tag == strings.TrimPrefix(etag, "W/")
					} else {
						return nil, os.ErrInvalid
					}
					any = true
					valid = valid && (negate != yes)
				}
				if !any {
					return nil, os.ErrInvalid
				}
				input = strings.TrimSpace(input[1:])
				if valid {
					matched = true
					for _, token := range supplied {
						tokens[token] = true
					}
				}
			}
			if !matched {
				return nil, db.ErrPrecondition
			}
			if !tagged && input != "" {
				return nil, os.ErrInvalid
			}
		}
		return tokens, nil
	}
}

func bracket(in, left, right string) (string, string, bool) {
	if !strings.HasPrefix(in, left) {
		return "", "", false
	}
	value, rest, ok := strings.Cut(in[1:], right)
	return value, strings.TrimSpace(rest), ok && value != ""
}
