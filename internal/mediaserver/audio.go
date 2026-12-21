package mediaserver

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Music / audiobook support. Library types music and
// audiobooks collect audio files plus .strm pointers (a STRM
// there is an audio leaf whose source is a cloud path/URL,
// served by the same 302 path as video STRMs). A mixed library
// also collects audio files, but its .strm files keep the old
// video semantics. Movie/TV/home-video libraries never collect
// audio files, and music/audiobook libraries never collect
// video files, so neither side pollutes the other.
//
// Grouping is by directory: a leaf's parent directory is the
// album (music/mixed) or book (audiobooks). Files sitting
// directly in a root have no parent — they are singles /
// single-file books and surface as top-level playable audio
// instead of one fake album per file (or one album named
// after the root). Disc subdirectories (CD1/Disc 2/第1碟)
// flatten into the album above them, with the disc number in
// season_no so (season_no, episode_no) ordering plays disc 1
// before disc 2. Track/chapter numbers land in episode_no.

// libraryCollectsFile is the scanner enumeration predicate for
// one library type. .strm is collected everywhere (its meaning
// — audio vs video leaf — is decided in planIngest).
func libraryCollectsFile(libType, name string) bool {
	if isStrmFile(name) {
		return true
	}
	if isAudioFile(name) {
		switch libType {
		case LibraryMusic, LibraryAudiobooks, LibraryMixed:
			return true
		}
		return false
	}
	if isVideoFile(name) {
		return libType != LibraryMusic && libType != LibraryAudiobooks
	}
	return false
}

// isAudioLeaf reports whether an enumerated file plans as an
// audio leaf in this library: audio files in music/audiobooks/
// mixed, plus .strm in music/audiobooks only (mixed .strm
// stays video, the pre-existing behaviour).
func isAudioLeaf(libType string, f fileEntry) bool {
	switch libType {
	case LibraryMusic, LibraryAudiobooks:
		return f.isStrm || isAudioFile(f.path)
	case LibraryMixed:
		return !f.isStrm && isAudioFile(f.path)
	}
	return false
}

// audioParentType is the grouping parent for audio leaves.
func audioParentType(libType string) string {
	if libType == LibraryAudiobooks {
		return ItemAudiobook
	}
	return ItemAlbum
}

var reDiscDir = regexp.MustCompile(
	`(?i)^(?:cd|disc|disk)\s*[-_]?\s*(\d{1,2})$|^第\s*(\d{1,2})\s*[碟盘]$`)

// discDirNo returns the disc number of a CD1/Disc 2/第1碟
// directory name, or 0 when it is not a disc directory.
func discDirNo(dir string) int {
	m := reDiscDir.FindStringSubmatch(strings.TrimSpace(dir))
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1] + m[2])
	return n
}

// audioGrouping resolves the parent directory for one audio
// leaf. hasParent=false means the file sits in the root (or in
// a disc directory directly under the root) and stays a
// top-level single; discNo still rides in season_no.
func audioGrouping(root Root, f fileEntry) (parentDir string, discNo int, hasParent bool) {
	rootPath := filepath.Clean(root.Path)
	dir := filepath.Dir(f.path)
	if n := discDirNo(filepath.Base(dir)); n > 0 {
		discNo = n
		if gp := filepath.Dir(dir); gp != rootPath && gp != "." {
			return gp, discNo, true
		}
		return "", discNo, false
	}
	if dir == rootPath {
		return "", 0, false
	}
	return dir, 0, true
}

// findCoverArt returns the local cover image in dir
// (cover/folder/front/poster .jpg/.png, .jpeg accepted too),
// or "" when the directory carries none. Case variants of the
// base name and extension are tried because rips in the wild
// ship Cover.JPG as often as cover.jpg.
func findCoverArt(dir string) string {
	for _, base := range []string{"cover", "folder", "front", "poster"} {
		for _, b := range []string{base, strings.ToUpper(base[:1]) + base[1:]} {
			for _, ext := range []string{".jpg", ".png", ".jpeg", ".JPG", ".PNG", ".JPEG"} {
				p := filepath.Join(dir, b+ext)
				if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
					return p
				}
			}
		}
	}
	return ""
}

// planAudioIngest builds the parent (nil for a root single)
// and leaf upserts for one audio file/STRM without touching
// the database, so grouping/track/cover rules are unit
// testable. planIngest resolves the parent id (cached per
// scan pass) and stamps it onto the leaf.
// audioLeaf builds the leaf upsert (parent id stamped by the
// caller once the parent row is resolved).
func audioLeaf(lib *Library, root Root, f fileEntry, runID int64, source string, discNo int) upsert {
	track, title := parseAudioName(filepath.Base(f.path))
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(f.path), filepath.Ext(f.path))
	}
	return upsert{
		libraryID: lib.ID, rootID: root.ID, typ: ItemAudio,
		name: title, seasonNo: discNo, episodeNo: track,
		path: f.path, source: source, isStrm: f.isStrm,
		fileSize: f.size, runID: runID,
	}
}

func planAudioIngest(lib *Library, root Root, f fileEntry, runID int64, source string) (*upsert, upsert) {
	parentDir, discNo, hasParent := audioGrouping(root, f)
	leaf := audioLeaf(lib, root, f, runID, source, discNo)
	if !hasParent {
		// Root single: a cover sitting next to it in the
		// root is its poster.
		leaf.posterPath = findCoverArt(filepath.Dir(f.path))
		return nil, leaf
	}
	// Cover: the leaf's own directory first (a disc dir may
	// carry its own), then the album/book directory.
	poster := findCoverArt(filepath.Dir(f.path))
	if poster == "" && filepath.Dir(f.path) != parentDir {
		poster = findCoverArt(parentDir)
	}
	parent := &upsert{
		libraryID: lib.ID, rootID: root.ID,
		typ: audioParentType(lib.Type), name: filepath.Base(parentDir),
		path: parentDir, posterPath: poster, runID: runID,
	}
	return parent, leaf
}
