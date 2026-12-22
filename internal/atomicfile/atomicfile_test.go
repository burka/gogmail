package atomicfile_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/burka/gogmail/internal/atomicfile"
)

func TestWriteReplacesAPrivateFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := atomicfile.Write(path, []byte("after")); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil || string(data) != "after" {
		t.Fatalf("content = %q, %v", data, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", info.Mode(), err)
	}
	assertOnly(t, dir, "file")
}

func TestWriteLeavesNothingBehindWhenItFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The rename cannot replace a directory.
	if err := os.Mkdir(filepath.Join(dir, "file"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := atomicfile.Write(filepath.Join(dir, "file"), []byte("x")); err == nil {
		t.Fatal("want an error")
	}

	assertOnly(t, dir, "file")
}

func TestWriteReportsAMissingDirectory(t *testing.T) {
	t.Parallel()
	if err := atomicfile.Write(filepath.Join(t.TempDir(), "missing", "file"), []byte("x")); err == nil {
		t.Fatal("want an error")
	}
}

func assertOnly(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != name {
		t.Fatalf("directory holds %v, %v; want only %s", entries, err, name)
	}
}

// Without a synced directory a power cut can undo the rename, so a directory
// that cannot be synced is a failure.
func TestWriteReportsADirectoryItCannotSync(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	dir := filepath.Join(t.TempDir(), "unreadable")
	if err := os.Mkdir(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	err := atomicfile.Write(filepath.Join(dir, "file"), []byte("x"))

	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("error = %v, want the directory sync to fail", err)
	}
}
