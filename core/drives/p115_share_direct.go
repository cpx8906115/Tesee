package drives

import (
	"context"
	"strings"
)

// SPIKE — 115 免转存分享直链 (FBZ A组第4项), NOT ENABLED.
//
// Question under test: can a share entry's pickcode (if
// /share/snap returns one) be fed straight into the existing
// DirectURL paths (proapi chrome/downurl, webapi
// files/download) to get a playback URL without first
// receiving the file into the user's own drive
// (TransferShare -> 最近接收 -> sylink -> archive)?
//
// Status: code-level skeleton only. There are deliberately
// ZERO production callers (grep ShareDirectURL: only this
// file and its test). Nothing here is wired into playback,
// the scanner, STRM generation or archive, and no setting
// gates it because nothing can reach it. Do not add a caller
// until a live read-only check with a real test share link
// confirms both unknowns:
//
//  1. /share/snap actually returns a pickcode ("pc") for
//     share entries. ShareSnap now parses pc/pickcode/
//     pick_code into Entry.Pickcode, but every recorded snap
//     payload in this codebase (tests, transfer flow) carries
//     only fid/n/s/sha — pickcode presence is unproven.
//  2. downurl / files/download accept a pickcode for a file
//     the account does not own (not yet received). Both paths
//     take only {pickcode} (+ cookie + UA), so at the code
//     level the pickcode's origin is indistinguishable; the
//     server may still reject foreign pickcodes, require the
//     share context (share_code/receive_code), or bind the
//     URL differently. Only a live check settles this.
//
// Error mapping reuses the existing Kind taxonomy:
//   - share gone / expired / wrong or missing 访问码 /
//     violation-flagged share -> KindInvalid (snapError)
//   - login expired (errno 99/990001) -> KindAuth
//   - captcha / 风控 (errno 911, 风控/安全验证 hints)
//     -> KindManual; HTTP 429 / 请求过于频繁 -> KindThrottle
//   - entry absent from the snap -> KindNotFound;
//     directory entry, ambiguous selection, or a snap entry
//     without pickcode -> KindInvalid (explicit, and no
//     downurl request is made in the no-pickcode case)
//   - unclassified provider failures stay KindUnknown
//     (retryable), never silently judged invalid.
//
// Note on request cost if this is ever enabled: DirectURL
// falls back from downurl to webapi files/download on any
// failure except auth/throttle/manual/not-configured, so a
// rejected share pickcode costs two gated requests per play
// attempt, on top of the snap. The shared 115 serial gate
// and playback spacing apply unchanged; the returned URL is
// UA-bound exactly like an own-drive direct URL, so ua must
// be the playback client's UA.

// ShareDirectURL resolves a direct download URL for one file
// in a 115 share WITHOUT receiving (转存) it into the user's
// drive: Parse115Link -> ShareSnap (root level) -> locate the
// entry -> DirectURL with the entry's pickcode.
//
// fileID selects the entry by its snap fid; empty fileID is
// accepted only when the share root holds exactly one file
// (directories ignored), otherwise the selection is ambiguous
// and KindInvalid is returned. Nested directories are not
// walked in this spike: ShareSnap is called with cid="" only,
// so a file inside a shared folder is KindNotFound here even
// though TransferShare could receive the folder.
//
// Read-only: this never calls /share/receive, never writes
// to the drive, and never deletes anything.
func (c *P115) ShareDirectURL(ctx context.Context, link, fileID, ua string) (DirectURL, error) {
	if err := c.requireCookie(); err != nil {
		return DirectURL{}, err
	}
	shareCode, receiveCode, err := Parse115Link(link)
	if err != nil {
		return DirectURL{}, err
	}
	entries, _, err := c.ShareSnap(ctx, shareCode, receiveCode, "")
	if err != nil {
		// snapError already mapped share-invalid / 访问码 /
		// auth / manual; pass through unchanged.
		return DirectURL{}, err
	}
	entry, err := pickShareEntry(entries, strings.TrimSpace(fileID))
	if err != nil {
		return DirectURL{}, err
	}
	if entry.Pickcode == "" {
		// The central spike unknown: without a pickcode in
		// the snap there is nothing to hand to downurl, and
		// guessing one from fid/sha1 would be fabrication.
		// Fail explicitly WITHOUT a downurl request so the
		// caller (future) can degrade to TransferShare.
		return DirectURL{}, newError("115", KindInvalid,
			"115 分享快照未返回 pickcode，免转存直链不可用（需转存后播放）")
	}
	ref := FileRef{
		Drive:    "115",
		FileID:   entry.ID,
		Pickcode: entry.Pickcode,
		Name:     entry.Name,
		Size:     entry.Size,
	}
	return c.DirectURL(ctx, ref, ua, PriorityPlayback)
}

// pickShareEntry selects one file entry from a share snap.
// fileID != "" matches Entry.ID exactly; fileID == "" requires
// exactly one non-directory entry.
func pickShareEntry(entries []Entry, fileID string) (Entry, error) {
	if fileID != "" {
		for _, e := range entries {
			if e.ID == fileID {
				if e.IsDir {
					return Entry{}, newError("115", KindInvalid,
						"115 分享条目「%s」是目录，无法取直链", e.Name)
				}
				return e, nil
			}
		}
		return Entry{}, newError("115", KindNotFound,
			"115 分享根目录未找到文件 id=%s（子目录内文件 spike 未展开）", fileID)
	}
	var files []Entry
	for _, e := range entries {
		if !e.IsDir {
			files = append(files, e)
		}
	}
	switch len(files) {
	case 0:
		return Entry{}, newError("115", KindInvalid, "115 分享内没有可取直链的文件")
	case 1:
		return files[0], nil
	default:
		return Entry{}, newError("115", KindInvalid,
			"115 分享含 %d 个文件，免转存直链需指定 file_id", len(files))
	}
}
