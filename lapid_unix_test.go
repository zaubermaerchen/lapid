//go:build unix

package lapid

// This file tests the Unix implementation against docs/SPEC.md §9. Failures
// that a real filesystem cannot produce deterministically (and that must not
// depend on permissions, because CI may run as root) are injected through the
// package-private fsOps hooks. No test in this package uses t.Parallel: the
// descriptor-counting tests, the umask tests and the working-directory tests
// all observe or change process-wide state.

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

// withOps lets a test modify the hooks and restores them when the test ends.
func withOps(t *testing.T, mutate func(o *fileOps)) {
	t.Helper()
	saved := fsOps
	t.Cleanup(func() { fsOps = saved })
	mutate(&fsOps)
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func openFDs(t *testing.T) int {
	t.Helper()
	// Readdirnames reads names only. os.ReadDir also lstats each entry, which
	// fails with EBADF on darwin with Go 1.22 for descriptors that cannot be
	// examined by the time they are listed.
	f, err := os.Open("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	return len(names)
}

// fdBaseline returns the current descriptor count after warming up the
// runtime, so lazily created descriptors (such as the netpoller) do not skew
// later comparisons.
func fdBaseline(t *testing.T) int {
	t.Helper()
	openFDs(t)
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	openFDs(t)
	return openFDs(t)
}

func assertFDs(t *testing.T, want int) {
	t.Helper()
	if got := openFDs(t); got != want {
		t.Fatalf("open descriptors = %d, want %d", got, want)
	}
}

func mustCreate(t *testing.T, path string) *File {
	t.Helper()
	f, err := Create(path)
	if err != nil {
		t.Fatalf("Create(%q): %v", path, err)
	}
	return f
}

func readString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func setUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(old) })
}

func TestCreateContentAndMode(t *testing.T) {
	for _, tc := range []struct {
		umask int
		mode  fs.FileMode
	}{{0o022, 0o644}, {0o077, 0o600}} {
		setUmask(t, tc.umask)
		dir := t.TempDir()
		path := filepath.Join(dir, "p.pid")
		f := mustCreate(t, path)
		if got, want := readString(t, path), strconv.Itoa(os.Getpid())+"\n"; got != want {
			t.Errorf("content = %q, want %q", got, want)
		}
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm() != tc.mode {
			t.Errorf("umask %04o: mode = %v, want regular %v", tc.umask, fi.Mode(), tc.mode)
		}
		if f.Path() != path {
			t.Errorf("Path() = %q, want %q", f.Path(), path)
		}
		if err := f.Remove(); err != nil {
			t.Fatal(err)
		}
		if got := listDir(t, dir); len(got) != 0 {
			t.Errorf("leftover entries: %v", got)
		}
	}
}

func TestRelativePath(t *testing.T) {
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(orig) })
	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	f := mustCreate(t, "rel.pid")
	if err := os.Chdir(orig); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(wd, "rel.pid")
	if f.Path() != want || !filepath.IsAbs(f.Path()) {
		t.Fatalf("Path() = %q, want %q", f.Path(), want)
	}
	if _, err := os.Lstat(want); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(want); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pid file still present: %v", err)
	}
}

func TestCreateExisting(t *testing.T) {
	setup := map[string]func(t *testing.T, dir, path string){
		"file": func(t *testing.T, dir, path string) {
			if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"dir": func(t *testing.T, dir, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"symlink": func(t *testing.T, dir, path string) {
			if err := os.WriteFile(filepath.Join(dir, "target"), []byte("t"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("target", path); err != nil {
				t.Fatal(err)
			}
		},
		"broken symlink": func(t *testing.T, dir, path string) {
			if err := os.Symlink("nowhere", path); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, mk := range setup {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "p.pid")
			mk(t, dir, path)
			before := listDir(t, dir)
			beforeInfo, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			var beforeLink, beforeContent string
			if beforeInfo.Mode()&fs.ModeSymlink != 0 {
				beforeLink, _ = os.Readlink(path)
			} else if beforeInfo.Mode().IsRegular() {
				beforeContent = readString(t, path)
			}
			base := fdBaseline(t)

			f, err := Create(path)
			if err == nil || f != nil {
				t.Fatalf("Create = (%v, %v), want error", f, err)
			}
			if !errors.Is(err, fs.ErrExist) {
				t.Errorf("err = %v, want fs.ErrExist", err)
			}
			var pe *fs.PathError
			if !errors.As(err, &pe) || pe.Path != path || pe.Op != "create" {
				t.Errorf("err = %#v, want *fs.PathError{Op: create, Path: %q}", err, path)
			}
			if got := listDir(t, dir); !reflect.DeepEqual(got, before) {
				t.Errorf("directory changed: %v -> %v", before, got)
			}
			afterInfo, _ := os.Lstat(path)
			if !os.SameFile(beforeInfo, afterInfo) || afterInfo.Mode() != beforeInfo.Mode() {
				t.Error("existing entry was replaced")
			}
			if beforeLink != "" {
				if l, _ := os.Readlink(path); l != beforeLink {
					t.Errorf("symlink target = %q, want %q", l, beforeLink)
				}
			}
			if beforeContent != "" && readString(t, path) != beforeContent {
				t.Error("content changed")
			}
			assertFDs(t, base)
		})
	}
}

func TestCreateMissingParent(t *testing.T) {
	dir := t.TempDir()
	base := fdBaseline(t)
	_, err := Create(filepath.Join(dir, "no", "such", "p.pid"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}
	if got := listDir(t, dir); len(got) != 0 {
		t.Errorf("entries created: %v", got)
	}
	assertFDs(t, base)
}

func TestRemoveOwn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	base := fdBaseline(t)
	f := mustCreate(t, path)
	assertFDs(t, base+1) // the held descriptor, nothing else
	if err := f.Remove(); err != nil {
		t.Fatal(err)
	}
	assertFDs(t, base)
	if err := f.Remove(); err != nil {
		t.Fatalf("second Remove = %v, want nil", err)
	}
	assertFDs(t, base)
	if got := listDir(t, dir); len(got) != 0 {
		t.Errorf("leftover entries: %v", got)
	}
}

func TestRemoveReplaced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	other := filepath.Join(dir, "other")
	f := mustCreate(t, path)
	// The original still exists, so the replacement is a different inode.
	if err := os.WriteFile(other, []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}
	base := fdBaseline(t) - 1
	if err := f.Remove(); err != ErrNotOwned {
		t.Fatalf("Remove = %v, want ErrNotOwned", err)
	}
	assertFDs(t, base)
	if got := readString(t, path); got != "other" {
		t.Errorf("replacement content = %q", got)
	}
}

func TestRemoveSymlinkToOwn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	alias := filepath.Join(dir, "alias")
	f := mustCreate(t, path)
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(alias, path); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove(); err != ErrNotOwned {
		t.Fatalf("Remove = %v, want ErrNotOwned", err)
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("symlink gone: %v %v", fi, err)
	}
}

func TestRemoveMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	f := mustCreate(t, path)
	os.Remove(path)
	if err := f.Remove(); err != ErrMissing {
		t.Fatalf("Remove = %v, want ErrMissing", err)
	}
	if err := f.Remove(); err != ErrMissing {
		t.Fatalf("second Remove = %v, want ErrMissing", err)
	}
}

func TestConcurrentCreateSamePath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	const n = 64
	var wg sync.WaitGroup
	start := make(chan struct{})
	files := make([]*File, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			files[i], errs[i] = Create(path)
		}()
	}
	close(start)
	wg.Wait()
	var winner *File
	for i := range n {
		if errs[i] == nil {
			if winner != nil {
				t.Fatal("more than one Create succeeded")
			}
			winner = files[i]
		} else if !errors.Is(errs[i], fs.ErrExist) {
			t.Errorf("err = %v, want fs.ErrExist", errs[i])
		}
	}
	if winner == nil {
		t.Fatal("no Create succeeded")
	}
	if got := listDir(t, dir); !reflect.DeepEqual(got, []string{"p.pid"}) {
		t.Errorf("entries = %v", got)
	}
	if err := winner.Remove(); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentCreateDistinctPaths(t *testing.T) {
	dir := t.TempDir()
	const n = 64
	var wg sync.WaitGroup
	start := make(chan struct{})
	files := make([]*File, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			files[i], errs[i] = Create(filepath.Join(dir, "p"+strconv.Itoa(i)+".pid"))
		}()
	}
	close(start)
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("Create %d: %v", i, errs[i])
		}
	}
	if got := len(listDir(t, dir)); got != n {
		t.Errorf("entries = %d, want %d", got, n)
	}
	for i := range n {
		if err := files[i].Remove(); err != nil {
			t.Errorf("Remove %d: %v", i, err)
		}
	}
	if got := listDir(t, dir); len(got) != 0 {
		t.Errorf("leftover entries: %v", got)
	}
}

func TestConcurrentRemoveSharesResult(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	base := fdBaseline(t)
	f := mustCreate(t, path)
	const n = 64
	var calls atomic.Int32
	var arrived atomic.Int32
	ready := make(chan struct{})
	errSentinel := errors.New("injected remove failure")
	withOps(t, func(o *fileOps) {
		o.removeTarget = func(string) error {
			calls.Add(1)
			// Hold the first call until every goroutine is about to call
			// Remove, so the others must wait on it rather than finish early.
			<-ready
			return errSentinel
		}
	})
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if arrived.Add(1) == n {
				close(ready)
			}
			errs[i] = f.Remove()
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != errSentinel {
			t.Errorf("Remove %d = %v, want %v", i, err, errSentinel)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("removeTarget calls = %d, want 1", got)
	}
	assertFDs(t, base)
	// Removal "failed", so the pid file remains; clean it up here.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// assertPrePublishFailure runs Create with hooks already modified and asserts
// the common pre-publish failure contract.
func assertPrePublishFailure(t *testing.T, dir, path string, cause error) error {
	t.Helper()
	base := fdBaseline(t)
	f, err := Create(path)
	if err == nil || f != nil {
		t.Fatalf("Create = (%v, %v), want error", f, err)
	}
	if !errors.Is(err, cause) {
		t.Errorf("err = %v, want cause %v", err, cause)
	}
	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Path != path || pe.Op != "create" {
		t.Errorf("err = %#v, want *fs.PathError{Op: create, Path: %q}", err, path)
	}
	if _, lerr := os.Lstat(path); !errors.Is(lerr, fs.ErrNotExist) {
		t.Errorf("target exists after failure: %v", lerr)
	}
	assertFDs(t, base)
	return err
}

func TestCreateOpenFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	withOps(t, func(o *fileOps) {
		o.openTemp = func(string) (*os.File, error) {
			return nil, &fs.PathError{Op: "open", Path: "/secret-temp-name", Err: syscall.EIO}
		}
	})
	err := assertPrePublishFailure(t, dir, path, syscall.EIO)
	if strings.Contains(err.Error(), "secret-temp-name") {
		t.Errorf("error mentions temporary name: %v", err)
	}
	if got := listDir(t, dir); len(got) != 0 {
		t.Errorf("entries: %v", got)
	}
}

func TestCreateTempNameCollision(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	if err := os.WriteFile(filepath.Join(dir, "taken"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var names atomic.Int32
	var opens atomic.Int32
	withOps(t, func(o *fileOps) {
		orig := o.openTemp
		o.openTemp = func(name string) (*os.File, error) {
			opens.Add(1)
			return orig(name)
		}
		o.tempName = func() string {
			if names.Add(1) <= 3 {
				return "taken"
			}
			return "fresh"
		}
	})
	f := mustCreate(t, path)
	if opens.Load() != 4 {
		t.Errorf("open attempts = %d, want 4", opens.Load())
	}
	if err := f.Remove(); err != nil {
		t.Fatal(err)
	}
	if got := listDir(t, dir); !reflect.DeepEqual(got, []string{"taken"}) {
		t.Errorf("entries = %v", got)
	}
	if got := readString(t, filepath.Join(dir, "taken")); got != "x" {
		t.Errorf("colliding file modified: %q", got)
	}
}

func TestCreateTempNameExhausted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	if err := os.WriteFile(filepath.Join(dir, "taken"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var opens atomic.Int32
	withOps(t, func(o *fileOps) {
		orig := o.openTemp
		o.openTemp = func(name string) (*os.File, error) {
			opens.Add(1)
			return orig(name)
		}
		o.tempName = func() string { return "taken" }
	})
	err := assertPrePublishFailure(t, dir, path, errTempNameExhausted)
	if errors.Is(err, fs.ErrExist) {
		t.Errorf("exhaustion must not look like fs.ErrExist: %v", err)
	}
	if opens.Load() != 10 {
		t.Errorf("open attempts = %d, want 10", opens.Load())
	}
	if got := listDir(t, dir); !reflect.DeepEqual(got, []string{"taken"}) {
		t.Errorf("entries = %v", got)
	}
	if got := readString(t, filepath.Join(dir, "taken")); got != "x" {
		t.Errorf("foreign file modified: %q", got)
	}
}

// tempNameSequence makes the generator return first, then "fresh" forever, and
// records every name passed to openTemp.
func tempNameSequence(t *testing.T, first []string) *[]string {
	t.Helper()
	var mu sync.Mutex
	var opened []string
	var n int
	withOps(t, func(o *fileOps) {
		orig := o.openTemp
		o.openTemp = func(name string) (*os.File, error) {
			mu.Lock()
			opened = append(opened, name)
			mu.Unlock()
			return orig(name)
		}
		o.tempName = func() string {
			mu.Lock()
			defer mu.Unlock()
			n++
			if n <= len(first) {
				return first[n-1]
			}
			return "fresh"
		}
	})
	return &opened
}

func testCreateSkipsTargetName(t *testing.T, targetBase, candidate string) {
	dir := t.TempDir()
	path := filepath.Join(dir, targetBase)
	opened := tempNameSequence(t, []string{candidate})
	base := fdBaseline(t)
	f := mustCreate(t, path)
	if got, want := readString(t, path), strconv.Itoa(os.Getpid())+"\n"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
	for _, name := range *opened {
		if strings.EqualFold(filepath.Base(name), targetBase) {
			t.Errorf("openTemp called with %q, which names the target", name)
		}
	}
	if err := f.Remove(); err != nil {
		t.Fatal(err)
	}
	if got := listDir(t, dir); len(got) != 0 {
		t.Errorf("entries after Remove: %v", got)
	}
	assertFDs(t, base)
}

func TestCreateSkipsTempNameEqualToTarget(t *testing.T) {
	const b = ".lapid-00000000000000aa.tmp"
	testCreateSkipsTargetName(t, b, b)
}

func TestCreateSkipsTempNameEqualToTargetIgnoringCase(t *testing.T) {
	testCreateSkipsTargetName(t, ".lapid-00000000000000aa.tmp", ".LAPID-00000000000000AA.TMP")
}

func TestCreateTempNameAlwaysTarget(t *testing.T) {
	dir := t.TempDir()
	const b = ".lapid-00000000000000aa.tmp"
	path := filepath.Join(dir, b)
	var opens atomic.Int32
	withOps(t, func(o *fileOps) {
		o.openTemp = func(name string) (*os.File, error) {
			opens.Add(1)
			return nil, errors.New("openTemp must not be called")
		}
		o.tempName = func() string { return b }
	})
	err := assertPrePublishFailure(t, dir, path, errTempNameExhausted)
	if errors.Is(err, fs.ErrExist) {
		t.Errorf("exhaustion must not look like fs.ErrExist: %v", err)
	}
	if opens.Load() != 0 {
		t.Errorf("openTemp calls = %d, want 0", opens.Load())
	}
	if got := listDir(t, dir); len(got) != 0 {
		t.Errorf("entries: %v", got)
	}
}

func TestCreateWriteFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	var removed atomic.Int32
	withOps(t, func(o *fileOps) {
		orig := o.removeTemp
		o.write = func(*os.File, []byte) error { return syscall.EIO }
		o.removeTemp = func(name string) error {
			removed.Add(1)
			return orig(name)
		}
	})
	assertPrePublishFailure(t, dir, path, syscall.EIO)
	if removed.Load() != 1 {
		t.Errorf("removeTemp calls = %d, want 1", removed.Load())
	}
	if got := listDir(t, dir); len(got) != 0 {
		t.Errorf("entries: %v", got)
	}
}

func TestCreateLinkFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	var removed atomic.Int32
	withOps(t, func(o *fileOps) {
		orig := o.removeTemp
		o.link = func(oldname, newname string) error {
			return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EIO}
		}
		o.removeTemp = func(name string) error {
			removed.Add(1)
			return orig(name)
		}
	})
	err := assertPrePublishFailure(t, dir, path, syscall.EIO)
	var le *os.LinkError
	if errors.As(err, &le) {
		t.Errorf("error exposes *os.LinkError with the temporary name: %v", err)
	}
	if removed.Load() != 1 {
		t.Errorf("removeTemp calls = %d, want 1", removed.Load())
	}
	if got := listDir(t, dir); len(got) != 0 {
		t.Errorf("entries: %v", got)
	}
}

func TestCreatePrePublishFailureKeepsOriginalCause(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	var removed atomic.Int32
	withOps(t, func(o *fileOps) {
		o.write = func(*os.File, []byte) error { return syscall.EIO }
		o.removeTemp = func(string) error {
			removed.Add(1)
			return syscall.EACCES
		}
	})
	err := assertPrePublishFailure(t, dir, path, syscall.EIO)
	if errors.Is(err, syscall.EACCES) {
		t.Errorf("removal error replaced the cause: %v", err)
	}
	if removed.Load() != 1 {
		t.Errorf("removeTemp calls = %d, want 1", removed.Load())
	}
}

func TestCreateTempRemovalFailsAfterPublish(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	base := fdBaseline(t)
	withOps(t, func(o *fileOps) {
		o.removeTemp = func(string) error { return syscall.EIO }
	})
	f, err := Create(path)
	if err != nil || f == nil {
		t.Fatalf("Create = (%v, %v), want success", f, err)
	}
	if got, want := readString(t, path), strconv.Itoa(os.Getpid())+"\n"; got != want {
		t.Errorf("content = %q", got)
	}
	names := listDir(t, dir)
	if len(names) != 2 {
		t.Fatalf("entries = %v, want pid file plus leftover hard link", names)
	}
	assertFDs(t, base+1)
	if err := f.Remove(); err != nil {
		t.Fatalf("Remove = %v", err)
	}
	assertFDs(t, base)
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pid file still present: %v", err)
	}
	for _, n := range listDir(t, dir) { // the leftover temporary link
		if err := os.Remove(filepath.Join(dir, n)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemoveLstatError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	base := fdBaseline(t)
	f := mustCreate(t, path)
	withOps(t, func(o *fileOps) {
		o.lstat = func(name string) (fs.FileInfo, error) {
			return nil, &fs.PathError{Op: "lstat", Path: name, Err: syscall.EIO}
		}
	})
	err := f.Remove()
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("Remove = %v, want EIO", err)
	}
	assertFDs(t, base)
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("pid file should remain: %v", err)
	}
}

func TestRemoveParentNotDirectory(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "d", "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sub, "x.pid")
	base := fdBaseline(t)
	f := mustCreate(t, path)
	moved := filepath.Join(dir, "d", "moved")
	if err := os.Rename(sub, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sub, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := f.Remove()
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Remove = %v, want ENOTDIR", err)
	}
	if errors.Is(err, ErrMissing) {
		t.Errorf("ENOTDIR must not be reported as ErrMissing: %v", err)
	}
	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Path != path {
		t.Errorf("err = %#v, want *fs.PathError with Path %q", err, path)
	}
	if _, serr := os.Stat(filepath.Join(moved, "x.pid")); serr != nil {
		t.Errorf("moved pid file should remain: %v", serr)
	}
	assertFDs(t, base)
	if err2 := f.Remove(); err2 != err {
		t.Errorf("second Remove = %v, want identical error %v", err2, err)
	}
}

func TestRemoveTargetErrorIsSticky(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	base := fdBaseline(t)
	f := mustCreate(t, path)
	var calls atomic.Int32
	withOps(t, func(o *fileOps) {
		o.removeTarget = func(name string) error {
			calls.Add(1)
			return &fs.PathError{Op: "remove", Path: name, Err: syscall.EIO}
		}
	})
	first := f.Remove()
	if !errors.Is(first, syscall.EIO) {
		t.Fatalf("Remove = %v, want EIO", first)
	}
	assertFDs(t, base)
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("pid file should remain: %v", err)
	}
	fsOps.removeTarget = os.Remove // the cause is gone; Remove must still not retry
	if second := f.Remove(); second != first {
		t.Errorf("second Remove = %v, want %v", second, first)
	}
	if calls.Load() != 1 {
		t.Errorf("removeTarget calls = %d, want 1", calls.Load())
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("pid file should still remain: %v", err)
	}
}

func TestRemoveTargetVanishes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	f := mustCreate(t, path)
	withOps(t, func(o *fileOps) {
		o.removeTarget = func(name string) error {
			return &fs.PathError{Op: "remove", Path: name, Err: syscall.ENOENT}
		}
	})
	if err := f.Remove(); err != ErrMissing {
		t.Fatalf("Remove = %v, want ErrMissing", err)
	}
}

func TestRemoveDoesNotRemoveDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.pid")
	base := fdBaseline(t)
	f := mustCreate(t, path)
	realRemove := fsOps.removeTarget
	withOps(t, func(o *fileOps) {
		o.removeTarget = func(name string) error {
			// Replace the verified file with an empty directory between the
			// comparison and the removal.
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(name, 0o755); err != nil {
				t.Fatal(err)
			}
			return realRemove(name)
		}
	})
	if err := f.Remove(); err == nil {
		t.Fatal("Remove = nil, want an error for a directory in place of the pid file")
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() {
		t.Fatalf("directory removed or missing: %v %v", fi, err)
	}
	assertFDs(t, base)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func TestHeldDescriptorNotInherited(t *testing.T) {
	// Push the descriptor number up so the child's own runtime descriptors
	// cannot coincide with it.
	var pad []*os.File
	for range 40 {
		p, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		pad = append(pad, p)
	}
	t.Cleanup(func() {
		for _, p := range pad {
			p.Close()
		}
	})
	dir := t.TempDir()
	f := mustCreate(t, filepath.Join(dir, "p.pid"))
	defer f.Remove()
	fd := int(f.file.Fd())
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		t.Fatalf("descriptor %d not open in parent: %v", fd, err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperChildDescriptor$", "-test.v")
	cmd.Env = append(os.Environ(), "LAPID_TEST_CHILD_FD="+strconv.Itoa(fd))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "--- PASS: TestHelperChildDescriptor") {
		t.Fatalf("child did not run the check:\n%s", out)
	}
}

// TestHelperChildDescriptor runs only in the child started by
// TestHeldDescriptorNotInherited.
func TestHelperChildDescriptor(t *testing.T) {
	s := os.Getenv("LAPID_TEST_CHILD_FD")
	if s == "" {
		t.Skip("helper for TestHeldDescriptorNotInherited")
	}
	fd, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != syscall.EBADF {
		t.Fatalf("Fstat(%d) = %v, want EBADF (descriptor inherited)", fd, err)
	}
}
