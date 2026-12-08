//go:build !unix

package lapid

// This file checks that non-Unix builds report errors.ErrUnsupported and
// leave the filesystem untouched (docs/SPEC.md §2).

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCreateUnsupported(t *testing.T) {
	dir := t.TempDir()
	f, err := Create(filepath.Join(dir, "p.pid"))
	if f != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Create = (%v, %v), want ErrUnsupported", f, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("entries created: %v", entries)
	}
}
