package go2fuse

import (
	"context"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

// countingFS counts how often directories are listed
type countingFS struct {
	fstest.MapFS
	listed atomic.Int32
}

func (c *countingFS) ReadDir(name string) ([]iofs.DirEntry, error) {
	c.listed.Add(1)
	return c.MapFS.ReadDir(name)
}

// manyFiles is a directory too big to be listed in one read
func manyFiles() (fstest.MapFS, []string) {
	fsys := fstest.MapFS{}
	var names []string
	for i := range 1000 {
		name := fmt.Sprintf("file-with-a-longish-name-%04d", i)
		fsys["dir/"+name] = &fstest.MapFile{}
		names = append(names, name)
	}
	return fsys, names
}

// entries are read from the handle a piece at a time, carrying on from where the kernel says
func TestDirHandle(t *testing.T) {
	fsys, want := manyFiles()
	d := &dirNode{fsys: fsys, path: "dir"}
	h := &dirHandle{dir: d}
	ctx := context.Background()

	rest := func() []string {
		var names []string
		for {
			entry, errno := h.Readdirent(ctx)
			if errno != 0 {
				t.Fatalf("Readdirent: %v", errno)
			}
			if entry == nil {
				return names
			}
			names = append(names, entry.Name)
		}
	}
	if got := rest(); !slices.Equal(got, want) {
		t.Errorf("listed %d entries, want %d", len(got), len(want))
	}
	for _, from := range []int{0, 10, len(want)} {
		if errno := h.Seekdir(ctx, uint64(from)); errno != 0 {
			t.Fatalf("Seekdir(%d): %v", from, errno)
		}
		if got := rest(); !slices.Equal(got, want[from:]) {
			t.Errorf("after Seekdir(%d): %d entries, want %d", from, len(got), len(want)-from)
		}
	}
}

func TestReadDir_keptByKernel(t *testing.T) {
	files, want := manyFiles()
	fsys := &countingFS{MapFS: files}
	dir := filepath.Join(mountFS(t, fsys), "dir")

	list := func() {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		if !slices.Equal(names, want) {
			t.Fatalf("listed %d entries, want %d", len(names), len(want))
		}
	}
	list()
	before := fsys.listed.Load()
	list()
	list()
	if after := fsys.listed.Load(); after != before {
		t.Errorf("the directory was listed again %d times, want the kernel to have kept it", after-before)
	}
}
