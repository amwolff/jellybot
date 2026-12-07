// Package fsop copies and moves files into the library. The destination
// is byte-identical to the source, unless the caller converts the file
// (see Applier.Convert), and an existing file is never overwritten.
package fsop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// ErrExists is returned when a file is already at the destination.
var ErrExists = errors.New("fsop: destination exists")

// ErrMismatch is returned when the copy differs from the source.
var ErrMismatch = errors.New("fsop: the copy differs from the source")

// Mode is the apply mode.
type Mode int

// Apply modes.
const (
	Copy Mode = iota
	Move
)

func (m Mode) String() string {
	if m == Move {
		return "move"
	}
	return "copy"
}

// Applier copies or moves files.
type Applier struct {
	Mode  Mode
	Modes Modes
	Owner Owner
	// Progress, if set, receives the progress of the current file. For
	// a copy, total is twice the size: the copy and the second read.
	Progress func(done, total int64)

	// Test hooks.
	rename       func(oldpath, newpath string) error
	beforeVerify func(tmpPath string)
}

func (a *Applier) doRename(oldpath, newpath string) error {
	if a.rename != nil {
		return a.rename(oldpath, newpath)
	}
	return os.Rename(oldpath, newpath)
}

func (a *Applier) progress(done, total int64) {
	if a.Progress != nil {
		a.Progress(done, total)
	}
}

// Apply copies or moves the regular file at src to dst. It creates the
// directories of dst that do not exist.
func (a *Applier) Apply(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("fsop: %s is not a regular file", src)
	}

	if err = a.mkdirs(filepath.Dir(dst)); err != nil {
		return err
	}
	if err = mustNotExist(dst); err != nil {
		return err
	}

	if a.Mode == Copy {
		return a.copy(ctx, src, dst, fi)
	}

	err = a.doRename(src, dst)
	switch {
	case err == nil:
		a.progress(fi.Size(), fi.Size())
		if oerr := a.override(dst); oerr != nil {
			// Put the file back, so that the row can be tried again.
			if rerr := a.doRename(dst, src); rerr != nil {
				return errors.Join(oerr, rerr)
			}
			return oerr
		}
		return nil
	case !errors.Is(err, syscall.EXDEV):
		return err
	}

	// A different filesystem: copy, then remove the source.
	if err := a.copy(ctx, src, dst, fi); err != nil {
		return err
	}
	return os.Remove(src)
}

// ApplyDir copies or moves the regular files names of the directory src
// into the new directory dst, as one unit: if it fails, the files are
// in src as before, and dst does not exist. It creates the directories
// of dst that do not exist. Progress receives the progress of all the files.
func (a *Applier) ApplyDir(ctx context.Context, src, dst string, names []string) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}

	infos := make([]fs.FileInfo, len(names))
	var size int64
	for i, name := range names {
		fi, lerr := os.Lstat(filepath.Join(src, name))
		if lerr != nil {
			return lerr
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("fsop: %s is not a regular file", filepath.Join(src, name))
		}
		infos[i], size = fi, size+fi.Size()
	}

	parent := filepath.Dir(dst)
	if err = a.mkdirs(parent); err != nil {
		return err
	}
	if err = mustNotExist(dst); err != nil {
		return err
	}

	// The files go to a temporary directory, which becomes dst when all
	// of them are there.
	tmp, err := os.MkdirTemp(parent, ".jellybot-*")
	if err != nil {
		return err
	}
	var renamed []string // the files that a failure must move back to src
	placed := false
	defer func() {
		if err == nil || placed {
			return
		}
		for _, name := range renamed {
			if rerr := a.doRename(filepath.Join(tmp, name), filepath.Join(src, name)); rerr != nil {
				// tmp still holds a file of the source: keep it.
				err = errors.Join(err, rerr)
				return
			}
		}
		if rerr := os.RemoveAll(tmp); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}()
	// Jellyfin usually runs as another user, who must read the library.
	if err = os.Chmod(tmp, 0o755); err != nil { //nolint:gosec // see above
		return err
	}
	if err = a.overrideDir(tmp); err != nil {
		return err
	}

	copied := a.Mode == Copy
	if !copied {
		for _, name := range names {
			if err = ctx.Err(); err != nil {
				return err
			}
			rerr := a.doRename(filepath.Join(src, name), filepath.Join(tmp, name))
			if rerr != nil && errors.Is(rerr, syscall.EXDEV) {
				// A different filesystem: copy, then remove the source.
				copied = true
				break
			}
			if rerr != nil {
				return rerr
			}
			renamed = append(renamed, name)
			if err = a.override(filepath.Join(tmp, name)); err != nil {
				return err
			}
		}
		if !copied {
			a.progress(size, size)
		}
	}
	if copied {
		var base int64
		for i, name := range names {
			sub := *a
			sub.Progress = func(done, _ int64) { a.progress(base+done, 2*size) }
			if err = sub.copy(ctx, filepath.Join(src, name), filepath.Join(tmp, name), infos[i]); err != nil {
				return err
			}
			base += 2 * infos[i].Size()
		}
	}

	if err = mustNotExist(dst); err != nil {
		return err
	}
	if err = a.doRename(tmp, dst); err != nil {
		return err
	}
	placed = true
	if copied && a.Mode == Move {
		for _, name := range names {
			if err = os.Remove(filepath.Join(src, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Convert writes dst with convert from the regular file at src, and
// then removes src in move mode. convert gets the path of a new, empty
// temporary file next to dst to write. Convert creates the directories
// of dst that do not exist. If convert fails, src is as before, and dst
// does not exist.
func (a *Applier) Convert(ctx context.Context, src, dst string, convert func(ctx context.Context, src, dst string) error) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}

	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("fsop: %s is not a regular file", src)
	}

	if err = a.mkdirs(filepath.Dir(dst)); err != nil {
		return err
	}
	if err = mustNotExist(dst); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".jellybot-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	placed := false
	defer func() {
		if err != nil && !placed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err = tmp.Close(); err != nil {
		return err
	}

	a.progress(0, fi.Size())
	if err = convert(ctx, src, tmpPath); err != nil {
		return err
	}
	if err = a.overrideNew(tmpPath, fi.Mode().Perm()); err != nil {
		return err
	}
	if err = mustNotExist(dst); err != nil {
		return err
	}
	if err = a.doRename(tmpPath, dst); err != nil {
		return err
	}
	placed = true
	a.progress(fi.Size(), fi.Size())
	if a.Mode == Move {
		return os.Remove(src)
	}
	return nil
}

func mustNotExist(path string) error {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return fmt.Errorf("%w: %s", ErrExists, path)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}
	return err
}

// mkdirs creates each directory of dir that does not exist, and applies
// the directory overrides to the directories that it creates.
func (a *Applier) mkdirs(dir string) error {
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		_, err := os.Stat(d)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}

	for i := len(missing) - 1; i >= 0; i-- {
		d := missing[i]
		// Jellyfin usually runs as another user, who must read the library.
		if err := os.Mkdir(d, 0o755); err != nil { //nolint:gosec // see above
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return err
		}
		if err := a.overrideDir(d); err != nil {
			return err
		}
	}
	return nil
}

// overrideDir applies the directory overrides to a new directory.
func (a *Applier) overrideDir(dir string) error {
	if a.Owner.Set {
		if err := os.Chown(dir, a.Owner.UID, a.Owner.GID); err != nil {
			return err
		}
	}
	if a.Modes.HasDir {
		return os.Chmod(dir, a.Modes.Dir)
	}
	return nil
}

// override applies the file overrides to a moved file.
func (a *Applier) override(path string) error {
	if a.Owner.Set {
		if err := os.Chown(path, a.Owner.UID, a.Owner.GID); err != nil {
			return err
		}
	}
	if a.Modes.HasFile {
		return os.Chmod(path, a.Modes.File)
	}
	return nil
}

// overrideNew gives a new file the permissions perm of its source, and
// applies the file overrides.
func (a *Applier) overrideNew(path string, perm fs.FileMode) error {
	if a.Owner.Set {
		if err := os.Chown(path, a.Owner.UID, a.Owner.GID); err != nil {
			return err
		}
	}
	if a.Modes.HasFile {
		perm = a.Modes.File
	}
	return os.Chmod(path, perm)
}

func (a *Applier) copy(ctx context.Context, src, dst string, fi fs.FileInfo) (err error) {
	in, err := os.Open(src) //nolint:gosec // copying the files that the user selected is the purpose
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".jellybot-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	size := fi.Size()
	total := 2 * size
	a.progress(0, total)

	srcSum := sha256.New()
	r := &reader{ctx: ctx, r: in, onRead: func(n int64) { a.progress(n, total) }}
	n, err := io.CopyBuffer(io.MultiWriter(tmp, srcSum), r, make([]byte, 1<<20))
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("fsop: copied %d bytes of %d from %s", n, size, src)
	}
	if err = tmp.Close(); err != nil {
		return err
	}

	if a.beforeVerify != nil {
		a.beforeVerify(tmpPath)
	}
	dstSum, err := sum(ctx, tmpPath, func(n int64) { a.progress(size+n, total) })
	if err != nil {
		return err
	}
	if !bytes.Equal(srcSum.Sum(nil), dstSum) {
		return fmt.Errorf("%w: %s", ErrMismatch, src)
	}

	if err := a.overrideNew(tmpPath, fi.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Chtimes(tmpPath, time.Time{}, fi.ModTime()); err != nil {
		return err
	}

	if err := mustNotExist(dst); err != nil {
		return err
	}
	return a.doRename(tmpPath, dst)
}

// sum returns the SHA-256 of the file at path.
func sum(ctx context.Context, path string, onRead func(int64)) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the temporary copy that jellybot wrote
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.CopyBuffer(h, &reader{ctx: ctx, r: f, onRead: onRead}, make([]byte, 1<<20)); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// reader stops at context cancellation and reports the bytes it read.
type reader struct {
	ctx    context.Context
	r      io.Reader
	n      int64
	onRead func(int64)
}

func (r *reader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	r.n += int64(n)
	if r.onRead != nil && n > 0 {
		r.onRead(r.n)
	}
	return n, err
}
