//go:build !unix

package lapid

// This file is the stub for systems without Unix semantics. It keeps the
// package buildable while making Create report errors.ErrUnsupported
// (docs/SPEC.md §2).

import (
	"errors"
	"io/fs"
	"path/filepath"
)

// Create always fails on this system. The returned error satisfies
// errors.Is(err, errors.ErrUnsupported). Nothing is created.
// The error carries the absolute path when it can be computed, as the Unix
// implementation does. filepath.Abs does not touch the filesystem.
func Create(path string) (*File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return nil, &fs.PathError{Op: "create", Path: abs, Err: errors.ErrUnsupported}
}

// Remove returns errors.ErrUnsupported. A *File cannot be obtained on this
// system, so it is not expected to be called.
func (f *File) Remove() error {
	return errors.ErrUnsupported
}
