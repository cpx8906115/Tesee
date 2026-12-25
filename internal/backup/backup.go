// Package backup is Tesea's logical backup / restore (batch 6).
//
// A backup is a gzip-compressed plain-SQL logical dump
// (.sql.gz; legacy plain .sql backups remain restorable):
// pg_dump when the binary is available (it is, inside the
// single-container image, which is based on
// postgres:17-alpine), otherwise a built-in exporter that emits
// the same COPY-block subset. Either way the decompressed file
// can be inspected with a text editor and, for a full disaster
// recovery into an empty database, fed to psql manually
// (gunzip -c backup.sql.gz | psql).
//
// In-app restore never blindly replays the file. It first produces a
// diff preview against the live database (per table: rows to insert,
// rows identical, rows that would be overwritten, rows only present
// now), and only applies after the admin confirms that preview with
// its single-use token. Two modes:
//
//   - merge:     upsert by primary key; current-only rows are kept.
//   - overwrite: delete the backed-up tables' current rows, then
//     insert the backup; current-only rows are removed. A
//     pre-restore backup is taken first.
//
// sessions data is excluded from backups (live credentials),
// and schema_migrations is never
// applied by in-app restore (the running binary owns the schema).
// Settings secrets stay encrypted in the dump; restoring them needs
// the same secret key (data/secret.key or TESEA_SECRET_KEY), which is
// deliberately not part of the backup.
package backup

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/internal/store"
)

// SettingKeep is the retention setting: how many backups to keep
// after each create (default 7; <= 0 keeps everything).
const SettingKeep = "backup_keep"

// excludedData tables never carry data in a backup.
var excludedData = map[string]bool{
	"sessions": true, // live session token hashes
}

// skippedOnRestore tables are present in the file (for manual psql
// disaster recovery) but never applied by in-app restore.
var skippedOnRestore = map[string]string{
	"sessions": "live sessions are never restored",
	// Pre-v22 backups may still carry direct_url_cache /
	// sso_used_tokens (dropped in schema v22); never apply
	// them on restore.
	"direct_url_cache":  "expiring URLs are never restored",
	"sso_used_tokens":   "SSO tokens are never restored",
	"schema_migrations": "schema version is owned by the running binary",
}

// Options configures the service.
type Options struct {
	// Dir holds backup files (created 0700). Required.
	Dir string
	// Version is stamped into the manifest.
	Version string
	// PgDumpPath overrides pg_dump discovery (TESEA_PG_DUMP also
	// works). Empty means: look on PATH and in the usual PostgreSQL
	// install locations; if absent, use the built-in exporter.
	PgDumpPath string
	// Now is a test hook.
	Now func() time.Time
}

// Service creates, lists, previews and restores backups.
type Service struct {
	pool_    *pgxpool.Pool
	settings *store.Settings
	dir      string
	version  string
	pgDump   string
	now      func() time.Time

	mu      sync.Mutex // one create/restore at a time
	tokens  map[string]*previewToken
	tokenMu sync.Mutex
}

// New builds the backup service.
func New(st *store.Store, settings *store.Settings, opts Options) *Service {
	var pool *pgxpool.Pool
	if st != nil {
		pool = st.Pool()
	}
	svc := NewWithPool(pool, opts)
	svc.settings = settings
	return svc
}

// NewWithPool builds a backup service directly on a pool, for
// the pre-migration permanent backup: at that point the Store
// does not exist yet (migrations run inside store.Open), only
// the pool does. Settings are nil (no retention pruning —
// permanent backups are never pruned).
func NewWithPool(pool *pgxpool.Pool, opts Options) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Service{
		pool_: pool, dir: opts.Dir,
		version: opts.Version, pgDump: opts.PgDumpPath, now: now,
		tokens: map[string]*previewToken{},
	}
}

func (s *Service) pool() *pgxpool.Pool { return s.pool_ }

// schemaVersion reads the applied migration version straight
// from schema_migrations (the table may not exist on a fresh
// database: then 0).
func (s *Service) schemaVersion(ctx context.Context) int {
	if s.pool_ == nil {
		return 0
	}
	var v int
	if err := s.pool_.QueryRow(ctx,
		"SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&v); err != nil {
		return 0
	}
	return v
}

// Manifest is the sidecar metadata written next to each .sql file.
type Manifest struct {
	Name          string         `json:"name"`
	CreatedAt     time.Time      `json:"created_at"`
	Size          int64          `json:"size"`
	SHA256        string         `json:"sha256"`
	Generator     string         `json:"generator"` // pg_dump | builtin
	Version       string         `json:"version,omitempty"`
	SchemaVersion int            `json:"schema_version"`
	Kind          string         `json:"kind"` // manual | pre-restore
	Tables        map[string]int `json:"tables"`
}

// Entry is one backup as listed to the admin UI.
type Entry struct {
	Manifest
	HasManifest bool `json:"has_manifest"`
}

var nameRE = regexp.MustCompile(`^tesea-(prerestore-)?\d{8}-\d{6}(-\d+)?\.sql(\.gz)?$`)

// ValidName reports whether name is a backup file name we manage.
// Anything else (paths, other files) is refused everywhere.
func ValidName(name string) bool { return nameRE.MatchString(name) }

func (s *Service) path(name string) (string, error) {
	if !ValidName(name) {
		return "", errors.New("invalid backup name")
	}
	return filepath.Join(s.dir, name), nil
}

func manifestName(sqlName string) string {
	return strings.TrimSuffix(strings.TrimSuffix(sqlName, ".gz"), ".sql") + ".json"
}

// List returns backups newest first.
func (s *Service) List(ctx context.Context) ([]Entry, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return []Entry{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []Entry{}
	for _, e := range entries {
		if e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		ent := Entry{}
		ent.Name = e.Name()
		if raw, err := os.ReadFile(filepath.Join(s.dir, manifestName(e.Name()))); err == nil {
			if json.Unmarshal(raw, &ent.Manifest) == nil {
				ent.HasManifest = true
				ent.Name = e.Name()
			}
		}
		if !ent.HasManifest {
			if info, err := e.Info(); err == nil {
				ent.Size = info.Size()
				ent.CreatedAt = info.ModTime()
			}
			ent.Generator = "unknown"
			ent.Kind = "manual"
		}
		out = append(out, ent)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Name > out[j].Name
	})
	return out, nil
}

// Delete removes a backup and its manifest.
func (s *Service) Delete(name string) error {
	p, err := s.path(name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(s.dir, manifestName(name)))
	return nil
}

// Open returns the backup file for download.
func (s *Service) Open(name string) (*os.File, error) {
	p, err := s.path(name)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

// Create makes a new backup and prunes to the retention count.
func (s *Service) Create(ctx context.Context) (Entry, error) {
	if !s.mu.TryLock() {
		return Entry{}, ErrBusy
	}
	defer s.mu.Unlock()
	ent, err := s.createLocked(ctx, "manual", "")
	if err != nil {
		return Entry{}, err
	}
	if err := s.prune(ctx, ent.Name); err != nil {
		// The backup itself succeeded; surface prune trouble but do
		// not report the create as failed.
		ent.Generator += " (prune failed: " + err.Error() + ")"
	}
	return ent, nil
}

// ErrBusy is returned when a backup or restore is already running.
var ErrBusy = errors.New("a backup or restore is already running")

// createLocked writes one backup. fixedName (pre-migration
// permanent backups) pins the file name instead of the
// timestamped manual name, and also writes a .sha256 sidecar.
func (s *Service) createLocked(ctx context.Context, kind, fixedName string) (Entry, error) {
	if s.dir == "" {
		return Entry{}, errors.New("backup directory not configured")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return Entry{}, err
	}
	now := s.now()
	prefix := "tesea-"
	if kind == "pre-restore" {
		prefix = "tesea-prerestore-"
	}
	name := fixedName
	if name == "" {
		// Regular backups are gzip-compressed (C组, same as
		// permanent ones since A10): a plain dump of this
		// database is ~366MB. Legacy plain .sql backups stay
		// listable/restorable.
		name = prefix + now.Format("20060102-150405") + ".sql.gz"
		for i := 2; ; i++ {
			_, errGz := os.Stat(filepath.Join(s.dir, name))
			_, errPlain := os.Stat(filepath.Join(s.dir,
				strings.TrimSuffix(name, ".gz")))
			if errors.Is(errGz, os.ErrNotExist) &&
				errors.Is(errPlain, os.ErrNotExist) {
				break
			}
			name = fmt.Sprintf("%s%s-%d.sql.gz", prefix, now.Format("20060102-150405"), i)
		}
	}
	tmp := filepath.Join(s.dir, "."+name+".tmp")
	defer os.Remove(tmp)

	generator := "builtin"
	if dump := s.findPgDump(); dump != "" {
		if err := s.runPgDump(ctx, dump, tmp); err != nil {
			// A pg_dump older than the server aborts on version
			// mismatch; a backup via the built-in exporter beats
			// no backup. The manifest records what happened.
			msg := err.Error()
			if len(msg) > 160 {
				msg = msg[:160]
			}
			generator = "builtin (pg_dump failed: " + msg + ")"
			if err := s.writeBuiltinDump(ctx, tmp, now); err != nil {
				return Entry{}, err
			}
		} else {
			generator = "pg_dump"
		}
	} else {
		if err := s.writeBuiltinDump(ctx, tmp, now); err != nil {
			return Entry{}, err
		}
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return Entry{}, err
	}
	// Count rows per table by parsing what we just wrote: this also
	// proves the file is in a shape restore can read.
	counts, err := countCopyRows(tmp)
	if err != nil {
		return Entry{}, fmt.Errorf("verify backup: %w", err)
	}
	sum, size, err := hashFile(tmp)
	if err != nil {
		return Entry{}, err
	}
	finalTmp := tmp
	if fixedName == "" {
		// Gzip the verified plain dump; the manifest then
		// describes the .gz bytes. Round-trip hash check
		// before the plain tmp is dropped (same gate as
		// permanent backups).
		gzTmp := tmp + ".gz"
		defer os.Remove(gzTmp)
		if err := gzipFile(tmp, gzTmp); err != nil {
			return Entry{}, err
		}
		if err := verifyGzipRoundTrip(gzTmp, sum); err != nil {
			return Entry{}, err
		}
		sum, size, err = hashFile(gzTmp)
		if err != nil {
			return Entry{}, err
		}
		generator += " +gzip"
		finalTmp = gzTmp
	}
	schema := s.schemaVersion(ctx)
	man := Manifest{
		Name: name, CreatedAt: now, Size: size, SHA256: sum,
		Generator: generator, Version: s.version,
		SchemaVersion: schema, Kind: kind, Tables: counts,
	}
	raw, _ := json.MarshalIndent(man, "", "  ")
	// Sidecars are staged next to the dump and renamed into
	// place with it, so a failure never leaves a .sql that
	// looks complete but has no manifest/checksum (the
	// pre-migration gate treats that as corrupt and aborts).
	manTmp := filepath.Join(s.dir, "."+manifestName(name)+".tmp")
	defer os.Remove(manTmp)
	if err := os.WriteFile(manTmp, raw, 0o600); err != nil {
		return Entry{}, err
	}
	shaTmp := ""
	if fixedName != "" {
		shaTmp = filepath.Join(s.dir, "."+name+".sha256.tmp")
		defer os.Remove(shaTmp)
		line := sum + "  " + name + "\n"
		if err := os.WriteFile(shaTmp, []byte(line), 0o600); err != nil {
			return Entry{}, err
		}
	}
	final := filepath.Join(s.dir, name)
	if err := os.Rename(finalTmp, final); err != nil {
		return Entry{}, err
	}
	cleanup := func(err error) (Entry, error) {
		// Roll the whole set back: a partial permanent backup
		// must not block the next attempt as "already exists".
		os.Remove(final)
		os.Remove(filepath.Join(s.dir, manifestName(name)))
		os.Remove(filepath.Join(s.dir, name+".sha256"))
		return Entry{}, err
	}
	if err := os.Rename(manTmp, filepath.Join(s.dir, manifestName(name))); err != nil {
		return cleanup(err)
	}
	if shaTmp != "" {
		if err := os.Rename(shaTmp, filepath.Join(s.dir, name+".sha256")); err != nil {
			return cleanup(err)
		}
	}
	return Entry{Manifest: man, HasManifest: true}, nil
}

// PreMigrationName is the deterministic permanent-backup file
// name for a schema upgrade from->to.
func PreMigrationName(from, to int) string {
	return fmt.Sprintf("tesea-pre-migration-v%d-to-v%d.sql", from, to)
}

// PermanentKeep is how many permanent pre-migration backups
// are retained (newest first). Older sets are pruned after a
// new one is verified; the just-created set is never pruned.
// (A组 2026-12-25: 7 plain ~366MB dumps had piled up to 2.3G
// with no retention; new backups are gzip-compressed.)
const PermanentKeep = 5

// CreatePermanentPreMigration writes the permanent backup that
// must exist before schema migrations from->to run, into
// s.dir (data/backups/permanent in production; not listed or
// deletable via the backup admin API, pruned only by the
// PermanentKeep retention above). New backups land as
// <name>.sql.gz with a SHA256 sidecar over the .gz; a legacy
// plain <name>.sql from an older version is verified and kept
// as-is. If a backup for this exact upgrade already exists
// and verifies, it is kept (created=false) — restarts and
// retries do not pile up copies. An existing file whose
// checksum is missing or mismatched is an error, never
// silently overwritten: the caller aborts the migration and
// the operator inspects it.
func (s *Service) CreatePermanentPreMigration(ctx context.Context, from, to int) (ent Entry, created bool, err error) {
	if from <= 0 || to <= from {
		return Entry{}, false, fmt.Errorf("pre-migration backup: invalid upgrade v%d -> v%d", from, to)
	}
	if s.dir == "" {
		return Entry{}, false, errors.New("pre-migration backup: directory not configured")
	}
	if !s.mu.TryLock() {
		return Entry{}, false, ErrBusy
	}
	defer s.mu.Unlock()
	name := PreMigrationName(from, to)
	for _, cand := range []string{name + ".gz", name} {
		if _, statErr := os.Stat(filepath.Join(s.dir, cand)); statErr == nil {
			existing, verr := s.verifyPermanent(cand)
			if verr != nil {
				return Entry{}, false, verr
			}
			return existing, false, nil
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return Entry{}, false, statErr
		}
	}
	ent, err = s.createLocked(ctx, "pre-migration", name)
	if err != nil {
		return Entry{}, false, err
	}
	// Compress to .sql.gz (verified by decompressing and
	// comparing against the plain dump's SHA256) and drop the
	// plain file; then re-verify what landed before the
	// migration is allowed to proceed.
	gzEnt, err := s.compressPermanent(ent)
	if err != nil {
		return Entry{}, false, err
	}
	if _, verr := s.verifyPermanent(gzEnt.Name); verr != nil {
		return Entry{}, false, verr
	}
	s.prunePermanent(gzEnt.Name)
	return gzEnt, true, nil
}

// compressPermanent gzips a just-created plain permanent
// backup, writes the .gz SHA256 sidecar + updated manifest,
// verifies the gzip stream round-trips to the plain dump's
// hash, and only then removes the plain file and its sidecar.
func (s *Service) compressPermanent(ent Entry) (Entry, error) {
	plainPath := filepath.Join(s.dir, ent.Name)
	gzName := ent.Name + ".gz"
	gzPath := filepath.Join(s.dir, gzName)
	tmp := filepath.Join(s.dir, "."+gzName+".tmp")
	defer os.Remove(tmp)
	in, err := os.Open(plainPath)
	if err != nil {
		return Entry{}, err
	}
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		in.Close()
		return Entry{}, err
	}
	gw, _ := gzip.NewWriterLevel(out, gzip.DefaultCompression)
	_, copyErr := io.Copy(gw, in)
	closeErr := gw.Close()
	in.Close()
	if cerr := out.Close(); copyErr == nil {
		copyErr = cerr
	}
	if copyErr != nil || closeErr != nil {
		return Entry{}, fmt.Errorf("compress permanent backup: %v %v", copyErr, closeErr)
	}
	// Round-trip check: decompressed bytes must hash to the
	// plain dump's SHA256 before the plain file is removed.
	if err := verifyGzipRoundTrip(tmp, ent.SHA256); err != nil {
		return Entry{}, err
	}
	if err := os.Rename(tmp, gzPath); err != nil {
		return Entry{}, err
	}
	sum, size, err := hashFile(gzPath)
	if err != nil {
		return Entry{}, err
	}
	man := ent.Manifest
	man.Name = gzName
	man.Size = size
	man.SHA256 = sum
	man.Generator += " +gzip"
	raw, _ := json.MarshalIndent(man, "", "  ")
	if err := os.WriteFile(filepath.Join(s.dir, manifestName(gzName)), raw, 0o600); err != nil {
		return Entry{}, err
	}
	if err := os.WriteFile(gzPath+".sha256",
		[]byte(sum+"  "+gzName+"\n"), 0o600); err != nil {
		return Entry{}, err
	}
	_ = os.Remove(plainPath)
	_ = os.Remove(plainPath + ".sha256")
	return Entry{Manifest: man, HasManifest: true}, nil
}

// gzipFile compresses src to dst (0600).
func gzipFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	gw, _ := gzip.NewWriterLevel(out, gzip.DefaultCompression)
	_, copyErr := io.Copy(gw, in)
	closeErr := gw.Close()
	if cerr := out.Close(); copyErr == nil {
		copyErr = cerr
	}
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// verifyGzipRoundTrip decompresses path fully and checks the
// plaintext SHA256 equals wantPlainSHA.
func verifyGzipRoundTrip(path, wantPlainSHA string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("gzip verify: %w", err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, gr); err != nil {
		return fmt.Errorf("gzip verify: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantPlainSHA {
		return fmt.Errorf("gzip verify: 解压后 SHA256 %s 与明文 %s 不一致", got, wantPlainSHA)
	}
	return nil
}

// prunePermanent deletes permanent backup sets beyond the
// newest PermanentKeep (by mtime). Best-effort: failures are
// ignored here (the verified new backup already landed; a
// later create retries the prune).
func (s *Service) prunePermanent(keepName string) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	type set struct {
		name string
		mod  time.Time
	}
	var sets []set
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, "tesea-pre-migration-") ||
			!(strings.HasSuffix(n, ".sql") || strings.HasSuffix(n, ".sql.gz")) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		sets = append(sets, set{n, info.ModTime()})
	}
	sort.Slice(sets, func(i, j int) bool {
		if !sets[i].mod.Equal(sets[j].mod) {
			return sets[i].mod.After(sets[j].mod)
		}
		return sets[i].name > sets[j].name
	})
	for i, st := range sets {
		if i < PermanentKeep || st.name == keepName {
			continue
		}
		_ = os.Remove(filepath.Join(s.dir, st.name))
		_ = os.Remove(filepath.Join(s.dir, st.name+".sha256"))
		_ = os.Remove(filepath.Join(s.dir, manifestName(st.name)))
	}
}

// verifyPermanent checks a permanent backup's .sha256 sidecar
// against the file and returns its manifest entry.
func (s *Service) verifyPermanent(name string) (Entry, error) {
	final := filepath.Join(s.dir, name)
	raw, err := os.ReadFile(final + ".sha256")
	if err != nil {
		return Entry{}, fmt.Errorf("迁移前永久备份 %s 缺少 SHA256 校验文件，已中止迁移，请人工检查 %s: %w", name, s.dir, err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return Entry{}, fmt.Errorf("迁移前永久备份 %s 的 SHA256 校验文件为空，已中止迁移", name)
	}
	want := strings.ToLower(fields[0])
	sum, size, err := hashFile(final)
	if err != nil {
		return Entry{}, err
	}
	if sum != want {
		return Entry{}, fmt.Errorf("迁移前永久备份 %s SHA256 不一致（文件 %s，校验文件 %s），已中止迁移，请人工检查", name, sum, want)
	}
	if strings.HasSuffix(name, ".gz") {
		// The sidecar proves the .gz bytes; also prove the
		// stream actually decompresses end to end.
		f, err := os.Open(final)
		if err != nil {
			return Entry{}, err
		}
		gr, err := gzip.NewReader(f)
		if err == nil {
			_, err = io.Copy(io.Discard, gr)
		}
		f.Close()
		if err != nil {
			return Entry{}, fmt.Errorf("迁移前永久备份 %s gzip 解压校验失败，已中止迁移，请人工检查: %w", name, err)
		}
	}
	ent := Entry{HasManifest: false}
	ent.Name = name
	ent.Size = size
	ent.SHA256 = sum
	ent.Kind = "pre-migration"
	if mraw, err := os.ReadFile(filepath.Join(s.dir, manifestName(name))); err == nil {
		var man Manifest
		if json.Unmarshal(mraw, &man) == nil {
			ent.Manifest = man
			ent.Name = name
			ent.HasManifest = true
		}
	}
	if info, err := os.Stat(final); err == nil && ent.CreatedAt.IsZero() {
		ent.CreatedAt = info.ModTime()
	}
	return ent, nil
}

// prune deletes oldest backups beyond the retention count. The
// just-created backup is never pruned.
func (s *Service) prune(ctx context.Context, keepName string) error {
	keep := 7
	if s.settings != nil {
		if v, err := s.settings.Get(ctx, SettingKeep, "7"); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				keep = n
			}
		}
	}
	if keep <= 0 {
		return nil
	}
	entries, err := s.List(ctx)
	if err != nil {
		return err
	}
	remaining := len(entries)
	for i := len(entries) - 1; i >= 0 && remaining > keep; i-- {
		if entries[i].Name == keepName {
			continue
		}
		if err := s.Delete(entries[i].Name); err != nil {
			return err
		}
		remaining--
	}
	return nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// --- pg_dump ---------------------------------------------------------

func (s *Service) findPgDump() string {
	if s.pgDump != "" {
		return s.pgDump
	}
	if v := os.Getenv("TESEA_PG_DUMP"); v != "" {
		return v
	}
	if p, err := exec.LookPath("pg_dump"); err == nil {
		return p
	}
	for _, p := range []string{
		"/usr/local/bin/pg_dump", // postgres:*-alpine image
		"/usr/lib/postgresql/17/bin/pg_dump",
		"/usr/lib/postgresql/16/bin/pg_dump",
	} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// runPgDump dumps plain SQL. Connection parts come from the live pool
// config; the password travels via PGPASSWORD, never argv or logs.
func (s *Service) runPgDump(ctx context.Context, bin, out string) error {
	cfg := s.pool().Config().ConnConfig
	args := []string{
		"--format=plain", "--no-owner", "--no-privileges",
		"--encoding=UTF8",
		"--exclude-table-data=public.sessions",
		"--host=" + cfg.Host,
		"--port=" + strconv.Itoa(int(cfg.Port)),
		"--username=" + cfg.User,
		"--dbname=" + cfg.Database,
		"--file=" + out,
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	env := append([]string{}, os.Environ()...)
	env = append(env, "PGCONNECT_TIMEOUT=15")
	if cfg.Password != "" {
		env = append(env, "PGPASSWORD="+cfg.Password)
	}
	if cfg.TLSConfig == nil {
		env = append(env, "PGSSLMODE=disable")
	} else {
		env = append(env, "PGSSLMODE=require")
	}
	// A unix-socket host in the DSN arrives as a directory path; the
	// --host argument above already carries it verbatim.
	cmd.Env = env
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if cfg.Password != "" {
			msg = strings.ReplaceAll(msg, cfg.Password, "***")
		}
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return fmt.Errorf("pg_dump: %w: %s", err, msg)
	}
	return nil
}

// --- built-in logical exporter ---------------------------------------
//
// Used when pg_dump is absent (development machines). Emits the same
// COPY blocks pg_dump would, data only; in-app restore targets the
// already-migrated schema, so DDL is not needed here.

func (s *Service) writeBuiltinDump(ctx context.Context, out string, now time.Time) error {
	tables, err := s.introspect(ctx)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	w := &lineWriter{f: f}
	w.line("-- Tesea logical backup (built-in exporter; pg_dump not found)")
	w.line("-- created_at: " + now.Format(time.RFC3339))
	w.line("-- data only: restore into a migrated Tesea schema, or use")
	w.line("-- the in-app restore (diff preview + confirm).")
	w.line("")
	for _, t := range orderTables(tables) {
		cols := t.dumpColumns()
		if len(cols) == 0 {
			continue
		}
		w.line(fmt.Sprintf("COPY public.%s (%s) FROM stdin;",
			quoteIdent(t.Name), quoteIdents(colNames(cols))))
		if !excludedData[t.Name] {
			if err := s.dumpTableRows(ctx, w, t, cols); err != nil {
				return err
			}
		}
		w.line(`\.`)
		w.line("")
	}
	return w.err
}

func (s *Service) dumpTableRows(ctx context.Context, w *lineWriter, t *tableInfo, cols []columnInfo) error {
	sel := make([]string, len(cols))
	for i, c := range cols {
		sel[i] = quoteIdent(c.Name) + "::text"
	}
	q := fmt.Sprintf("SELECT %s FROM public.%s", strings.Join(sel, ", "), quoteIdent(t.Name))
	if len(t.PK) > 0 {
		q += " ORDER BY " + quoteIdents(t.PK)
	}
	rows, err := s.pool().Query(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		vals := make([]*string, len(cols))
		dest := make([]any, len(cols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		fields := make([]string, len(cols))
		for i, v := range vals {
			if v == nil {
				fields[i] = `\N`
			} else {
				fields[i] = escapeCopy(*v)
			}
		}
		w.line(strings.Join(fields, "\t"))
		if w.err != nil {
			return w.err
		}
	}
	return rows.Err()
}

type lineWriter struct {
	f   *os.File
	err error
}

func (w *lineWriter) line(s string) {
	if w.err != nil {
		return
	}
	_, w.err = io.WriteString(w.f, s+"\n")
}

// escapeCopy escapes a value for COPY text format.
func escapeCopy(v string) string {
	r := strings.NewReplacer(
		`\`, `\\`, "\n", `\n`, "\r", `\r`, "\t", `\t`,
	)
	return r.Replace(v)
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func quoteIdents(names []string) string {
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = quoteIdent(n)
	}
	return strings.Join(parts, ", ")
}

// DSNPasswordFree is a small helper for docs/tests: strip credentials
// from a DSN. (Kept here so backup errors never echo a raw DSN.)
func DSNPasswordFree(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil {
		return dsn
	}
	u.User = url.User(u.User.Username())
	return u.String()
}
