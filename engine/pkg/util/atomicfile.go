/*
2026 © Postgres.ai
*/

package util

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrNotDurable marks a WriteFileAtomic error that came after the rename: the file already holds the new
// data, but a crash can still bring the old file back.
var ErrNotDurable = errors.New("file replaced, but the rename is not synced")

// WriteFileAtomic writes data to a temporary file in the target directory, syncs it, and renames it
// over the target path, so a crash at any point leaves either the old or the new file, never a
// torn one. The directory is synced afterwards to make the rename durable; an error from that step
// wraps ErrNotDurable.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)

	tmpFile, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary file: %w", err)
	}

	tmpPath := tmpFile.Name()

	if err := writeAndSync(tmpFile, data, perm); err != nil {
		_ = os.Remove(tmpPath)

		return err
	}

	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)

		return fmt.Errorf("failed to rename temporary file: %w", err)
	}

	if err := syncDir(dir); err != nil {
		return fmt.Errorf("%w: %w", ErrNotDurable, err)
	}

	return nil
}

func writeAndSync(f *os.File, data []byte, perm os.FileMode) error {
	if _, err := f.Write(data); err != nil {
		_ = f.Close()

		return fmt.Errorf("failed to write temporary file: %w", err)
	}

	if err := f.Chmod(perm); err != nil {
		_ = f.Close()

		return fmt.Errorf("failed to set temporary file permissions: %w", err)
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()

		return fmt.Errorf("failed to sync temporary file: %w", err)
	}

	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close temporary file: %w", err)
	}

	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("failed to open directory %s: %w", dir, err)
	}

	defer func() { _ = d.Close() }()

	if err := d.Sync(); err != nil {
		return fmt.Errorf("failed to sync directory %s: %w", dir, err)
	}

	return nil
}
