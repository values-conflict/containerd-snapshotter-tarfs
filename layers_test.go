package main

import (
	"archive/tar"
	"bytes"
	"io/fs"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/jonjohnsonjr/targz/tarfs"
)

type tarEntry struct {
	header tar.Header
	body   string
}

func dirEntry(name string) tarEntry {
	return tarEntry{header: tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0o755}}
}

func fileEntry(name, body string) tarEntry {
	return tarEntry{tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644}, body}
}

func symlinkEntry(name, target string) tarEntry {
	return tarEntry{header: tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target, Mode: 0o777}}
}

func hardlinkEntry(name, target string) tarEntry {
	return tarEntry{header: tar.Header{Typeflag: tar.TypeLink, Name: name, Linkname: target, Mode: 0o644}}
}

// makeLayer builds a layer out of tar entries, each given the size of its body
func makeLayer(tb testing.TB, entries ...tarEntry) *layer {
	tb.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := e.header
		hdr.Size = int64(len(e.body))
		if err := tw.WriteHeader(&hdr); err != nil {
			tb.Fatalf("WriteHeader %q: %v", hdr.Name, err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			tb.Fatalf("Write %q: %v", hdr.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		tb.Fatalf("Close: %v", err)
	}
	data := buf.Bytes()
	index, err := tarfs.Index(bytes.NewReader(data))
	if err != nil {
		tb.Fatalf("tarfs.Index: %v", err)
	}
	return &layer{index, bytes.NewReader(data)}
}

// makeTar builds a layer from a slice of (name, content) pairs; directories end with "/".
func makeTar(tb testing.TB, entries []struct{ name, body string }) *layer {
	tb.Helper()
	var converted []tarEntry
	for _, e := range entries {
		if len(e.name) > 0 && e.name[len(e.name)-1] == '/' {
			converted = append(converted, dirEntry(e.name))
		} else {
			converted = append(converted, fileEntry(e.name, e.body))
		}
	}
	return makeLayer(tb, converted...)
}

func readFile(t *testing.T, fsys fs.FS, name string) string {
	t.Helper()
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", name, err)
	}
	return string(data)
}

func assertNotExist(t *testing.T, fsys fs.FS, name string) {
	t.Helper()
	if _, err := fsys.Open(name); err == nil {
		t.Errorf("Open(%q): expected error, got nil", name)
	}
}

func listNames(t *testing.T, fsys fs.FS, dir string) []string {
	t.Helper()
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestMergeLayers_basic(t *testing.T) {
	base := makeLayer(t, dirEntry("etc/"), fileEntry("etc/hostname", "base-host"), fileEntry("etc/os-release", "ID=base"))
	top := makeLayer(t, dirEntry("etc/"), fileEntry("etc/hostname", "top-host"), dirEntry("usr/"), dirEntry("usr/bin/"))
	m := mergeLayers(base, top)

	if got := readFile(t, m, "etc/hostname"); got != "top-host" {
		t.Errorf("etc/hostname = %q, want %q", got, "top-host")
	}
	if got := readFile(t, m, "etc/os-release"); got != "ID=base" {
		t.Errorf("etc/os-release = %q, want %q", got, "ID=base")
	}
}

func TestMergeLayers_whiteout(t *testing.T) {
	base := makeLayer(t, dirEntry("etc/"), fileEntry("etc/secret", "hunter2"), fileEntry("etc/keep", "yes"))
	// a whiteout is of what is beneath, wherever in its layer it comes, so "new" stays
	top := makeLayer(t, dirEntry("etc/"), fileEntry("etc/new", "n"), fileEntry("etc/.wh.secret", ""), fileEntry("etc/.wh.new", ""))
	m := mergeLayers(base, top)

	if got, want := listNames(t, m, "etc"), []string{"keep", "new"}; !slices.Equal(got, want) {
		t.Errorf("etc = %q, want %q", got, want)
	}
}

func TestMergeLayers_opaqueWhiteout(t *testing.T) {
	base := makeLayer(t, dirEntry("lib/"), fileEntry("lib/old.so", "old"), fileEntry("lib/shared.so", "shared-base"))
	top := makeLayer(t, dirEntry("lib/"), fileEntry("lib/new.so", "new"), fileEntry("lib/.wh..wh..opq", ""), fileEntry("lib/shared.so", "shared-top"))
	m := mergeLayers(base, top)

	if got, want := listNames(t, m, "lib"), []string{"new.so", "shared.so"}; !slices.Equal(got, want) {
		t.Errorf("lib = %q, want %q", got, want)
	}
	if got := readFile(t, m, "lib/shared.so"); got != "shared-top" {
		t.Errorf("lib/shared.so = %q, want %q", got, "shared-top")
	}
}

// what a layer deletes does not come back when a later one makes something of the same name
func TestMergeLayers_deletedStaysDeleted(t *testing.T) {
	base := makeLayer(t, dirEntry("etc/"), dirEntry("etc/apk/"), fileEntry("etc/apk/old", "secret"))
	again := makeLayer(t, dirEntry("etc/"), dirEntry("etc/apk/"), fileEntry("etc/apk/new", "n"))
	for name, middle := range map[string]*layer{
		"deleted":            makeLayer(t, dirEntry("etc/"), fileEntry("etc/.wh.apk", "")),
		"replaced by a file": makeLayer(t, dirEntry("etc/"), fileEntry("etc/apk", "")),
	} {
		t.Run(name, func(t *testing.T) {
			m := mergeLayers(base, middle, again)
			if got, want := listNames(t, m, "etc/apk"), []string{"new"}; !slices.Equal(got, want) {
				t.Errorf("etc/apk = %q, want %q", got, want)
			}
			assertNotExist(t, m, "etc/apk/old")
		})
	}
}

func TestMergeLayers_missingParents(t *testing.T) {
	m := mergeLayers(makeLayer(t, fileEntry("app/bin/server", "elf")))
	if got := readFile(t, m, "app/bin/server"); got != "elf" {
		t.Errorf("app/bin/server = %q", got)
	}
	info, err := m.Stat("app")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != fs.ModeDir|0o755 {
		t.Errorf("app has mode %v, want a directory with 0755", info.Mode())
	}
}

// unpacking into a directory which is reached through a symlink writes where the symlink leads
func TestMergeLayers_throughSymlink(t *testing.T) {
	base := makeLayer(t, dirEntry("usr/"), dirEntry("usr/lib/"), fileEntry("usr/lib/old.so", "o"), symlinkEntry("lib", "usr/lib"), symlinkEntry("absolute", "/usr"))
	top := makeLayer(t, fileEntry("lib/new.so", "n"), fileEntry("absolute/lib/.wh.old.so", ""), fileEntry("../../escaped", "e"))
	m := mergeLayers(base, top)

	if got, want := listNames(t, m, "usr/lib"), []string{"new.so"}; !slices.Equal(got, want) {
		t.Errorf("usr/lib = %q, want %q", got, want)
	}
	if target, err := m.ReadLink("lib"); err != nil || target != "usr/lib" {
		t.Errorf("lib -> %q (%v), want it still to be a symlink", target, err)
	}
	if got := readFile(t, m, "lib/new.so"); got != "n" {
		t.Errorf("lib/new.so = %q", got)
	}
	// nothing leaves the root
	if got := readFile(t, m, "escaped"); got != "e" {
		t.Errorf("escaped = %q", got)
	}
}

func TestMergeLayers_symlinkLoop(t *testing.T) {
	m := mergeLayers(makeLayer(t, symlinkEntry("a", "b"), symlinkEntry("b", "a")), makeLayer(t, fileEntry("a/file", "x")))
	assertNotExist(t, m, "a")
	assertNotExist(t, m, "a/file")
}

func TestMergeLayers_hardlinks(t *testing.T) {
	base := makeLayer(t, fileEntry("git", "contents"), hardlinkEntry("git-upload-pack", "git"), hardlinkEntry("git-receive-pack", "git"), fileEntry("alone", "x"))
	link := func(m *mergedFS, name string) (uint64, uint32) {
		t.Helper()
		info, err := m.Lstat(name)
		if err != nil {
			t.Fatal(err)
		}
		if name != "alone" && info.Size() != int64(len("contents")) && info.Size() != int64(len("new")) {
			t.Errorf("%s has size %d", name, info.Size())
		}
		return info.(fileInfo).Link()
	}

	m := mergeLayers(base)
	ino, links := link(m, "git")
	if ino < 2 || links != 3 {
		t.Errorf("git has number %d and %d names, want a number of its own and 3", ino, links)
	}
	for _, name := range []string{"git-upload-pack", "git-receive-pack"} {
		if got, n := link(m, name); got != ino || n != 3 {
			t.Errorf("%s has number %d and %d names, want those of git", name, got, n)
		}
		if got := readFile(t, m, name); got != "contents" {
			t.Errorf("%s = %q", name, got)
		}
	}
	if ino, _ := link(m, "alone"); ino != 0 {
		t.Errorf("a file with one name has number %d", ino)
	}

	// replacing or deleting one name leaves the others to each other
	m = mergeLayers(base, makeLayer(t, fileEntry("git", "new"), fileEntry(".wh.git-receive-pack", "")))
	if ino, _ := link(m, "git-upload-pack"); ino != 0 {
		t.Errorf("the one name left has number %d", ino)
	}
	if got := readFile(t, m, "git-upload-pack"); got != "contents" {
		t.Errorf("git-upload-pack = %q", got)
	}
}

func TestMergeLayers_xattrs(t *testing.T) {
	ping := fileEntry("ping", "elf")
	ping.header.Format = tar.FormatPAX
	ping.header.PAXRecords = map[string]string{
		xattrPrefix + "security.capability": "caps",
		// which would have overlayfs treat what is in the image as its own bookkeeping
		xattrPrefix + "trusted.overlay.redirect": "/etc",
	}
	m := mergeLayers(makeLayer(t, ping, fileEntry("plain", "x")))
	if !m.HasXattrs() {
		t.Error("HasXattrs is false")
	}
	got, err := m.Xattrs("ping")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["security.capability"] != "caps" {
		t.Errorf("xattrs of ping = %q", got)
	}
	if mergeLayers(makeLayer(t, fileEntry("plain", "x"))).HasXattrs() {
		t.Error("HasXattrs is true of an image without any")
	}
}

func TestMergedFS(t *testing.T) {
	m := mergeLayers(
		makeLayer(t, dirEntry("etc/"), fileEntry("etc/hostname", "h"), symlinkEntry("etc/link", "hostname"), dirEntry("empty/")),
		makeLayer(t, fileEntry("usr/bin/a", "a"), hardlinkEntry("usr/bin/b", "usr/bin/a"), symlinkEntry("bin", "usr/bin")),
	)
	if err := fstest.TestFS(m, "etc/hostname", "etc/link", "empty", "usr/bin/a", "usr/bin/b", "bin"); err != nil {
		t.Fatal(err)
	}
}
