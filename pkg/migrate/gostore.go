package migrate

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// badgerMagic opens every Badger MANIFEST. defradb.rs checks the same two files before it opens a store.
var badgerMagic = []byte("Bdgr")

// IsGoStore reports whether dir holds a Badger store from Go DefraDB: Badger's KEYREGISTRY, or a
// MANIFEST with Badger's magic. A missing dir isn't one.
func IsGoStore(dir string) (bool, error) {
	if info, err := os.Stat(filepath.Join(dir, "KEYREGISTRY")); err == nil && info.Mode().IsRegular() {
		return true, nil
	}
	manifest := filepath.Join(dir, "MANIFEST")
	f, err := os.Open(filepath.Clean(manifest))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open %s: %w", manifest, err)
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, len(badgerMagic))
	if _, err := io.ReadFull(f, head); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		return false, fmt.Errorf("read %s: %w", manifest, err)
	}
	return bytes.Equal(head, badgerMagic), nil
}
