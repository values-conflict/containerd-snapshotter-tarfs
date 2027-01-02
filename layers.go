package main

import (
	"archive/tar"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jonjohnsonjr/targz/tarfs"
)

const (
	whiteoutPrefix = ".wh."         // an entry so named deletes the file of the rest of its name from the layers beneath
	opaqueWhiteout = ".wh..wh..opq" // and this one deletes everything which the layers beneath have in its directory
	xattrPrefix    = "SCHILY.xattr."
	maxSymlinks    = 40 // as Linux
)

// layer is one opened image layer: what is in its tar, and where to read the contents from.
type layer struct {
	entries []*tarfs.Entry
	ra      io.ReaderAt // the uncompressed tar
}

// node is a file of a [mergedFS].  All the names of a hardlinked file lead to one node.
type node struct {
	header   *tar.Header
	ra       io.ReaderAt      // the tar of the layer it is from
	offset   int64            // where in that its contents are
	children map[string]*node // nil unless a directory

	ino   uint64 // non-zero when it has more than one name
	links uint32
}

func newDir() *node {
	return &node{header: &tar.Header{Typeflag: tar.TypeDir, Mode: 0o755, ModTime: time.Unix(0, 0)}, children: map[string]*node{}}
}

// mergedFS is the filesystem of an image: its layers applied one on top of another, as unpacking them would, once, so that nothing has to search the layers afterwards.  It implements [fs.ReadDirFS], [fs.StatFS] and [fs.ReadLinkFS], and the [fs.FileInfo] of its files has their [tar.Header] as its Sys.
type mergedFS struct {
	root   *node
	xattrs bool // whether anything has extended attributes
}

// mergeLayers applies layers, the base first.
func mergeLayers(layers ...*layer) *mergedFS {
	m := &mergedFS{root: newDir()}
	for _, l := range layers {
		m.apply(l)
	}
	m.survey()
	return m
}

// cleanName makes the name of a tar entry into a path beneath the root, which is "" itself.
func cleanName(name string) string {
	return strings.TrimPrefix(path.Clean("/"+name), "/")
}

// apply puts l on top of what is there already.
func (m *mergedFS) apply(l *layer) {
	// whiteouts delete what the layers beneath have, so they all come before anything of this layer's
	for _, entry := range l.entries {
		dir, base := path.Split(cleanName(entry.Filename))
		if !strings.HasPrefix(base, whiteoutPrefix) {
			continue
		}
		parent := m.resolve(dir, true, false)
		if parent == nil {
			continue
		}
		if base == opaqueWhiteout {
			clear(parent.children)
		} else {
			delete(parent.children, strings.TrimPrefix(base, whiteoutPrefix))
		}
	}

	for _, entry := range l.entries {
		header := &entry.Header
		name := cleanName(entry.Filename)
		dir, base := path.Split(name)
		switch {
		case name == "":
			if header.Typeflag == tar.TypeDir {
				m.root.header = header
			}
			continue
		case strings.HasPrefix(base, whiteoutPrefix):
			continue
		}

		// (a tar need not have entries for the directories its files are in)
		parent := m.resolve(dir, true, true)
		if parent == nil {
			continue // a loop of symlinks
		}

		switch header.Typeflag {
		case tar.TypeLink:
			if target := m.resolve(cleanName(header.Linkname), false, false); target != nil && target.children == nil {
				parent.children[base] = target
			}
		case tar.TypeDir:
			if old := parent.children[base]; old != nil && old.children != nil {
				old.header = header // it keeps what is in it
				continue
			}
			parent.children[base] = &node{header: header, children: map[string]*node{}}
		default:
			parent.children[base] = &node{header: header, ra: l.ra, offset: entry.Offset}
		}
	}
}

// resolve returns the node at name, following symlinks in all the directories of the way there, and at the end of it too if follow is set, without ever leaving the root.  With create, directories are made wherever there is none, replacing whatever else is in the way.  Otherwise, and for a loop of symlinks, a name which leads nowhere is nil.
func (m *mergedFS) resolve(name string, follow, create bool) *node {
	parts := strings.Split(name, "/")
	stack := []*node{m.root}
	for hops := 0; len(parts) > 0; {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			continue
		}

		dir := stack[len(stack)-1]
		child := dir.children[part]
		if child != nil && child.header.Typeflag == tar.TypeSymlink && (len(parts) > 0 || follow) {
			if hops++; hops > maxSymlinks {
				return nil
			}
			if path.IsAbs(child.header.Linkname) {
				stack = stack[:1]
			}
			parts = append(strings.Split(child.header.Linkname, "/"), parts...)
			continue
		}
		if create && (child == nil || child.children == nil) {
			child = newDir()
			dir.children[part] = child
		}
		if child == nil {
			return nil
		}
		stack = append(stack, child)
	}
	return stack[len(stack)-1]
}

// survey finds the files which have more than one name, to number them and count their names, and whether anything has extended attributes.
func (m *mergedFS) survey() {
	names := map[*node]uint32{}
	var visit func(*node)
	visit = func(n *node) {
		m.xattrs = m.xattrs || len(xattrs(n.header)) > 0
		for _, child := range n.children {
			if child.children != nil {
				visit(child)
				continue
			}
			if names[child]++; names[child] == 1 {
				m.xattrs = m.xattrs || len(xattrs(child.header)) > 0
			}
		}
	}
	visit(m.root)

	ino := uint64(1) // which is the root's own
	for n, links := range names {
		if links > 1 {
			ino++
			n.ino, n.links = ino, links
		}
	}
}

// xattrs returns the extended attributes of a tar entry, other than any which would tell overlayfs what to make of it.
func xattrs(header *tar.Header) map[string]string {
	var found map[string]string
	for key, value := range header.PAXRecords {
		name, ok := strings.CutPrefix(key, xattrPrefix)
		if !ok || strings.HasPrefix(name, "trusted.overlay.") || strings.HasPrefix(name, "user.overlay.") {
			continue
		}
		if found == nil {
			found = map[string]string{}
		}
		found[name] = value
	}
	return found
}

// find is what the methods of [mergedFS] look a path up with.
func (m *mergedFS) find(op, name string, follow bool) (fileInfo, error) {
	if !fs.ValidPath(name) {
		return fileInfo{}, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	n := m.resolve(name, follow, false)
	if n == nil {
		return fileInfo{}, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	return fileInfo{path.Base(name), n}, nil
}

// Open implements [fs.FS].
func (m *mergedFS) Open(name string) (fs.File, error) {
	info, err := m.find("open", name, true)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return &openDir{info: info, entries: info.node.list()}, nil
	}
	return openFile{info, io.NewSectionReader(info.node.ra, info.node.offset, info.Size())}, nil
}

// Stat implements [fs.StatFS].
func (m *mergedFS) Stat(name string) (fs.FileInfo, error) {
	info, err := m.find("stat", name, true)
	if err != nil {
		return nil, err
	}
	return info, nil
}

// Lstat implements [fs.ReadLinkFS].
func (m *mergedFS) Lstat(name string) (fs.FileInfo, error) {
	info, err := m.find("lstat", name, false)
	if err != nil {
		return nil, err
	}
	return info, nil
}

// ReadLink implements [fs.ReadLinkFS].
func (m *mergedFS) ReadLink(name string) (string, error) {
	info, err := m.find("readlink", name, false)
	if err != nil {
		return "", err
	}
	if info.node.header.Typeflag != tar.TypeSymlink {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrInvalid}
	}
	return info.node.header.Linkname, nil
}

// ReadDir implements [fs.ReadDirFS].
func (m *mergedFS) ReadDir(name string) ([]fs.DirEntry, error) {
	info, err := m.find("readdir", name, true)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: syscall.ENOTDIR}
	}
	return info.node.list(), nil
}

// HasXattrs says whether anything has extended attributes at all.
func (m *mergedFS) HasXattrs() bool { return m.xattrs }

// Xattrs returns the extended attributes of name, not following it if it is a symlink.
func (m *mergedFS) Xattrs(name string) (map[string]string, error) {
	info, err := m.find("getxattr", name, false)
	if err != nil {
		return nil, err
	}
	return xattrs(info.node.header), nil
}

// list returns the entries of a directory, sorted by name.
func (n *node) list() []fs.DirEntry {
	entries := make([]fs.DirEntry, 0, len(n.children))
	for _, name := range slices.Sorted(maps.Keys(n.children)) {
		entries = append(entries, fs.FileInfoToDirEntry(fileInfo{name, n.children[name]}))
	}
	return entries
}

// fileInfo is a node under one of its names.
type fileInfo struct {
	name string
	node *node
}

func (i fileInfo) Name() string       { return i.name }
func (i fileInfo) Mode() fs.FileMode  { return i.node.header.FileInfo().Mode() }
func (i fileInfo) ModTime() time.Time { return i.node.header.ModTime }
func (i fileInfo) IsDir() bool        { return i.node.children != nil }
func (i fileInfo) Sys() any           { return i.node.header }

// Size is the length of a symlink's target, as it is of one unpacked, and what the tar says of anything else.
func (i fileInfo) Size() int64 {
	switch i.node.header.Typeflag {
	case tar.TypeSymlink:
		return int64(len(i.node.header.Linkname))
	case tar.TypeDir:
		return 0
	}
	return i.node.header.Size
}

// Link returns the number of a file which has several names, and how many; both are zero for one with a single name.
func (i fileInfo) Link() (uint64, uint32) { return i.node.ino, i.node.links }

type openFile struct {
	info fileInfo
	*io.SectionReader
}

func (f openFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f openFile) Close() error               { return nil }

type openDir struct {
	info    fileInfo
	entries []fs.DirEntry // those not yet read
}

func (d *openDir) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *openDir) Close() error               { return nil }

func (d *openDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.name, Err: syscall.EISDIR}
}

func (d *openDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n > 0 && len(d.entries) == 0 {
		return nil, io.EOF
	}
	if n <= 0 || n > len(d.entries) {
		n = len(d.entries)
	}
	read := d.entries[:n]
	d.entries = d.entries[n:]
	return read, nil
}
