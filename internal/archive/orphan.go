package archive

// Archive intent/orphan ledger (schema v14 archive_orphans).
//
// A cloud/local archive is a multi-step write (move -> rename ->
// STRM -> DB record/state) with no transaction spanning the
// cloud drive, the local STRM file and PostgreSQL. Every
// intermediate crash/failure used to be invisible: the source
// left the watch dir, so no later poll ever saw the file again.
//
// The ledger closes that hole: an intent row (status=inflight)
// is written BEFORE the move; the success record closes it
// (PGStore.RecordArchive deletes the matching inflight row in
// the same transaction); a post-move failure flips it to open
// with a specific kind; a crash anywhere leaves it inflight for
// reconciliation. Repair is idempotent (verify target, finish
// rename/STRM/record) and cleanup is manual + local-only —
// nothing here ever deletes a cloud file.

import (
	"context"
	"time"
)

// Orphan kinds.
const (
	// OrphanInflight: intent recorded, outcome unknown (still
	// running, or crashed between move and DB record).
	OrphanInflight = "archive_inflight"
	// OrphanMoveUncertain: Move returned an error; the file may
	// or may not have landed in the target dir.
	OrphanMoveUncertain = "move_uncertain"
	// OrphanMovedUnverified: move reported success but rename or
	// landing verification failed; file sits in the target dir
	// (possibly under its source name), STRM may point at the
	// final name.
	OrphanMovedUnverified = "moved_unverified"
	// OrphanMovedStrmMissing: file is at the target but the STRM
	// write failed (local move, or cloud upload verified).
	OrphanMovedStrmMissing = "moved_strm_missing"
	// OrphanStrmWithoutMove: STRM exists but the move/upload did
	// not land (STRM removal also failed, or it pre-existed).
	OrphanStrmWithoutMove = "strm_without_move"
	// OrphanSourceNotRemoved: copy landed at the target but the
	// local source could not be removed; both copies exist.
	OrphanSourceNotRemoved = "source_not_removed"
	// OrphanFallbackNotRemoved: cloud copy + STRM done, but the
	// recorded local fallback copy could not be deleted.
	OrphanFallbackNotRemoved = "fallback_not_removed"
)

// Orphan statuses.
const (
	OrphanStatusInflight  = "inflight"
	OrphanStatusOpen      = "open"
	OrphanStatusRepaired  = "repaired"
	OrphanStatusDismissed = "dismissed"
)

// Orphan is one archive_orphans row.
type Orphan struct {
	ID         int64
	Kind       string
	Drive      string // p115 / guangya / local / qb
	TaskID     int64
	SourcePath string
	TargetPath string
	StrmPath   string
	FileID     string // cloud entry id, when known
	Size       int64
	Status     string
	Detail     string // last error / operator note
	Attempts   int
	CreatedAt  time.Time
	UpdatedAt  time.Time
	ResolvedAt *time.Time
	ResolvedBy string
}

// OrphanSink is the ledger surface the executors write to.
// PGStore implements it; nil sink = legacy behaviour (no intent
// row, STRM removed on move failure as before).
type OrphanSink interface {
	// BeginIntent upserts the inflight intent row before a move.
	// An error must abort the move: moving without a ledger row
	// recreates the invisible-orphan hole.
	BeginIntent(ctx context.Context, o Orphan) error
	// MarkOpen flips the intent row to open with a specific kind
	// after a post-move failure. Best-effort at call sites (the
	// inflight row remains as evidence if this write fails).
	MarkOpen(ctx context.Context, o Orphan) error
	// CloseIntent deletes the inflight row when the archive is
	// known complete without going through RecordArchive
	// (already-landed idempotent success, pre-move abort).
	CloseIntent(ctx context.Context, sourcePath, targetPath, strmPath string) error
}
