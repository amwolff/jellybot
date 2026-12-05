package fsop

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeSource(t *testing.T, dir string, size int) (string, []byte, time.Time) {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*7 + i/251)
	}
	path := filepath.Join(dir, "the other movie with Mace Windu.mkv")
	// 0640 differs from the 0600 of temporary files, so the tests see
	// whether the copy keeps the mode.
	if err := os.WriteFile(path, data, 0o640); err != nil { //nolint:gosec // see above
		t.Fatal(err)
	}
	mtime := time.Date(2014, 5, 6, 7, 8, 9, 0, time.UTC)
	if err := os.Chtimes(path, time.Time{}, mtime); err != nil {
		t.Fatal(err)
	}
	return path, data, mtime
}

func assertFile(t *testing.T, path string, data []byte, mtime time.Time, perm fs.FileMode) {
	t.Helper()
	got, err := os.ReadFile(path) //nolint:gosec // test paths
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("%s differs from the source", path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(mtime) {
		t.Fatalf("mtime = %v, want %v", fi.ModTime(), mtime)
	}
	if fi.Mode().Perm() != perm {
		t.Fatalf("mode = %v, want %v", fi.Mode().Perm(), perm)
	}
}

func assertNoTemp(t *testing.T, dir string) {
	t.Helper()
	// Not filepath.Glob: the brackets of "[tmdbid-603]" are a pattern.
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".jellybot-") {
			t.Fatalf("a temporary file remains: %s", e.Name())
		}
	}
}

func dstPath(root string) string {
	return filepath.Join(root, "Movies", "The Matrix (1999) [tmdbid-603]", "The Matrix (1999) [tmdbid-603].mkv")
}

func TestCopy(t *testing.T) {
	src, data, mtime := writeSource(t, t.TempDir(), 3<<20+17)
	dst := dstPath(t.TempDir())

	var last, total int64
	a := &Applier{Mode: Copy, Progress: func(d, tt int64) { last, total = d, tt }}
	if err := a.Apply(context.Background(), src, dst); err != nil {
		t.Fatal(err)
	}
	assertFile(t, dst, data, mtime, 0o640)
	assertFile(t, src, data, mtime, 0o640)
	assertNoTemp(t, filepath.Dir(dst))
	if total != 2*int64(len(data)) || last != total {
		t.Fatalf("progress = %d/%d", last, total)
	}
}

func TestMove(t *testing.T) {
	dir := t.TempDir()
	src, data, mtime := writeSource(t, dir, 1000)
	dst := dstPath(dir)

	a := &Applier{Mode: Move}
	if err := a.Apply(context.Background(), src, dst); err != nil {
		t.Fatal(err)
	}
	assertFile(t, dst, data, mtime, 0o640)
	if _, err := os.Stat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("source still exists: %v", err)
	}
}

func TestMoveAcrossFilesystems(t *testing.T) {
	src, data, mtime := writeSource(t, t.TempDir(), 300_000)
	dst := dstPath(t.TempDir())

	var renames int
	a := &Applier{Mode: Move}
	a.rename = func(oldpath, newpath string) error {
		renames++
		if oldpath == src {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
		}
		return os.Rename(oldpath, newpath)
	}
	if err := a.Apply(context.Background(), src, dst); err != nil {
		t.Fatal(err)
	}
	assertFile(t, dst, data, mtime, 0o640)
	assertNoTemp(t, filepath.Dir(dst))
	if _, err := os.Stat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("source still exists: %v", err)
	}
	if renames != 2 {
		t.Fatalf("renames = %d, want 2", renames)
	}
}

func TestNeverOverwrite(t *testing.T) {
	for _, mode := range []Mode{Copy, Move} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			src, data, mtime := writeSource(t, dir, 1000)
			dst := dstPath(dir)
			if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, []byte("precious"), 0o600); err != nil {
				t.Fatal(err)
			}

			a := &Applier{Mode: mode}
			if err := a.Apply(context.Background(), src, dst); !errors.Is(err, ErrExists) {
				t.Fatalf("err = %v, want ErrExists", err)
			}
			if got, _ := os.ReadFile(dst); string(got) != "precious" { //nolint:gosec // test paths
				t.Fatalf("destination changed to %q", got)
			}
			assertFile(t, src, data, mtime, 0o640)
		})
	}
}

func TestMismatchLeavesNothing(t *testing.T) {
	for _, mode := range []Mode{Copy, Move} {
		t.Run(mode.String(), func(t *testing.T) {
			src, data, mtime := writeSource(t, t.TempDir(), 200_000)
			dst := dstPath(t.TempDir())

			a := &Applier{Mode: mode}
			a.rename = func(oldpath, newpath string) error {
				if oldpath == src {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
				}
				return os.Rename(oldpath, newpath)
			}
			a.beforeVerify = func(tmpPath string) {
				f, err := os.OpenFile(tmpPath, os.O_RDWR, 0) //nolint:gosec // test paths
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteAt([]byte{0xFF ^ data[1234]}, 1234); err != nil {
					t.Fatal(err)
				}
				_ = f.Close()
			}

			if err := a.Apply(context.Background(), src, dst); !errors.Is(err, ErrMismatch) {
				t.Fatalf("err = %v, want ErrMismatch", err)
			}
			if _, err := os.Stat(dst); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("destination exists: %v", err)
			}
			assertNoTemp(t, filepath.Dir(dst))
			assertFile(t, src, data, mtime, 0o640)
		})
	}
}

func TestFinalRenameFailureLeavesNothing(t *testing.T) {
	src, _, _ := writeSource(t, t.TempDir(), 1000)
	dst := dstPath(t.TempDir())
	boom := errors.New("boom")

	a := &Applier{Mode: Copy}
	a.rename = func(string, string) error { return boom }
	if err := a.Apply(context.Background(), src, dst); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	assertNoTemp(t, filepath.Dir(dst))
}

func TestCanceled(t *testing.T) {
	src, _, _ := writeSource(t, t.TempDir(), 3<<20)
	dst := dstPath(t.TempDir())

	ctx, cancel := context.WithCancel(context.Background())
	a := &Applier{Mode: Copy, Progress: func(done, _ int64) {
		if done > 0 {
			cancel()
		}
	}}
	if err := a.Apply(ctx, src, dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	assertNoTemp(t, filepath.Dir(dst))
	if _, err := os.Stat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("destination exists: %v", err)
	}
}

// applyModes are the ways that files go into the library: a copy, a move
// by renaming, and a move across filesystems, which copies.
var applyModes = []struct {
	name  string
	mode  Mode
	exdev bool
}{{"copy", Copy, false}, {"move", Move, false}, {"move across filesystems", Move, true}}

// crossDevice makes each rename of a path in dir fail as a rename across
// filesystems.
func crossDevice(a *Applier, dir string) {
	a.rename = func(oldpath, newpath string) error {
		if filepath.Dir(oldpath) == dir {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
		}
		return os.Rename(oldpath, newpath)
	}
}

func TestOverrides(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix modes and owners")
	}
	modes, err := ParseModes("D0750,F0604")
	if err != nil {
		t.Fatal(err)
	}
	owner := Owner{UID: os.Getuid(), GID: os.Getgid(), Set: true}

	for _, am := range applyModes {
		t.Run(am.name, func(t *testing.T) {
			root := t.TempDir()
			src, data, mtime := writeSource(t, root, 1000)

			lib := filepath.Join(root, "lib")
			if err := os.Mkdir(lib, 0o700); err != nil {
				t.Fatal(err)
			}
			dst := dstPath(lib)

			a := &Applier{Mode: am.mode, Modes: modes, Owner: owner}
			if am.exdev {
				crossDevice(a, root)
			}
			if err := a.Apply(context.Background(), src, dst); err != nil {
				t.Fatal(err)
			}
			assertFile(t, dst, data, mtime, 0o604)

			for _, d := range []string{filepath.Join(lib, "Movies"), filepath.Dir(dst)} {
				fi, err := os.Stat(d)
				if err != nil {
					t.Fatal(err)
				}
				if fi.Mode().Perm() != 0o750 {
					t.Fatalf("%s mode = %v, want 0750", d, fi.Mode().Perm())
				}
			}
			// A directory that existed before keeps its mode.
			if fi, _ := os.Stat(lib); fi.Mode().Perm() != 0o700 {
				t.Fatalf("existing directory mode changed to %v", fi.Mode().Perm())
			}
		})
	}
}

func TestParseModes(t *testing.T) {
	tests := []struct {
		in   string
		want Modes
		str  string
	}{
		{"D0700,F0600", Modes{Dir: 0o700, File: 0o600, HasDir: true, HasFile: true}, "D0700,F0600"},
		{"F644", Modes{File: 0o644, HasFile: true}, "F0644"},
		{"0755", Modes{Dir: 0o755, File: 0o755, HasDir: true, HasFile: true}, "D0755,F0755"},
		{"D2775, F0664", Modes{Dir: 0o775 | fs.ModeSetgid, File: 0o664, HasDir: true, HasFile: true}, "D2775,F0664"},
		{"0700,F0600", Modes{Dir: 0o700, File: 0o600, HasDir: true, HasFile: true}, "D0700,F0600"},
		{"", Modes{}, ""},
	}
	for _, tt := range tests {
		got, err := ParseModes(tt.in)
		if err != nil {
			t.Errorf("ParseModes(%q): %v", tt.in, err)
			continue
		}
		if got != tt.want {
			t.Errorf("ParseModes(%q) = %+v, want %+v", tt.in, got, tt.want)
		}
		if s := got.String(); s != tt.str {
			t.Errorf("String() = %q, want %q", s, tt.str)
		}
	}

	for _, bad := range []string{"D", "F0800", "u+rwx", "D0700,,F0600", "17777", "Dx", "D-1", "0o755"} {
		if _, err := ParseModes(bad); err == nil {
			t.Errorf("ParseModes(%q) succeeded", bad)
		}
	}
}

func TestParseOwner(t *testing.T) {
	got, err := ParseOwner("1000:1000")
	if err != nil || got != (Owner{UID: 1000, GID: 1000, Set: true}) || got.String() != "1000:1000" {
		t.Fatalf("ParseOwner = %+v, %v", got, err)
	}
	if got, err := ParseOwner(""); err != nil || got.Set {
		t.Fatalf("ParseOwner(\"\") = %+v, %v", got, err)
	}
	for _, bad := range []string{"1000", "user:group", "1000:", ":1000", "-1:0", "1:2:3"} {
		if _, err := ParseOwner(bad); err == nil {
			t.Errorf("ParseOwner(%q) succeeded", bad)
		}
	}
}

func TestMoveRollsBackWhenOverrideFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a user that cannot chown to another user")
	}
	dir := t.TempDir()
	src, data, mtime := writeSource(t, dir, 1000)
	dst := dstPath(dir)

	a := &Applier{Mode: Move, Owner: Owner{UID: os.Getuid() + 1, GID: os.Getgid(), Set: true}}
	err := a.Apply(context.Background(), src, dst)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want a permission error", err)
	}
	assertFile(t, src, data, mtime, 0o640)
	if _, err := os.Stat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("destination exists: %v", err)
	}
}

// writeDVD writes a VIDEO_TS directory with the files names, and a hidden
// file that is not one of them.
func writeDVD(t *testing.T, root string, names ...string) (string, map[string][]byte, time.Time) {
	t.Helper()
	dir := filepath.Join(root, "tmdb:603", "VIDEO_TS")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2014, 5, 6, 7, 8, 9, 0, time.UTC)
	files := make(map[string][]byte)
	for i, name := range names {
		data := bytes.Repeat([]byte{byte('a' + i)}, 1000*(i+1))
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o640); err != nil { //nolint:gosec // as in writeSource
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Time{}, mtime); err != nil {
			t.Fatal(err)
		}
		files[name] = data
	}
	if err := os.WriteFile(filepath.Join(dir, ".hidden"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, files, mtime
}

func dvdDst(root string) string {
	return filepath.Join(root, "Movies", "The Matrix (1999) [tmdbid-603]", "VIDEO_TS")
}

var dvdNames = []string{"VIDEO_TS.IFO", "VTS_01_1.VOB", "VTS_01_2.VOB"}

func assertDir(t *testing.T, dir string, files map[string][]byte, mtime time.Time, perm fs.FileMode) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(files) {
		t.Fatalf("%s has %d entries, want %d", dir, len(entries), len(files))
	}
	for name, data := range files {
		assertFile(t, filepath.Join(dir, name), data, mtime, perm)
	}
}

func assertGone(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s exists: %v", p, err)
		}
	}
}

func TestApplyDir(t *testing.T) {
	for _, mode := range []Mode{Copy, Move} {
		t.Run(mode.String(), func(t *testing.T) {
			root := t.TempDir()
			src, files, mtime := writeDVD(t, root, dvdNames...)
			dst := dvdDst(root)

			var last, total int64
			a := &Applier{Mode: mode, Progress: func(d, tt int64) { last, total = d, tt }}
			if err := a.ApplyDir(context.Background(), src, dst, dvdNames); err != nil {
				t.Fatal(err)
			}
			assertDir(t, dst, files, mtime, 0o640)
			if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o755 {
				t.Fatalf("dst = %v, %v; want mode 0755", fi, err)
			}
			assertNoTemp(t, filepath.Dir(dst))
			want := int64(6000)
			for name, data := range files {
				if mode == Copy {
					assertFile(t, filepath.Join(src, name), data, mtime, 0o640)
				} else {
					assertGone(t, filepath.Join(src, name))
				}
			}
			if mode == Copy {
				want *= 2
			}
			// A file that is not one of the names stays.
			if _, err := os.Stat(filepath.Join(src, ".hidden")); err != nil {
				t.Fatal(err)
			}
			if last != want || total != want {
				t.Fatalf("progress = %d/%d, want %d", last, total, want)
			}
		})
	}
}

func TestApplyDirMoveAcrossFilesystems(t *testing.T) {
	root := t.TempDir()
	src, files, mtime := writeDVD(t, root, dvdNames...)
	dst := dvdDst(root)

	a := &Applier{Mode: Move}
	a.rename = func(oldpath, newpath string) error {
		if filepath.Dir(oldpath) == src {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
		}
		return os.Rename(oldpath, newpath)
	}
	if err := a.ApplyDir(context.Background(), src, dst, dvdNames); err != nil {
		t.Fatal(err)
	}
	assertDir(t, dst, files, mtime, 0o640)
	assertNoTemp(t, filepath.Dir(dst))
	for name := range files {
		assertGone(t, filepath.Join(src, name))
	}
}

// TestApplyDirFailure checks that a failure leaves the source as it was,
// and nothing at the destination.
func TestApplyDirFailure(t *testing.T) {
	boom := errors.New("boom")
	for _, tt := range []struct {
		name  string
		mode  Mode
		setup func(a *Applier, src, dst string, cancel context.CancelFunc)
		want  error
	}{
		{"copy differs", Copy, func(a *Applier, _, _ string, _ context.CancelFunc) {
			n := 0
			a.beforeVerify = func(tmpPath string) {
				if n++; n == 2 {
					_ = os.WriteFile(tmpPath, []byte("x"), 0o600)
				}
			}
		}, ErrMismatch},
		{"rename fails", Move, func(a *Applier, src, _ string, _ context.CancelFunc) {
			a.rename = func(oldpath, newpath string) error {
				if oldpath == filepath.Join(src, "VTS_01_1.VOB") {
					return boom
				}
				return os.Rename(oldpath, newpath)
			}
		}, boom},
		{"final rename fails", Move, func(a *Applier, _, dst string, _ context.CancelFunc) {
			a.rename = func(oldpath, newpath string) error {
				if newpath == dst {
					return boom
				}
				return os.Rename(oldpath, newpath)
			}
		}, boom},
		{"copy across filesystems fails", Move, func(a *Applier, src, _ string, _ context.CancelFunc) {
			a.rename = func(oldpath, newpath string) error {
				if filepath.Dir(oldpath) == src {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
				}
				return os.Rename(oldpath, newpath)
			}
			a.beforeVerify = func(tmpPath string) { _ = os.WriteFile(tmpPath, []byte("x"), 0o600) }
		}, ErrMismatch},
		{"destination exists", Copy, func(_ *Applier, _, dst string, _ context.CancelFunc) {
			if err := os.MkdirAll(dst, 0o750); err != nil {
				t.Fatal(err)
			}
		}, ErrExists},
		{"canceled", Move, func(a *Applier, src, _ string, cancel context.CancelFunc) {
			a.rename = func(oldpath, newpath string) error {
				if oldpath == filepath.Join(src, "VIDEO_TS.IFO") {
					cancel()
				}
				return os.Rename(oldpath, newpath)
			}
		}, context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			src, files, mtime := writeDVD(t, root, dvdNames...)
			dst := dvdDst(root)
			a := &Applier{Mode: tt.mode}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tt.setup(a, src, dst, cancel)

			err := a.ApplyDir(ctx, src, dst, dvdNames)
			if !errors.Is(err, tt.want) {
				t.Fatalf("ApplyDir = %v, want %v", err, tt.want)
			}
			for name, data := range files {
				assertFile(t, filepath.Join(src, name), data, mtime, 0o640)
			}
			if tt.want != ErrExists {
				assertGone(t, dst)
			}
			assertNoTemp(t, filepath.Dir(dst))
		})
	}
}

func TestApplyDirOverrides(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix modes and owners")
	}
	modes, err := ParseModes("D0750,F0604")
	if err != nil {
		t.Fatal(err)
	}
	owner := Owner{UID: os.Getuid(), GID: os.Getgid(), Set: true}
	for _, am := range applyModes {
		t.Run(am.name, func(t *testing.T) {
			root := t.TempDir()
			src, files, mtime := writeDVD(t, root, dvdNames...)
			dst := dvdDst(root)
			a := &Applier{Mode: am.mode, Modes: modes, Owner: owner}
			if am.exdev {
				crossDevice(a, src)
			}
			if err := a.ApplyDir(context.Background(), src, dst, dvdNames); err != nil {
				t.Fatal(err)
			}
			assertDir(t, dst, files, mtime, 0o604)
			for _, d := range []string{filepath.Dir(dst), dst} {
				if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != 0o750 {
					t.Fatalf("%s = %v, %v; want mode 0750", d, fi, err)
				}
			}
		})
	}
}

// upper is a conversion: it writes the bytes of src in upper case to dst.
// It checks that dst is a new, empty file.
func upper(t *testing.T, wantDir string) func(ctx context.Context, src, dst string) error {
	return func(_ context.Context, src, dst string) error {
		if filepath.Dir(dst) != wantDir {
			t.Errorf("convert got %s, want a file in %s", dst, wantDir)
		}
		if fi, err := os.Stat(dst); err != nil || fi.Size() != 0 {
			t.Errorf("convert got %s: %v, want an empty file", dst, err)
		}
		b, err := os.ReadFile(src) //nolint:gosec // test paths
		if err != nil {
			return err
		}
		return os.WriteFile(dst, bytes.ToUpper(b), 0o600) //nolint:gosec // test paths
	}
}

func writeText(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join(dir, "Movie.pl.txt")
	if err := os.WriteFile(src, []byte("{0}{25}hello\n"), 0o640); err != nil { //nolint:gosec // 0640 differs from the 0600 of temporary files
		t.Fatal(err)
	}
	return src
}

func TestConvert(t *testing.T) {
	for _, mode := range []Mode{Copy, Move} {
		t.Run(mode.String(), func(t *testing.T) {
			root := t.TempDir()
			src := writeText(t, root)
			dst := filepath.Join(root, "lib", "Movies", "M (2000)", "M (2000).pl.srt")

			a := &Applier{Mode: mode}
			if err := a.Convert(context.Background(), src, dst, upper(t, filepath.Dir(dst))); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(dst) //nolint:gosec // test paths
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "{0}{25}HELLO\n" {
				t.Fatalf("dst = %q", got)
			}
			fi, err := os.Stat(dst)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o640 && runtime.GOOS != "windows" {
				t.Fatalf("mode = %v, want the 0640 of the source", fi.Mode().Perm())
			}
			assertNoTemp(t, filepath.Dir(dst))
			_, err = os.Stat(src)
			if mode == Copy && err != nil {
				t.Fatalf("copy removed the source: %v", err)
			}
			if mode == Move {
				assertGone(t, src)
			}
		})
	}
}

func TestConvertOverrides(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix modes and owners")
	}
	modes, err := ParseModes("D0750,F0604")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	src := writeText(t, root)
	dst := filepath.Join(root, "lib", "M (2000).pl.srt")

	a := &Applier{Mode: Move, Modes: modes, Owner: Owner{UID: os.Getuid(), GID: os.Getgid(), Set: true}}
	if err := a.Convert(context.Background(), src, dst, upper(t, filepath.Dir(dst))); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]fs.FileMode{dst: 0o604, filepath.Dir(dst): 0o750} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Fatalf("%s mode = %v, want %v", path, fi.Mode().Perm(), want)
		}
	}
}

func TestConvertFailure(t *testing.T) {
	errConvert := errors.New("convert failed")
	for _, tc := range []struct {
		name string
		// prepare runs before Convert, with the destination.
		prepare func(t *testing.T, dst string)
		a       Applier
		convert func(t *testing.T, dst string) func(ctx context.Context, src, tmp string) error
		cancel  bool
		want    error
	}{
		{
			name: "convert fails",
			convert: func(*testing.T, string) func(context.Context, string, string) error {
				return func(context.Context, string, string) error { return errConvert }
			},
			want: errConvert,
		},
		{
			name: "destination exists",
			prepare: func(t *testing.T, dst string) {
				if err := os.WriteFile(dst, []byte("mine"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			convert: func(t *testing.T, _ string) func(context.Context, string, string) error {
				return func(context.Context, string, string) error {
					t.Error("convert ran")
					return nil
				}
			},
			want: ErrExists,
		},
		{
			name: "destination appears",
			convert: func(t *testing.T, dst string) func(context.Context, string, string) error {
				return func(context.Context, string, string) error {
					if err := os.WriteFile(dst, []byte("mine"), 0o600); err != nil {
						t.Fatal(err)
					}
					return nil
				}
			},
			want: ErrExists,
		},
		{
			name:   "canceled",
			cancel: true,
			convert: func(t *testing.T, _ string) func(context.Context, string, string) error {
				return func(context.Context, string, string) error {
					t.Error("convert ran")
					return nil
				}
			},
			want: context.Canceled,
		},
		{
			name: "override fails",
			a:    Applier{Owner: Owner{UID: os.Getuid() + 1, GID: os.Getgid(), Set: true}},
			convert: func(t *testing.T, dst string) func(context.Context, string, string) error {
				return upper(t, filepath.Dir(dst))
			},
			want: fs.ErrPermission,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.a.Owner.Set && (runtime.GOOS == "windows" || os.Getuid() == 0) {
				t.Skip("needs a user that cannot chown to another user")
			}
			dir := t.TempDir()
			src := writeText(t, dir)
			dst := filepath.Join(dir, "M (2000).pl.srt")
			if tc.prepare != nil {
				tc.prepare(t, dst)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}

			a := tc.a
			a.Mode = Move
			if err := a.Convert(ctx, src, dst, tc.convert(t, dst)); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if got, err := os.ReadFile(src); err != nil || string(got) != "{0}{25}hello\n" { //nolint:gosec // test paths
				t.Fatalf("source = %q, %v", got, err)
			}
			if got, err := os.ReadFile(dst); tc.want == ErrExists && string(got) != "mine" { //nolint:gosec // test paths
				t.Fatalf("destination = %q, %v; want it untouched", got, err)
			}
			if tc.want != ErrExists {
				assertGone(t, dst)
			}
			assertNoTemp(t, dir)
		})
	}
}
