package web

// File manager (Symedia parity, 2026-12-18): browse / rename /
// mkdir / delete strictly inside configured library roots.
// Paths outside a root (including symlink escapes) are rejected;
// a root itself can never be renamed or deleted.

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
)

type fileEntry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
	Ext     string    `json:"ext,omitempty"`
	Library string    `json:"library,omitempty"`
}

// resolveWithin returns the cleaned absolute path if it is root
// itself or inside root, resolving symlinks on both sides so a
// symlinked subdir cannot escape the library root.
func resolveWithin(root, path string) (string, bool) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	if real, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = real
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	// Resolve the longest existing prefix (the target itself for
	// browse/delete, its parent for rename/mkdir destinations).
	probe := abs
	for {
		if real, err := filepath.EvalSymlinks(probe); err == nil {
			abs = filepath.Join(real, strings.TrimPrefix(abs, probe))
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	abs = filepath.Clean(abs)
	if abs == rootAbs || strings.HasPrefix(abs, rootAbs+string(filepath.Separator)) {
		return abs, true
	}
	return "", false
}

func (d Deps) fileRoots(r *http.Request) ([]fileEntry, []string, error) {
	if d.Media == nil {
		return nil, nil, os.ErrNotExist
	}
	libs, err := d.Media.ListLibraries(r.Context())
	if err != nil {
		return nil, nil, err
	}
	var entries []fileEntry
	var roots []string
	seen := map[string]bool{}
	for _, lib := range libs {
		for _, root := range lib.Roots {
			if root.Path == "" || seen[root.Path] {
				continue
			}
			seen[root.Path] = true
			roots = append(roots, root.Path)
			st, err := os.Stat(root.Path)
			e := fileEntry{Name: lib.Name, Path: root.Path, IsDir: true, Library: lib.Name}
			if err == nil {
				e.ModTime = st.ModTime()
			}
			entries = append(entries, e)
		}
	}
	// file_manager_root (Symedia parity): when set, the file
	// manager's root narrows to that directory — but only inside
	// (or equal to) a library root; anything else falls back to
	// the library roots with a warning, never opens up to /.
	if d.Settings != nil {
		if configured, _ := d.Settings.Get(r.Context(),
			"file_manager_root", ""); strings.TrimSpace(configured) != "" {
			entries, roots = applyFileManagerRoot(entries, roots, configured)
		}
	}
	return entries, roots, nil
}

// applyFileManagerRoot narrows the file-manager roots to the
// configured directory when it resolves inside (or equal to)
// one of the library roots and is an existing directory.
// Otherwise it returns the inputs unchanged and logs a warning
// (once per distinct bad value — fileRoots runs per request).
func applyFileManagerRoot(entries []fileEntry, roots []string,
	configured string) ([]fileEntry, []string) {
	configured = strings.TrimSpace(configured)
	if configured == "" {
		return entries, roots
	}
	for i, root := range roots {
		resolved, ok := resolveWithin(root, configured)
		if !ok || resolved == string(filepath.Separator) {
			continue
		}
		st, err := os.Stat(resolved)
		if err != nil || !st.IsDir() {
			continue
		}
		name := filepath.Base(resolved)
		lib := ""
		if i < len(entries) {
			lib = entries[i].Library
		}
		return []fileEntry{{
				Name: name, Path: resolved, IsDir: true,
				ModTime: st.ModTime(), Library: lib,
			}},
			[]string{resolved}
	}
	warnFileManagerRootOnce(configured)
	return entries, roots
}

var fileManagerRootWarn struct {
	sync.Mutex
	last string
}

func warnFileManagerRootOnce(configured string) {
	fileManagerRootWarn.Lock()
	defer fileManagerRootWarn.Unlock()
	if fileManagerRootWarn.last == configured {
		return
	}
	fileManagerRootWarn.last = configured
	slog.Warn("文件管理根目录设置不在媒体库根目录内或不存在，已回退媒体库根目录",
		"file_manager_root", configured)
}

// resolveWithinLink resolves path for operations ON the final
// component itself (rename/delete): the parent directory is
// symlink-resolved and must stay inside root, but the final
// component is kept literal, so renaming/deleting a symlink
// inside the library acts on the link, never its target
// (previously EvalSymlinks on the whole path made delete
// RemoveAll the target tree). Traversal THROUGH a symlinked
// dir still escapes via the parent resolution and is rejected;
// browse/mkdir keep using resolveWithin.
func resolveWithinLink(root, path string) (string, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	parent, ok := resolveWithin(root, filepath.Dir(abs))
	if !ok {
		return "", false
	}
	return filepath.Join(parent, filepath.Base(abs)), true
}

func (d Deps) resolveFilePath(r *http.Request, path string) (string, bool) {
	_, roots, err := d.fileRoots(r)
	if err != nil {
		return "", false
	}
	for _, root := range roots {
		if resolved, ok := resolveWithin(root, path); ok {
			return resolved, true
		}
	}
	return "", false
}

// resolveFileLinkPath is resolveFilePath for rename/delete
// (link-itself semantics, see resolveWithinLink).
func (d Deps) resolveFileLinkPath(r *http.Request, path string) (string, bool) {
	_, roots, err := d.fileRoots(r)
	if err != nil {
		return "", false
	}
	for _, root := range roots {
		if resolved, ok := resolveWithinLink(root, path); ok {
			return resolved, true
		}
	}
	return "", false
}

func (d Deps) listFiles(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	roots, _, err := d.fileRoots(r)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "读取媒体库根目录失败"})
		return
	}
	if path == "" {
		httpx.WriteJSON(w, 200, map[string]any{"path": "", "parent": "", "entries": roots})
		return
	}
	resolved, ok := d.resolveFilePath(r, path)
	if !ok {
		httpx.WriteJSON(w, 403, map[string]string{"error": "路径不在媒体库根目录内"})
		return
	}
	des, err := os.ReadDir(resolved)
	if err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": "目录读取失败"})
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	entries := make([]fileEntry, 0, len(des))
	for _, de := range des {
		if q != "" && !strings.Contains(strings.ToLower(de.Name()), q) {
			continue
		}
		e := fileEntry{Name: de.Name(), Path: filepath.Join(resolved, de.Name()),
			IsDir: de.IsDir(), Ext: strings.ToLower(strings.TrimPrefix(filepath.Ext(de.Name()), "."))}
		if info, err := de.Info(); err == nil {
			e.Size = info.Size()
			e.ModTime = info.ModTime()
		}
		entries = append(entries, e)
		if len(entries) >= 1000 {
			break
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	parent := filepath.Dir(resolved)
	if _, ok := d.resolveFilePath(r, parent); !ok {
		parent = ""
	}
	httpx.WriteJSON(w, 200, map[string]any{"path": resolved, "parent": parent, "entries": entries})
}

type fileOpRequest struct {
	Path string `json:"path"`
	Name string `json:"name"`
	// Dest is the move/copy destination: a full target path, or
	// an existing directory to move/copy into (basename kept).
	Dest string `json:"dest"`
}

func (d Deps) fileOp(w http.ResponseWriter, r *http.Request) {
	var req fileOpRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": "请求无效"})
		return
	}
	op := r.PathValue("op")
	resolve := d.resolveFilePath
	if op == "rename" || op == "delete" || op == "move" || op == "copy" {
		resolve = d.resolveFileLinkPath
	}
	resolved, ok := resolve(r, strings.TrimSpace(req.Path))
	if !ok {
		httpx.WriteJSON(w, 403, map[string]string{"error": "路径不在媒体库根目录内"})
		return
	}
	_, roots, _ := d.fileRoots(r)
	isRoot := false
	for _, root := range roots {
		if rr, ok := resolveWithin(root, root); ok && rr == resolved {
			isRoot = true
		}
	}
	switch op {
	case "mkdir":
		name := strings.TrimSpace(req.Name)
		if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
			httpx.WriteJSON(w, 400, map[string]string{"error": "文件夹名称无效"})
			return
		}
		target := filepath.Join(resolved, name)
		if _, ok := d.resolveFilePath(r, target); !ok {
			httpx.WriteJSON(w, 403, map[string]string{"error": "目标不在媒体库根目录内"})
			return
		}
		if err := os.Mkdir(target, 0o755); err != nil {
			httpx.WriteJSON(w, 400, map[string]string{"error": "创建失败：" + err.Error()})
			return
		}
	case "rename":
		if isRoot {
			httpx.WriteJSON(w, 400, map[string]string{"error": "媒体库根目录不能重命名"})
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
			httpx.WriteJSON(w, 400, map[string]string{"error": "新名称无效"})
			return
		}
		target := filepath.Join(filepath.Dir(resolved), name)
		if _, ok := d.resolveFileLinkPath(r, target); !ok {
			httpx.WriteJSON(w, 403, map[string]string{"error": "目标不在媒体库根目录内"})
			return
		}
		if _, err := os.Lstat(target); err == nil {
			httpx.WriteJSON(w, 409, map[string]string{"error": "同名文件已存在"})
			return
		}
		if err := os.Rename(resolved, target); err != nil {
			httpx.WriteJSON(w, 400, map[string]string{"error": "重命名失败：" + err.Error()})
			return
		}
	case "delete":
		if isRoot {
			httpx.WriteJSON(w, 400, map[string]string{"error": "媒体库根目录不能删除"})
			return
		}
		var err error
		if fi, lerr := os.Lstat(resolved); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			err = os.Remove(resolved) // link itself, target untouched
		} else {
			err = os.RemoveAll(resolved)
		}
		if err != nil {
			httpx.WriteJSON(w, 400, map[string]string{"error": "删除失败：" + err.Error()})
			return
		}
	case "move", "copy":
		if isRoot {
			httpx.WriteJSON(w, 400, map[string]string{"error": "媒体库根目录不能移动或复制"})
			return
		}
		dest, status, msg := d.resolveFileDest(r, resolved, strings.TrimSpace(req.Dest))
		if msg != "" {
			httpx.WriteJSON(w, status, map[string]string{"error": msg})
			return
		}
		var err error
		if op == "move" {
			err = movePath(resolved, dest)
		} else {
			err = copyPath(resolved, dest)
		}
		if err != nil {
			httpx.WriteJSON(w, 400, map[string]string{
				"error": map[string]string{"move": "移动失败：", "copy": "复制失败："}[op] + err.Error()})
			return
		}
		httpx.WriteJSON(w, 200, map[string]any{"ok": true, "path": dest})
		return
	default:
		httpx.WriteJSON(w, 404, map[string]string{"error": "未知操作"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"ok": true})
}

// resolveFileDest validates a move/copy destination: inside a
// library root (symlink-parent resolved, final component literal),
// not the source itself, not inside the source directory, and not
// already existing (409 conflict, never overwrite). A dest that is
// an existing directory means "into that directory".
func (d Deps) resolveFileDest(r *http.Request, src, dest string) (string, int, string) {
	if dest == "" {
		return "", 400, "缺少目标路径 dest"
	}
	resolved, ok := d.resolveFileLinkPath(r, dest)
	if !ok {
		return "", 403, "目标不在媒体库根目录内"
	}
	if fi, err := os.Stat(resolved); err == nil && fi.IsDir() {
		resolved = filepath.Join(resolved, filepath.Base(src))
		if _, ok := d.resolveFileLinkPath(r, resolved); !ok {
			return "", 403, "目标不在媒体库根目录内"
		}
	}
	if resolved == src {
		return "", 400, "目标与源相同"
	}
	if strings.HasPrefix(resolved, src+string(filepath.Separator)) {
		return "", 400, "不能移动或复制到自身内部"
	}
	if _, err := os.Lstat(resolved); err == nil {
		return "", 409, "目标已存在"
	}
	if fi, err := os.Stat(filepath.Dir(resolved)); err != nil || !fi.IsDir() {
		return "", 400, "目标目录不存在"
	}
	return resolved, 200, ""
}

// movePath renames, falling back to copy+delete across devices
// (library roots may span mounts). The fallback only deletes the
// source after a complete copy.
func movePath(src, dest string) error {
	if err := os.Rename(src, dest); err == nil {
		return nil
	} else if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := copyPath(src, dest); err != nil {
		_ = os.RemoveAll(dest)
		return err
	}
	if fi, err := os.Lstat(src); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return os.Remove(src)
	}
	return os.RemoveAll(src)
}

// copyPath copies a file, symlink (as a link, target untouched)
// or directory tree. dest must not exist (checked by caller; the
// O_EXCL create keeps that true under races for files).
func copyPath(src, dest string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dest)
	case fi.IsDir():
		if err := os.Mkdir(dest, fi.Mode().Perm()); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := copyPath(filepath.Join(src, e.Name()),
				filepath.Join(dest, e.Name())); err != nil {
				return err
			}
		}
		return nil
	case fi.Mode().IsRegular():
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			_ = os.Remove(dest)
			return err
		}
		return out.Close()
	default:
		return errors.New("不支持的文件类型")
	}
}
