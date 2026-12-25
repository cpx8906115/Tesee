package backup

// Pre-migration permanent backup wiring (Symedia parity,
// 2026-12-20): before schema migrations upgrade an existing
// database, a verified permanent backup must exist under
// <dataDir>/backups/permanent/ (gzip-compressed, newest
// PermanentKeep sets retained). It is never pruned by the
// backup retention setting and never listed/deleted through
// the backup admin API. If the backup cannot be created or
// verified, store.Open aborts and the schema stays untouched
// — the error says so explicitly.

import (
	"context"
	"log/slog"
	"path/filepath"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/internal/store"
)

// PermanentDir is where pre-migration permanent backups live
// for a data directory.
func PermanentDir(dataDir string) string {
	return filepath.Join(dataDir, "backups", "permanent")
}

// PermanentBackupHook returns the store.BeforeMigrateFunc
// that creates (or verifies the existing) permanent backup
// for the pending upgrade. Production entry points pass it
// to store.OpenWithHook.
func PermanentBackupHook(dataDir, version string, log *slog.Logger) store.BeforeMigrateFunc {
	return func(ctx context.Context, pool *pgxpool.Pool, from, to int) error {
		svc := NewWithPool(pool, Options{
			Dir: PermanentDir(dataDir), Version: version,
		})
		ent, created, err := svc.CreatePermanentPreMigration(ctx, from, to)
		if err != nil {
			return err
		}
		if log != nil {
			if created {
				log.Info("迁移前永久备份已创建",
					"file", ent.Name, "size", ent.Size,
					"sha256", ent.SHA256, "from", from, "to", to)
			} else {
				log.Info("迁移前永久备份已存在且校验通过，不重复创建",
					"file", ent.Name, "size", ent.Size,
					"from", from, "to", to)
			}
		}
		return nil
	}
}
