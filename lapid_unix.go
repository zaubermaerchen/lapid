//go:build unix

package lapid

// This file implements Create and Remove for Unix-like systems.

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// maxTempAttempts is the number of temporary names tried before giving up
// (docs/SPEC.md §4.2 step 2).
const maxTempAttempts = 10

// errTempNameExhausted is deliberately not fs.ErrExist: callers treat
// fs.ErrExist as "a pid file already exists", which is not what happened.
var errTempNameExhausted = errors.New("could not create a unique temporary file")

// fileOps holds every filesystem operation that tests need to make fail
// deterministically. Production code always goes through fsOps. It is
// unexported and not part of the public API (docs/SPEC.md §9).
type fileOps struct {
	openTemp     func(name string) (*os.File, error)
	write        func(f *os.File, b []byte) error
	link         func(oldname, newname string) error
	removeTemp   func(name string) error
	lstat        func(name string) (fs.FileInfo, error)
	removeTarget func(name string) error
	tempName     func() string
}

var fsOps = fileOps{
	openTemp: func(name string) (*os.File, error) {
		// O_EXCL makes a name collision an error instead of reusing a file.
		// os.OpenFile adds O_CLOEXEC, so the descriptor is not inherited by
		// exec'd programs. 0644 is subject to the process umask.
		return os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	},
	write: func(f *os.File, b []byte) error {
		_, err := f.Write(b)
		return err
	},
	link:       os.Link,
	removeTemp: os.Remove,
	lstat:      os.Lstat,
	// os.Remove falls back to rmdir(2) when unlink fails, and a path replaced
	// by an empty directory after the comparison would then be deleted. Remove
	// must only ever delete the regular file it created, so this uses unlink(2)
	// alone.
	removeTarget: func(name string) error {
		for {
			err := syscall.Unlink(name)
			if err == syscall.EINTR {
				continue
			}
			if err != nil {
				return &fs.PathError{Op: "remove", Path: name, Err: err}
			}
			return nil
		}
	},
	// A fixed-length name independent of the target's base name, so a target
	// near NAME_MAX does not make only the temporary file fail
	// (docs/SPEC.md §4.4). The format is not a contract.
	tempName: func() string {
		return fmt.Sprintf(".lapid-%016x.tmp", rand.Uint64())
	},
}

// Create creates a PID file at path containing the current process ID and a
// newline. It never overwrites an existing file, directory or symlink: in that
// case the returned error satisfies errors.Is(err, fs.ErrExist). A missing
// parent directory yields an error satisfying fs.ErrNotExist, and a permission
// problem one satisfying fs.ErrPermission. Errors are *fs.PathError values
// whose path is the absolute target path when it can be resolved, otherwise the
// path as given.
//
// The file is created with mode 0644 modified by the process umask and stays
// open until Remove is called. The caller must keep the returned *File
// reachable until then.
func Create(path string) (*File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, &fs.PathError{Op: "create", Path: path, Err: err}
	}
	fail := func(err error) (*File, error) {
		return nil, &fs.PathError{Op: "create", Path: abs, Err: innermost(err)}
	}

	dir := filepath.Dir(abs)
	var tmp string
	var held *os.File
	for attempt := 0; ; attempt++ {
		if attempt == maxTempAttempts {
			return fail(errTempNameExhausted)
		}
		name := fsOps.tempName()
		// A temporary file named like the target would be created at the target
		// path itself: readers could see it empty or partial (docs/SPEC.md §4.1),
		// and link(2) would then fail with EEXIST. EqualFold also covers
		// case-insensitive filesystems. A skipped name still counts as an attempt.
		if strings.EqualFold(name, filepath.Base(abs)) {
			continue
		}
		tmp = filepath.Join(dir, name)
		held, err = fsOps.openTemp(tmp)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return fail(err)
		}
	}

	// Before the publish point: close the descriptor, try to remove the
	// temporary name, and report the original cause. A failure to remove the
	// temporary name must not replace that cause.
	abort := func(cause error) (*File, error) {
		held.Close()
		_ = fsOps.removeTemp(tmp)
		return fail(cause)
	}

	if err := fsOps.write(held, []byte(strconv.Itoa(os.Getpid())+"\n")); err != nil {
		return abort(err)
	}
	// link(2) fails with EEXIST if anything exists at abs, so refusing to
	// overwrite and publishing a complete file are one atomic step. This is the
	// publish point (docs/SPEC.md §4.1): after it Create must succeed.
	if err := fsOps.link(tmp, abs); err != nil {
		return abort(err)
	}
	// A failure here only leaves a second hard link behind; the caller still
	// needs the *File to be able to remove the pid file, so it is ignored.
	_ = fsOps.removeTemp(tmp)

	return &File{path: abs, file: held}, nil
}

// Remove removes the PID file if the path still refers to the file created by
// Create, and ends management of it by closing the held file descriptor.
//
// It returns ErrMissing only if nothing exists at the path (ENOENT) and
// ErrNotOwned if the path now refers to something else, including a symlink.
// If a component of the path is no longer a directory (ENOTDIR), the underlying
// error is returned with the path, not ErrMissing. Other errors from the
// comparison or the removal are returned with the path. The first call
// does all the work; later and concurrent calls do not retry and return the
// first call's result. If the first call failed, the PID file may remain.
func (f *File) Remove() error {
	f.once.Do(func() { f.err = f.remove() })
	return f.err
}

func (f *File) remove() error {
	// The close error is ignored: the content was written in Create and the
	// file is no longer published, so the outcome is defined by the removal.
	defer f.file.Close()

	held, err := f.file.Stat()
	if err != nil {
		return &fs.PathError{Op: "remove", Path: f.path, Err: innermost(err)}
	}
	// Lstat compares the directory entry itself; Stat would follow a symlink
	// that points at our file and wrongly report it as ours.
	cur, err := fsOps.lstat(f.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrMissing
		}
		return err
	}
	if !os.SameFile(held, cur) {
		return ErrNotOwned
	}
	// The window between the comparison and the removal is not closed; the
	// pid file directory is assumed to be writable only by this user
	// (docs/SPEC.md §5.2, §7.1).
	if err := fsOps.removeTarget(f.path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrMissing
		}
		return err
	}
	return nil
}

// innermost strips the operation and path wrappers added by package os so the
// error can be re-wrapped with the target path instead of a temporary name.
func innermost(err error) error {
	for {
		switch e := err.(type) {
		case *fs.PathError:
			err = e.Err
		case *os.LinkError:
			err = e.Err
		case *os.SyscallError:
			err = e.Err
		default:
			return err
		}
	}
}
