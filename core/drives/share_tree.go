package drives

import (
	"context"
	"fmt"
	"strings"
)

// Share tree (P0 A4): recursive read of a share's contents so a
// candidate pack can be previewed and only the missing episodes
// transferred, instead of the whole pack every time. Reading is
// bounded (depth / node / directory caps); hitting a cap sets
// Truncated and the caller must say so — a partial tree must
// never be presented as the complete share.

const (
	shareTreeMaxDepth = 6
	shareTreeMaxNodes = 2000
	shareTreeMaxDirs  = 200
)

// ShareNode is one entry of a share tree. Episode/State/Selected
// are filled by AnnotateShareTree (share_select.go); a plain
// ShareTree read leaves them zero.
type ShareNode struct {
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	Path     string       `json:"path"` // slash path inside the share
	IsDir    bool         `json:"is_dir"`
	Size     int64        `json:"size,omitempty"`
	SHA1     string       `json:"sha1,omitempty"`
	Depth    int          `json:"depth"` // 0 = share root level
	Children []*ShareNode `json:"children,omitempty"`

	// Annotation (AnnotateShareTree only).
	Episode    int    `json:"episode,omitempty"`  // single episode, 0 unknown
	Episodes   []int  `json:"episodes,omitempty"` // range file coverage
	State      string `json:"state,omitempty"`    // missing|have|unknown|subtitle|other|dir
	Selected   bool   `json:"selected,omitempty"` // auto-plan default tick
	IsSubtitle bool   `json:"is_subtitle,omitempty"`
}

// ShareTree is a bounded recursive snapshot of one share.
type ShareTree struct {
	Drive      string       `json:"drive"` // 115|guangya
	ShareID    string       `json:"share_id"`
	Root       []*ShareNode `json:"root"`
	Truncated  bool         `json:"truncated,omitempty"`
	TotalFiles int          `json:"total_files"`
	TotalDirs  int          `json:"total_dirs"`
	// Nested: any file lives below the root level. Nested
	// selected transfer is not live-verified upstream, so the
	// auto plan only selects flat (root) files and falls back
	// to the whole pack when missing episodes are nested.
	Nested bool `json:"nested,omitempty"`
}

// FlatFiles returns every file node in the tree (depth-first).
func (t *ShareTree) FlatFiles() []*ShareNode {
	var out []*ShareNode
	var walk func(nodes []*ShareNode)
	walk = func(nodes []*ShareNode) {
		for _, n := range nodes {
			if n.IsDir {
				walk(n.Children)
			} else {
				out = append(out, n)
			}
		}
	}
	if t != nil {
		walk(t.Root)
	}
	return out
}

// NodeByID indexes every node (files and dirs) by id.
func (t *ShareTree) NodeByID() map[string]*ShareNode {
	out := map[string]*ShareNode{}
	var walk func(nodes []*ShareNode)
	walk = func(nodes []*ShareNode) {
		for _, n := range nodes {
			if n.ID != "" {
				out[n.ID] = n
			}
			walk(n.Children)
		}
	}
	if t != nil {
		walk(t.Root)
	}
	return out
}

type shareListFunc func(ctx context.Context, parentID string) ([]Entry, error)

// walkShareTree builds the tree depth-first with hard caps. A
// directory listing failure below the root truncates that branch
// (marked Truncated) instead of failing the whole preview; a
// root failure is an error.
func walkShareTree(ctx context.Context, drive, shareID string,
	list shareListFunc) (ShareTree, error) {
	tree := ShareTree{Drive: drive, ShareID: shareID}
	nodes, dirs := 0, 0
	var walk func(parentID, prefix string, depth int) ([]*ShareNode, error)
	walk = func(parentID, prefix string, depth int) ([]*ShareNode, error) {
		entries, err := list(ctx, parentID)
		if err != nil {
			return nil, err
		}
		var out []*ShareNode
		for _, e := range entries {
			if nodes >= shareTreeMaxNodes {
				tree.Truncated = true
				break
			}
			nodes++
			path := e.Name
			if prefix != "" {
				path = prefix + "/" + e.Name
			}
			node := &ShareNode{
				ID: e.ID, Name: e.Name, Path: path,
				IsDir: e.IsDir, Size: e.Size, SHA1: e.SHA1,
				Depth: depth,
			}
			if e.IsDir {
				tree.TotalDirs++
				if depth+1 > shareTreeMaxDepth || dirs >= shareTreeMaxDirs {
					tree.Truncated = true
				} else {
					dirs++
					children, err := walk(e.ID, path, depth+1)
					if err != nil {
						// One unreadable subdir must not
						// kill the preview; mark partial.
						tree.Truncated = true
					} else {
						node.Children = children
					}
				}
			} else {
				tree.TotalFiles++
				if depth > 0 {
					tree.Nested = true
				}
			}
			out = append(out, node)
		}
		return out, nil
	}
	root, err := walk("", "", 0)
	if err != nil {
		return ShareTree{}, err
	}
	tree.Root = root
	if tree.Root == nil {
		tree.Root = []*ShareNode{}
	}
	return tree, nil
}

// ShareTree reads a 115 share recursively (ShareSnap per dir).
func (c *P115) ShareTree(ctx context.Context, link string) (ShareTree, error) {
	if err := c.requireCookie(); err != nil {
		return ShareTree{}, err
	}
	shareCode, receiveCode, err := Parse115Link(link)
	if err != nil {
		return ShareTree{}, err
	}
	return walkShareTree(ctx, "115", shareCode,
		func(ctx context.Context, parentID string) ([]Entry, error) {
			files, _, err := c.ShareSnap(ctx, shareCode, receiveCode, parentID)
			return files, err
		})
}

// ShareTree reads a 光鸭 share recursively (share file list per dir).
func (c *Guangya) ShareTree(ctx context.Context, link string) (ShareTree, error) {
	shareID, code, err := ParseGuangyaLink(link)
	if err != nil {
		return ShareTree{}, err
	}
	accessToken, err := c.shareAccessToken(ctx, shareID, code)
	if err != nil {
		return ShareTree{}, err
	}
	if accessToken == "" {
		if code != "" {
			return ShareTree{}, newError("guangya", KindInvalid, "光鸭分享提取码错误")
		}
		return ShareTree{}, newError("guangya", KindInvalid, "该光鸭分享需要提取码")
	}
	return walkShareTree(ctx, "guangya", shareID,
		func(ctx context.Context, parentID string) ([]Entry, error) {
			return c.ListShareFiles(ctx, accessToken, parentID)
		})
}

// selectedEntries validates a selection against a fresh tree:
// every id must exist in the share (no arbitrary file ids), at
// least one entry, duplicates collapsed. Returns the entries in
// tree order.
func selectedEntries(tree ShareTree, selectedIDs []string) ([]*ShareNode, error) {
	if len(selectedIDs) == 0 {
		return nil, fmt.Errorf("未选择任何文件")
	}
	want := map[string]bool{}
	for _, id := range selectedIDs {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = true
		}
	}
	if len(want) == 0 {
		return nil, fmt.Errorf("未选择任何文件")
	}
	byID := tree.NodeByID()
	var missing []string
	for id := range want {
		if byID[id] == nil {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return nil, newError(tree.Drive, KindInvalid,
			"所选文件不在该分享内（分享可能已变更），请重新预览选集")
	}
	var out []*ShareNode
	seen := map[string]bool{}
	var walk func(nodes []*ShareNode)
	walk = func(nodes []*ShareNode) {
		for _, n := range nodes {
			if want[n.ID] && !seen[n.ID] {
				seen[n.ID] = true
				out = append(out, n)
			}
			walk(n.Children)
		}
	}
	walk(tree.Root)
	return out, nil
}
