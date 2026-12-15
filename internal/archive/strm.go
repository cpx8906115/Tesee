package archive

import (
	"context"
	"os"
	"path/filepath"
)

// StrmWriter writes one STRM file. Injected into the cloud-first
// orchestration so tests can assert zero writes in dry-run mode and
// capture exact content otherwise.
type StrmWriter interface {
	WriteStrm(ctx context.Context, strmPath, content string) error
}

// FileStrmWriter writes STRMs to the local filesystem atomically.
type FileStrmWriter struct{}

func (FileStrmWriter) WriteStrm(_ context.Context, strmPath, content string) error {
	return WriteStrmAtomic(strmPath, content)
}

// WriteStrmAtomic writes content to strmPath via a temp file in the
// same directory + rename, so a player/scanner never observes a
// half-written STRM. Parent directories are created as needed.
func WriteStrmAtomic(strmPath, content string) error {
	dir := filepath.Dir(strmPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".strm-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after successful rename
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpName, strmPath)
}
