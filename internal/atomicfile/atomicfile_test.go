package atomicfile_test

import (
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
