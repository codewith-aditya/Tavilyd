package index

import (
	"bufio"
	"encoding/gob"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// snapshotVersion is bumped when the gob layout changes in a way an older file
// cannot be read through. A mismatch is treated like a corrupt file - warn and
// start empty - because re-seeding is cheap and guessing is not.
const snapshotVersion = 1

// snapshot is the on-disk form. The derived structures (postings, term counts)
// are not stored: they are rebuilt by Add, which keeps one definition of
// tokenization instead of a second one in the decoder.
type snapshot struct {
	Version int
	SavedAt time.Time
	Docs    []Document
}

// cleanPath normalizes the configured path so the value reportable by Stats is
// still the operator's, just without redundant separators.
func cleanPath(path string) string { return filepath.Clean(path) }

// writeSnapshot writes snap to path atomically: a temporary file in the same
// directory (so the rename cannot cross a filesystem) and then a rename over the
// target. A reader sees the old file or the new one, never a partial one, which
// matters because the load path treats a partial file as corrupt and starts
// empty.
func writeSnapshot(path string, snap snapshot) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("index: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	// After a successful rename this Remove finds nothing; before it, it is the
	// cleanup for every failure path above the rename.
	defer func() { _ = os.Remove(tmpName) }()

	w := bufio.NewWriterSize(tmp, 64<<10)
	if err := gob.NewEncoder(w).Encode(snap); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("index: encode: %w", err)
	}
	if err := w.Flush(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("index: write: %w", err)
	}
	// Sync before the rename: without it a crash could leave the new name
	// pointing at empty blocks, which would look exactly like the corruption the
	// load path has to discard.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("index: sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("index: close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("index: rename: %w", err)
	}
	return nil
}

// loadSnapshot reads the gob file. A missing file is not an error - it is the
// first start. Everything else (permissions, truncation, a stale layout) is
// returned so New can warn instead of failing.
func loadSnapshot(path string) ([]Document, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var snap snapshot
	if err := gob.NewDecoder(bufio.NewReaderSize(f, 64<<10)).Decode(&snap); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	if snap.Version != snapshotVersion {
		return nil, fmt.Errorf("%s has format version %d, want %d", path, snap.Version, snapshotVersion)
	}
	return snap.Docs, nil
}
