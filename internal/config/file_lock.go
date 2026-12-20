package config

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

// LockFile acquires an exclusive advisory file lock. Close the returned handle
// to release the lock. The lock file itself is intentionally kept in place even
// when the protected state file is atomically replaced.
func LockFile(ctx context.Context, path string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			return nil, err
		}
		ok, err := tryFileLock(file)
		if err != nil {
			_ = file.Close()
			return nil, err
		}
		if ok {
			return file, nil
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
