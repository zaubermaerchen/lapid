// Package lapid safely creates a PID file that holds the current process ID
// and removes only the file it created.
//
// Create publishes the file with link(2), so an existing file, directory or
// symlink at the path is never overwritten and readers never see a partially
// written file. Remove deletes the path only if it still refers to the file
// that Create made; a file that someone else put in its place is left alone.
// The check and the removal are not atomic, so the directory that holds the
// PID file must be writable only by the process owner and root.
//
// The package does not handle signals, lock files, check whether a recorded
// process is alive, read PID files, create parent directories or call fsync.
// Only Unix-like systems are supported; on other systems Create returns an
// error that satisfies errors.Is(err, errors.ErrUnsupported).
//
// The caller must keep the *File reachable until Remove is called, and must
// call Remove before replacing the process with exec.
package lapid
