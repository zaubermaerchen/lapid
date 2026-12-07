//go:build !unix

package lapid

// This file is the stub for systems without Unix semantics. It keeps the
// package buildable while making Create report errors.ErrUnsupported
// (docs/SPEC.md §2).

import (
	"errors"
	"io/fs"
)

// Create always fails on this system. The returned error satisfies
// errors.Is(err, errors.ErrUnsupported). Nothing is created.
func Create(path string) (*File, error) {
	return nil, &fs.PathError{Op: "create", Path: path, Err: errors.ErrUnsupported}
}

// Remove returns errors.ErrUnsupported. A *File cannot be obtained on this
// system, so it is not expected to be called.
func (f *File) Remove() error {
	return errors.ErrUnsupported
}
