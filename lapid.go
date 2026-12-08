package lapid

// This file defines the types and errors shared by every platform. The
// platform-specific Create and Remove live in lapid_unix.go and lapid_other.go.

import (
	"errors"
	"os"
	"sync"
)

var (
	// ErrNotOwned is returned by Remove when the path no longer refers to the
	// file created by this process.
	ErrNotOwned = errors.New("lapid: path no longer refers to the pid file created by this process")
	// ErrMissing is returned by Remove when nothing exists at the path.
	ErrMissing = errors.New("lapid: pid file no longer exists")
)

// File represents a PID file created by Create.
type File struct {
	path string

	// file is kept open until Remove. Holding the descriptor keeps the inode
	// allocated, so the device and inode numbers compared in Remove cannot be
	// reused by an unrelated file (docs/SPEC.md §6.1).
	file *os.File

	// once makes the first Remove do all the work; every later or concurrent
	// call returns that call's result (docs/SPEC.md §5.3).
	once sync.Once
	err  error
}

// Path returns the absolute path of the PID file.
func (f *File) Path() string {
	return f.path
}
