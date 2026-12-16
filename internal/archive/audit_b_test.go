package archive

import (
	"os"
	"path/filepath"
	"testing"
)

// Audit B: moveFile never overwrites an existing target (the
// old Rename path silently replaced a target that appeared
// after the conflict check).
func TestMoveFileNoOverwrite(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mkv")
	dst := filepath.Join(dir, "dst.mkv")
	if err := os.WriteFile(src, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := moveFile(src, dst); err == nil {
		t.Fatal("moveFile overwrote existing target")
	}
	if b, _ := os.ReadFile(dst); string(b) != "old" {
		t.Fatalf("target = %q, want old", b)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source vanished on failed move: %v", err)
	}
	// Normal move still works.
	dst2 := filepath.Join(dir, "dst2.mkv")
	if err := moveFile(src, dst2); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst2); string(b) != "new" {
		t.Fatalf("moved = %q", b)
	}
}

// Audit B: a symlinked subdir inside the target root must not
// let containedJoin escape the root.
func TestContainedJoinSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := containedJoin(root, "link/evil.mkv"); err == nil {
		t.Fatal("symlink escape allowed")
	}
	if _, err := containedJoin(root, "剧集/示例剧/S01E01.mkv"); err != nil {
		t.Fatalf("normal relpath rejected: %v", err)
	}
	if _, err := containedJoin(root, "../evil.mkv"); err == nil {
		t.Fatal("lexical escape allowed")
	}
}
