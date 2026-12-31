package filesystem

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func newSearchFS(t *testing.T, names ...string) *Filesystem {
	t.Helper()
	fs, root := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(root.root) })
	for _, name := range names {
		p := filepath.Join(fs.Path(), name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("hostname test\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return fs
}

func TestFileSearchOrderAndScope(t *testing.T) {
	fs := newSearchFS(t, "world/abc/abc.cfg", "world/abc/other.cfg", "world/.hidden/abc.cfg",
		"world/abc.cfg", "world/z/abc.cfg", "world/zzz-abc/example.txt", "world/z/abc/abc.cfg",
		"outside/abc.cfg", "world/z/Сервер #1.cfg")
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{" AbC ", []string{"abc", "zzz-abc", "abc.cfg", ".hidden/abc.cfg", "abc/abc.cfg", "z/abc", "z/abc.cfg", "z/abc/abc.cfg"}},
		{"WORLD/aBc/o", []string{"abc/other.cfg"}},
		{"СЕРВЕР #1", []string{"z/Сервер #1.cfg"}},
		{"*.cfg", nil},
	} {
		got, err := fs.Search(t.Context(), SearchRequest{Directory: "/world", Query: tc.query})
		if err != nil || got.Cursor != nil || got.Incomplete {
			t.Fatalf("query %q returned %+v, %v", tc.query, got, err)
		}
		var names []string
		for _, file := range got.Files {
			names = append(names, strings.TrimPrefix(filepath.Join(file.Parent, file.Name()), "/world/"))
		}
		if !slices.Equal(names, tc.want) {
			t.Fatalf("query %q got %v, want %v", tc.query, names, tc.want)
		}
	}
}

func TestFileSearchNoFollow(t *testing.T) {
	fs := newSearchFS(t, "safe/sub/outside.txt")
	for name, target := range map[string]string{"link": "safe", "external": t.TempDir(), "cycle": ".", "broken": "missing"} {
		if err := os.Symlink(target, filepath.Join(fs.Path(), name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mkfifo(filepath.Join(fs.Path(), "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"link", "external", "cycle", "broken", "pipe", "outside"} {
		got, err := fs.Search(t.Context(), SearchRequest{Directory: "/", Query: query})
		if err != nil || len(got.Files) != 1 || got.Incomplete {
			t.Fatalf("query %q got %+v, %v", query, got, err)
		}
		file := got.Files[0]
		if query == "outside" {
			if file.Parent != "/safe/sub" {
				t.Fatal(file.Parent)
			}
		} else if file.Mimetype != "application/octet-stream" || file.Mode().IsRegular() {
			t.Fatalf("followed %q", query)
		}
	}
	for _, dir := range []string{"/link", "/link/sub", "/external", "/cycle", "/missing", "/safe/sub/outside.txt"} {
		if _, err := fs.Search(t.Context(), SearchRequest{Directory: dir, Query: "outside"}); !errors.Is(err, ErrSearchDirectory) {
			t.Fatalf("accepted %q: %v", dir, err)
		}
	}
}

func TestFileSearchPreservesSpaces(t *testing.T) {
	fs := newSearchFS(t, " dir / file.cfg ", " dir /file.cfg")
	page, err := fs.Search(t.Context(), SearchRequest{Directory: "/ dir ", Query: " cfg "})
	if err != nil || page.Incomplete || len(page.Files) != 2 || page.Files[0].Parent != "/ dir " ||
		page.Files[0].Name() != " file.cfg " || page.Files[1].Name() != "file.cfg" {
		t.Fatalf("changed significant spaces: %+v, %v", page, err)
	}
}

func TestFileSearchAccessAndLimits(t *testing.T) {
	fs := newSearchFS(t, "file.cfg", "bad\\name.cfg")
	for _, req := range []SearchRequest{
		{Directory: "/", Query: " ёж "}, {Directory: "/", Query: strings.Repeat("x", 256)},
		{Directory: "/../outside", Query: "abc"}, {Directory: "/a/../b", Query: "abc"},
		{Directory: "relative", Query: "abc"}, {Directory: "/a\x00b", Query: "abc"},
	} {
		if _, err := fs.Search(t.Context(), req); !errors.Is(err, ErrSearchInvalid) {
			t.Fatalf("accepted %+v: %v", req, err)
		}
	}
	req := SearchRequest{Directory: "/", Query: "cfg"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := fs.Search(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	fs.searchLock.Lock()
	if _, err := fs.Search(t.Context(), req); !errors.Is(err, ErrSearchBusy) {
		t.Fatal(err)
	}
	fs.searchLock.Unlock()
	page, err := fs.Search(t.Context(), req)
	if err != nil || !page.Incomplete || len(page.Files) != 1 || page.Files[0].Name() != "file.cfg" {
		t.Fatalf("unsafe filename handling: %+v, %v", page, err)
	}
}

func TestFileSearchCursor(t *testing.T) {
	fs := newSearchFS(t, "sub/file.cfg")
	for i := 0; i <= searchWindow; i++ {
		if err := os.WriteFile(filepath.Join(fs.Path(), fmt.Sprintf("%04d.cfg", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	req := SearchRequest{Directory: "/", Query: "cfg"}
	first, err := fs.Search(t.Context(), req)
	if err != nil || len(first.Files) != searchPageSize || first.Cursor == nil || first.Incomplete {
		t.Fatalf("first page len=%d cursor=%v incomplete=%v err=%v", len(first.Files), first.Cursor, first.Incomplete, err)
	}
	for _, wrong := range []struct {
		fs         *Filesystem
		query, dir string
	}{
		{fs, "else", "/"}, {fs, "cfg", "/sub"}, {newSearchFS(t), "cfg", "/"},
	} {
		if _, err := wrong.fs.Search(t.Context(), SearchRequest{Directory: wrong.dir, Query: wrong.query, Cursor: *first.Cursor}); !errors.Is(err, ErrSearchExpired) {
			t.Fatalf("cursor crossed scope: %v", err)
		}
	}
	page := first
	for i := 0; ; {
		for _, file := range page.Files {
			want := fmt.Sprintf("%04d.cfg", i)
			if i == searchWindow+1 {
				want = "sub/file.cfg"
			}
			if got := filepath.Join(file.Parent, file.Name()); got != "/"+want {
				t.Fatalf("position %d: %s vs %s", i, got, want)
			}
			i++
		}
		if page.Cursor == nil {
			if i != searchWindow+2 {
				t.Fatalf("got %d files", i)
			}
			break
		}
		req.Cursor = *page.Cursor
		page, err = fs.Search(t.Context(), req)
		if err != nil || len(page.Files) > searchPageSize || page.Incomplete {
			t.Fatalf("page len=%d incomplete=%v err=%v", len(page.Files), page.Incomplete, err)
		}
	}
	req.Cursor = *first.Cursor
	if _, err = fs.Search(t.Context(), req); !errors.Is(err, ErrSearchExpired) {
		t.Fatalf("cursor replay: %v", err)
	}
}

func TestFileSearchResumePartialDirectory(t *testing.T) {
	fs := newSearchFS(t, "sub/one.txt", "sub/two.txt")
	req := SearchRequest{Directory: "/sub", Query: "txt"}
	start := func() string {
		s := &fileSearch{fs: fs, root: req.Directory, query: req.Query, queue: []string{req.Directory}}
		if err := s.visit(t.Context(), time.Now().Add(-time.Second), make([]byte, 8192), &SearchPage{}); err != nil {
			t.Fatal(err)
		}
		if s.current.offset == 0 {
			t.Fatal("expected suspended directory")
		}
		return s.save()
	}
	req.Cursor = start()
	got, err := fs.Search(t.Context(), req)
	if err != nil || got.Cursor != nil || len(got.Files) != 2 || got.Incomplete {
		t.Fatalf("resume: %+v, %v", got, err)
	}
	req.Cursor = start()
	if err := os.Rename(filepath.Join(fs.Path(), "sub"), filepath.Join(fs.Path(), "renamed")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("renamed", filepath.Join(fs.Path(), "sub")); err != nil {
		t.Fatal(err)
	}
	if _, err = fs.Search(t.Context(), req); !errors.Is(err, ErrSearchExpired) {
		t.Fatalf("cursor followed replacement: %v", err)
	}
}

func TestFileSearchTruncateInvalidatesCursors(t *testing.T) {
	fs := newSearchFS(t, "sub/file.cfg")
	s := &fileSearch{fs: fs, root: "/", query: "cfg", queue: []string{"/"}}
	req := SearchRequest{Directory: "/", Query: "cfg", Cursor: s.save()}
	if err := fs.TruncateRootDirectory(); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Search(t.Context(), req); !errors.Is(err, ErrSearchExpired) {
		t.Fatalf("cursor survived root replacement: %v", err)
	}
	req.Cursor = ""
	if page, err := fs.Search(t.Context(), req); err != nil || len(page.Files) != 0 {
		t.Fatalf("expected a fresh empty root, got %+v and %v", page, err)
	}
}

func TestFileSearchDetectsChangedRoot(t *testing.T) {
	fs := newSearchFS(t, "sub/file.cfg")
	s := &fileSearch{fs: fs, root: "/", query: "cfg", queue: []string{"/"}}
	if err := s.visit(t.Context(), time.Now().Add(time.Second), make([]byte, 8192), &SearchPage{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.queue, []string{"/sub"}) {
		t.Fatalf("unexpected queue: %v", s.queue)
	}
	req := SearchRequest{Directory: "/", Query: "cfg", Cursor: s.save()}
	now := time.Now().Add(time.Minute)
	if err := os.Chtimes(fs.Path(), now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Search(t.Context(), req); !errors.Is(err, ErrSearchExpired) {
		t.Fatalf("stale root: %v", err)
	}
}
