package db

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestScopedRoot(t *testing.T) {
	tree := Tree{root: Entry{ID: 29, Name: "阅读"}, prefix: "/Apps/阅读"}
	e, err := tree.Lookup(context.Background(), "/")
	if err != nil || e.ID != 29 || e.Name != "/" || !e.Dir() {
		t.Fatalf("root %v %v", e, err)
	}
	for virtual, real := range map[string]string{"/": "/Apps/阅读", "/file": "/Apps/阅读/file", "/a/b": "/Apps/阅读/a/b"} {
		if tree.AccountPath(virtual) != real {
			t.Errorf("account path %q", virtual)
		}
		if p, visible := tree.ClientPath(real); !visible || p != virtual {
			t.Errorf("client path %q", real)
		}
		full := Tree{}
		if p, ok := full.ClientPath(real); !ok || p != real || full.AccountPath(real) != real {
			t.Errorf("full access path %q", real)
		}
	}
	for _, real := range []string{"/", "/Apps", "/Apps/阅读器", "/Apps/Notes/data"} {
		if _, visible := tree.ClientPath(real); visible {
			t.Errorf("exposed %q", real)
		}
	}
}

func TestAlias(t *testing.T) {
	for _, c := range []struct {
		name    string
		attempt int
		want    string
	}{
		{"报告.pdf", 0, "报告.pdf"}, {"报告.pdf", 1, "报告 (42).pdf"}, {"报告.pdf", 2, "报告 (42-2).pdf"},
		{"..", 0, "_"}, {"a/b\\c", 0, "a_b_c"}, {".profile", 1, ".profile (42)"},
	} {
		if got := alias(c.name, 42, c.attempt); got != c.want {
			t.Errorf("%q got %q", c.name, got)
		}
	}
	long := alias(strings.Repeat("中", 254)+".txt", 42, 1)
	if len(long) > 255 || !utf8.ValidString(long) || !strings.HasSuffix(long, " (42).txt") {
		t.Fatal("invalid long alias")
	}
}
