package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// LayeredFS only knows the OCI image spec's names, so what overlayfs recorded as a deletion has to become one of them, or the "deleted" file comes back.
func TestOCIWhiteouts_deletion(t *testing.T) {
	upper := t.TempDir()
	if err := os.Mkdir(filepath.Join(upper, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mknod(filepath.Join(upper, "dir", "gone"), syscall.S_IFCHR, 0); err != nil {
		t.Skipf("cannot create the 0:0 character device which overlayfs leaves for a deletion: %v", err)
	}

	if err := ociWhiteouts(upper); err != nil {
		t.Fatal(err)
	}

	merged := &LayeredFS{layers: []fs.FS{os.DirFS(upper), tarLayer(t, "dir/gone")}}
	if _, err := merged.Lstat("dir/gone"); err == nil {
		t.Error("dir/gone is still there")
	}
}

func TestOCIWhiteouts_opaqueDir(t *testing.T) {
	upper := t.TempDir()
	replaced := filepath.Join(upper, "replaced")
	if err := os.Mkdir(replaced, 0o755); err != nil {
		t.Fatal(err)
	}
	// ("user." rather than "trusted.", which takes privilege to set)
	if err := syscall.Setxattr(replaced, "user.overlay.opaque", []byte("y"), 0); err != nil {
		t.Skipf("cannot set the xattr which overlayfs uses to mark a directory opaque: %v", err)
	}

	if err := ociWhiteouts(upper); err != nil {
		t.Fatal(err)
	}

	merged := &LayeredFS{layers: []fs.FS{os.DirFS(upper), tarLayer(t, "replaced/old")}}
	if _, err := merged.Lstat("replaced/old"); err == nil {
		t.Error("replaced/old, from beneath the opaque directory, is still there")
	}
}

// tarLayer is a layer holding one empty file, to stand for what is beneath an upper dir.
func tarLayer(t *testing.T, name string) fs.FS {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return os.DirFS(dir)
}
