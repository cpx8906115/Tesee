package archive

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// FileObs is one observed file in a watch listing (local walk or a
// cloud API listing — the stability logic is identical either way).
// Mtime may be zero when the source exposes no timestamp (e.g. some
// cloud entries); stability then rests on size alone, which is sound
// for transfer/rapid-upload landings that appear as complete files.
type FileObs struct {
	Path  string // logical or local path; the state key
	Size  int64
	Mtime time.Time
}

// FileState is the persisted two-pass stability state for one path.
// FailCount/LastFailedAt/LastError carry the poll monitor's failure
// throttle + retry cap; they reset whenever size/mtime changes.
type FileState struct {
	Path         string
	Size         int64
	Mtime        time.Time
	StableCount  int
	Processed    bool
	FailCount    int
	LastFailedAt time.Time
	LastError    string
	// FirstSeenAt is when this exact size+mtime version was
	// first OBSERVED by a poll (wall clock), never the file's
	// mtime: a years-old pack transferred today is brand new
	// to the landing dir, and cleanup age must measure time
	// spent stuck here, not file age (A4). It is the sole age
	// basis for leftover cleanup. UpdatedAt mirrors the row's
	// updated_at (read-only; zero for memory store).
	FirstSeenAt time.Time
	UpdatedAt   time.Time
}

// StateStore persists FileState rows (the file_states table in
// Python). Implementations live with the DB layer; tests and dry
// runs can use MemoryStateStore.
type StateStore interface {
	GetState(ctx context.Context, path string) (FileState, bool, error)
	PutState(ctx context.Context, st FileState) error
}

// BatchStateStore is implemented by stores that can fetch many
// states in one query (the poll monitor lists a whole watch dir
// every 5 minutes; per-file GetState was N+1, and processed
// conflict files were re-read/re-written every round).
type BatchStateStore interface {
	GetStates(ctx context.Context, paths []string) (map[string]FileState, error)
}

// DecideStability is the pure two-pass gate:
//
//   - first sight (prev == nil): record stable=0, not a candidate;
//   - size+mtime unchanged since last scan: stable+1, candidate once
//     stable >= 1 and not already processed;
//   - size or mtime changed: reset stable=0 and clear processed
//     (the file is being written again / was replaced).
//
// It returns the state to persist and whether obs is a candidate now.
func DecideStability(prev *FileState, obs FileObs) (next FileState, candidate bool) {
	return DecideStabilityAt(prev, obs, time.Now())
}

// DecideStabilityAt is DecideStability with an explicit
// observation clock (tests). FirstSeenAt is stamped from now
// on first sight / version change — never from obs.Mtime.
func DecideStabilityAt(prev *FileState, obs FileObs, now time.Time) (next FileState, candidate bool) {
	if prev == nil {
		return FileState{Path: obs.Path, Size: obs.Size, Mtime: obs.Mtime,
			FirstSeenAt: now}, false
	}
	same := prev.Size == obs.Size && prev.Mtime.Equal(obs.Mtime)
	next = FileState{Path: obs.Path, Size: obs.Size, Mtime: obs.Mtime}
	if same {
		next.FirstSeenAt = prev.FirstSeenAt
		if next.FirstSeenAt.IsZero() {
			next.FirstSeenAt = prev.UpdatedAt
		}
		if !next.FirstSeenAt.IsZero() && !prev.Mtime.IsZero() &&
			next.FirstSeenAt.Equal(prev.Mtime) {
			// Legacy rows seeded FirstSeenAt=mtime (pre-A4):
			// that is file age, not observation age. Restamp
			// to now so cleanup waits a real stuck period.
			next.FirstSeenAt = now
		}
		// Cap at 2: beyond the candidate threshold the exact
		// count carries no information, and incrementing it
		// forced a state write for every processed file on
		// every poll round.
		next.StableCount = prev.StableCount + 1
		if next.StableCount > 2 {
			next.StableCount = 2
		}
		next.Processed = prev.Processed
		next.FailCount = prev.FailCount
		next.LastFailedAt = prev.LastFailedAt
		next.LastError = prev.LastError
	} else {
		next.StableCount = 0
		next.Processed = false
		next.FirstSeenAt = now
	}
	return next, next.StableCount >= 1 && !next.Processed
}

// ScanCandidates applies the stability gate to one watch listing:
// non-video files are ignored, every video file's state is updated,
// and stable unprocessed files are returned as candidates (sorted by
// path). This is the shared core for local, 115 and 光鸭 listings.
func ScanCandidates(ctx context.Context, obs []FileObs, store StateStore) ([]FileObs, error) {
	sorted := append([]FileObs(nil), obs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	var candidates []FileObs
	for _, o := range sorted {
		if !IsVideo(o.Path) {
			continue
		}
		prev, found, err := store.GetState(ctx, o.Path)
		if err != nil {
			return nil, err
		}
		var prevPtr *FileState
		if found {
			prevPtr = &prev
		}
		next, candidate := DecideStability(prevPtr, o)
		if err := store.PutState(ctx, next); err != nil {
			return nil, err
		}
		if candidate {
			candidates = append(candidates, o)
		}
	}
	return candidates, nil
}

// MarkProcessed flags a path processed so later scans skip it (until
// its size/mtime changes, which clears the flag via DecideStability).
func MarkProcessed(ctx context.Context, store StateStore, path string) error {
	st, found, err := store.GetState(ctx, path)
	if err != nil || !found {
		return err
	}
	st.Processed = true
	return store.PutState(ctx, st)
}

// DiscoverLocal recursively lists video files under root. Hidden
// directories and the ".tesee-staging" staging area are skipped so
// staged copies never re-enter the pipeline. A missing root yields
// no candidates and no error (watch dir not mounted yet).
func DiscoverLocal(root string) ([]FileObs, error) {
	return discoverLocal(root, IsVideo)
}

// DiscoverLocalAudio is DiscoverLocal for audio files
// (music/audiobook tasks).
func DiscoverLocalAudio(root string) ([]FileObs, error) {
	return discoverLocal(root, IsAudio)
}

func discoverLocal(root string, accept func(string) bool) ([]FileObs, error) {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil, nil
	}
	var out []FileObs
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entry: skip, don't abort the scan
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (strings.HasPrefix(name, ".") || name == ".tesee-staging") {
				return filepath.SkipDir
			}
			return nil
		}
		if !accept(d.Name()) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		out = append(out, FileObs{Path: p, Size: fi.Size(), Mtime: fi.ModTime()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// CollectVideoFiles expands a qB content_path (single file or
// directory tree) to its sorted video files.
func CollectVideoFiles(contentPath string) []string {
	if contentPath == "" {
		return nil
	}
	info, err := os.Stat(contentPath)
	if err != nil {
		return nil
	}
	if !info.IsDir() {
		if IsVideo(contentPath) {
			return []string{contentPath}
		}
		return nil
	}
	obs, err := DiscoverLocal(contentPath)
	if err != nil {
		return nil
	}
	files := make([]string, len(obs))
	for i, o := range obs {
		files[i] = o.Path
	}
	return files
}
