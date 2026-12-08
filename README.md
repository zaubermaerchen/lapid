# lapid

`lapid` is a small Go library that publishes the current process ID in a PID file safely, and removes only the PID file it created.

It is the reference implementation of the `--pidfile` option (O1) in the [pipeline tools interface specification](https://github.com/zaubermaerchen/docs/blob/main/pipeline-tools/interface-spec.md), but it does not depend on those tools and can be used by any Go program.

The full specification is [docs/SPEC.md](docs/SPEC.md) (in Japanese).

## Why another PID file library?

Most PID file libraries exist to prevent a second instance from starting: they overwrite stale files or check whether the recorded process is still alive. `lapid` has a different goal: to publish the PID that other programs send signals to, and to clean it up correctly.

| | lapid |
|---|---|
| Existing file at the path | Never overwritten, even if stale. `Create` fails. |
| Publication | Readers never see an empty or partially written file. |
| Removal | Removes only the file it created. A file or symlink that replaced it is left alone. |
| Liveness check | None. PIDs are reused, so a liveness check cannot be exact. |
| Locking | None. |
| Signal handling | None. The caller decides when to create and remove. |

## Install

```sh
go get github.com/zaubermaerchen/lapid
```

Go 1.22 or later. Standard library only.

## Usage

```go
pf, err := lapid.Create("/run/mytool/mytool.pid")
if err != nil {
	switch {
	case errors.Is(err, fs.ErrExist):
		// Something already exists at the path (for example a file left
		// behind by a crash). lapid never overwrites it.
	case errors.Is(err, errors.ErrUnsupported):
		// Not a Unix-like OS.
	}
	return err
}
// Keep pf reachable until Remove is called.

// On every exit path you control (normal exit, termination signal, ...):
if err := pf.Remove(); err != nil {
	// lapid.ErrMissing: nothing was at the path any more.
	// lapid.ErrNotOwned: the path now refers to something else; it was left alone.
	// Other errors: the PID file may remain.
	log.Printf("pidfile: %v", err)
}
```

## API

```go
func Create(path string) (*File, error)
func (f *File) Path() string
func (f *File) Remove() error

var ErrNotOwned error
var ErrMissing error
```

### Create

- Writes the decimal PID of the current process followed by a single newline.
- The file is created with mode 0644, filtered by the process umask.
- The file is written to a temporary name in the same directory and then published with `link(2)`. Publication fails with an error satisfying `errors.Is(err, fs.ErrExist)` if anything already exists at the path. A successful `link(2)` is the point of publication: after it, `Create` always returns the `*File`.
- A relative path is resolved against the working directory at the time of the call. `Path` returns the absolute path.
- Errors are `*fs.PathError` values that name the absolute target path when it can be resolved (otherwise the path as given), never the temporary file.
- The parent directory is not created.

### Remove

- Removes the PID file only if the directory entry at the path is still the file this process created (compared with `lstat(2)`, so a replacement by a symlink is detected).
- Returns `nil` on success, `ErrMissing` only if nothing exists at the path (`ENOENT`), `ErrNotOwned` if the path refers to something else, or the underlying error. If a component of the path is no longer a directory (`ENOTDIR`), the underlying error is returned with the path, not `ErrMissing`.
- The first call ends the management of the `*File`: it always closes the descriptor held since `Create`. Later and concurrent calls never retry and return the result of the first call. If the first call fails, the PID file may remain.

## Caller responsibilities

- **Keep the `*File` reachable until `Remove`.** The file created by `Create` is kept open so that its inode cannot be reused while the PID file is published. If the `*File` becomes unreachable, the runtime may close it, and `Remove` could then mistake a different file for its own.
- **Call `Remove` before `syscall.Exec`.** After exec the PID stays the same, so a remaining PID file would point at a program that does not expect the signals sent to it. The held descriptor is close-on-exec and is closed by exec.
- **Decide when to create and remove.** For example, create the PID file only after the process is ready to accept the signals it advertises, and remove it on every exit path you control.
- **Place the PID file in a directory that only the process owner (and root) can write to,** such as a systemd `RuntimeDirectory=`, `$XDG_RUNTIME_DIR`, or a directory under `/run`. In a directory writable by others, the no-overwrite and owned-only removal guarantees do not hold.

## Limitations

- **Unix-like systems only.** On other systems the package builds, but `Create` always returns an error satisfying `errors.Is(err, errors.ErrUnsupported)`.
- **A crash leaves the PID file behind.** SIGKILL, crashes, and power loss skip `Remove`, and the next `Create` fails with `fs.ErrExist`. A systemd `RuntimeDirectory=` is removed when the unit stops, which avoids this.
- **A crash during `Create` may leave a temporary file** in the same directory. Do not remove such files by name pattern while another process may be creating a PID file in that directory.
- **PID namespaces.** The PID written is the one in the process's own PID namespace.
- **PID reuse is not detected.** A PID file left behind may name an unrelated process.
- The check before removal and the removal itself are not atomic. `lapid` does not protect against a file being replaced in between; this is why the directory must not be writable by others.

## License

MIT. See [LICENSE](LICENSE).
