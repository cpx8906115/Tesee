package web

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveWithin(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "剧集")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, ok := resolveWithin(root, sub); !ok {
		t.Fatal("subdir should resolve")
	}
	if _, ok := resolveWithin(root, filepath.Join(sub, "..", "..", "etc")); ok {
		t.Fatal("traversal escape accepted")
	}
	if _, ok := resolveWithin(root, filepath.Join(link, "x.strm")); ok {
		t.Fatal("symlink escape accepted")
	}
	if _, ok := resolveWithin(root, filepath.Join(sub, "new.strm")); !ok {
		t.Fatal("new file inside root should resolve")
	}
}

func TestResolveWithinLinkActsOnLink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "keep.mkv")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.mkv")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	// Rename/delete resolution keeps the link path itself.
	got, ok := resolveWithinLink(root, link)
	if !ok || got != link {
		t.Fatalf("resolveWithinLink = %q,%v want link itself", got, ok)
	}
	// Traversal through a symlinked dir still escapes -> rejected.
	dirLink := filepath.Join(root, "escape")
	if err := os.Symlink(outside, dirLink); err != nil {
		t.Fatal(err)
	}
	if _, ok := resolveWithinLink(root, filepath.Join(dirLink, "keep.mkv")); ok {
		t.Fatal("through-symlink escape accepted")
	}
	// Deleting via the resolved link path leaves target intact.
	if err := os.Remove(got); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("target harmed: %v", err)
	}
}

// file_manager_root narrows browsing to a subdir of a library
// root; out-of-root / missing / "/" values fall back unchanged.
func TestApplyFileManagerRoot(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "电影")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	entries := []fileEntry{{Name: "媒体", Path: root, IsDir: true, Library: "媒体"}}
	roots := []string{root}

	// Valid subdir narrows to it.
	e, r := applyFileManagerRoot(entries, roots, sub)
	if len(r) != 1 || r[0] != sub || len(e) != 1 || e[0].Path != sub ||
		e[0].Library != "媒体" {
		t.Fatalf("subdir narrow: entries=%v roots=%v", e, r)
	}
	// Equal to the library root is allowed.
	if _, r := applyFileManagerRoot(entries, roots, root); len(r) != 1 || r[0] != root {
		t.Fatalf("equal root: %v", r)
	}
	// Empty keeps library roots.
	if _, r := applyFileManagerRoot(entries, roots, "  "); len(r) != 1 || r[0] != root {
		t.Fatalf("empty: %v", r)
	}
	// Outside, traversal, missing, file and "/" all fall back.
	outside := t.TempDir()
	file := filepath.Join(root, "a.strm")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		outside, filepath.Join(root, "..", "etc"),
		filepath.Join(root, "不存在"), file, "/",
	} {
		e, r := applyFileManagerRoot(entries, roots, bad)
		if len(r) != 1 || r[0] != root || len(e) != 1 || e[0].Path != root {
			t.Fatalf("bad %q must fall back: entries=%v roots=%v", bad, e, r)
		}
	}
	// A symlink escaping the root is rejected too.
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, r := applyFileManagerRoot(entries, roots, link); len(r) != 1 || r[0] != root {
		t.Fatalf("symlink escape must fall back: %v", r)
	}
}

// move/copy helpers: file, directory tree and symlink (link
// itself, target untouched); copy never overwrites.
func TestMoveCopyPath(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "剧集")
	if err := os.MkdirAll(filepath.Join(src, "S01"), 0o755); err != nil {
		t.Fatal(err)
	}
	ep := filepath.Join(src, "S01", "E01.strm")
	if err := os.WriteFile(ep, []byte("http://x"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "keep.mkv")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(src, "link.mkv")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(root, "副本")
	if err := copyPath(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "S01", "E01.strm")); err != nil ||
		string(b) != "http://x" {
		t.Fatalf("copied file: %q err=%v", b, err)
	}
	if target, err := os.Readlink(filepath.Join(dst, "link.mkv")); err != nil ||
		target != outside {
		t.Fatalf("copied symlink: %q err=%v", target, err)
	}
	// Copy onto an existing file must fail, not overwrite.
	if err := copyPath(ep, filepath.Join(dst, "S01", "E01.strm")); err == nil {
		t.Fatal("copy overwrite accepted")
	}
	moved := filepath.Join(root, "移动后")
	if err := movePath(dst, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("move left source behind")
	}
	if _, err := os.Stat(filepath.Join(moved, "S01", "E01.strm")); err != nil {
		t.Fatalf("moved file missing: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("symlink target harmed: %v", err)
	}
}
