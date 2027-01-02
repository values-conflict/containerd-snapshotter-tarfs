// Package go2fuse provides an adapter from Go's io/fs.FS to a FUSE filesystem
// using the hanwen/go-fuse library. The resulting FUSE filesystem is read-only.
//
// This is a copy of github.com/cpuguy83/go2fuse at v0.0.0-20260702193639-dd8684cea22d (see LICENSE), changed so that the kernel caches directory listings, which requires the io/fs.FS never to change, and so that files are served with ownership, device numbers and hardlinks where their FileInfo tells of them, and with extended attributes through [XattrFS].
package go2fuse

import (
	"archive/tar"
	"context"
	"io"
	iofs "io/fs"
	"maps"
	"path"
	"slices"
	"sync"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

// readLinkFS matches io/fs.ReadLinkFS (added in Go 1.25).
// Defined locally to avoid requiring Go 1.25 as the minimum module version.
type readLinkFS interface {
	iofs.FS
	ReadLink(name string) (string, error)
	Lstat(name string) (iofs.FileInfo, error)
}

// lstat returns FileInfo for name without following symlinks when fsys
// implements readLinkFS. Otherwise it falls back to iofs.Stat.
func lstat(fsys iofs.FS, name string) (iofs.FileInfo, error) {
	if rlfs, ok := fsys.(readLinkFS); ok {
		return rlfs.Lstat(name)
	}
	return iofs.Stat(fsys, name)
}

// readLink returns the destination of the named symbolic link.
func readLink(fsys iofs.FS, name string) (string, error) {
	rlfs, ok := fsys.(readLinkFS)
	if !ok {
		return "", &iofs.PathError{Op: "readlink", Path: name, Err: iofs.ErrInvalid}
	}
	return rlfs.ReadLink(name)
}

// XattrFS is an [iofs.FS] whose files may have extended attributes.
type XattrFS interface {
	iofs.FS
	// HasXattrs reports whether any file has one.  If none does, the kernel is told not to ask, which spares a round trip in much of what it does.
	HasXattrs() bool
	// Xattrs returns those of name, not following it if it is a symlink.
	Xattrs(name string) (map[string]string, error)
}

// linkedFileInfo is a FileInfo which knows of hardlinks: all which give the same non-zero number describe one file, with that many names.
type linkedFileInfo interface {
	iofs.FileInfo
	Link() (ino uint64, nlink uint32)
}

// New creates a FUSE root node that presents the given io/fs.FS as a read-only
// FUSE filesystem. The returned InodeEmbedder can be passed to fs.Mount or
// fs.NewNodeFS.
func New(fsys iofs.FS) fs.InodeEmbedder {
	return &dirNode{
		fsys: fsys,
		path: ".",
	}
}

// Mount is a convenience function that mounts the given io/fs.FS at mountpoint
// and returns the *fuse.Server. Call server.Wait() to block until unmount.
// If opts is nil, sensible defaults are used.
func Mount(mountpoint string, fsys iofs.FS, opts *fs.Options) (*fuse.Server, error) {
	root := New(fsys)
	return fs.Mount(mountpoint, root, opts)
}

// dirNode represents a directory in the adapted filesystem.
type dirNode struct {
	fs.Inode
	fsys iofs.FS
	path string // path within the fs.FS (e.g. "." for root, "subdir/nested")
}

// Compile-time interface checks.
var _ fs.InodeEmbedder = (*dirNode)(nil)
var _ fs.NodeLookuper = (*dirNode)(nil)
var _ fs.NodeGetattrer = (*dirNode)(nil)
var _ fs.NodeOpendirHandler = (*dirNode)(nil)
var _ fs.NodeGetxattrer = (*dirNode)(nil)
var _ fs.NodeListxattrer = (*dirNode)(nil)

func (d *dirNode) childPath(name string) string {
	if d.path == "." {
		return name
	}
	return path.Join(d.path, name)
}

func (d *dirNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	cp := d.childPath(name)

	info, err := lstat(d.fsys, cp)
	if err != nil {
		return nil, toErrno(err)
	}

	node, stable := d.newChild(cp, info)
	fillAttrFromFileInfo(&out.Attr, info)
	child := d.NewInode(ctx, node, stable)
	return child, 0
}

func (d *dirNode) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	info, err := iofs.Stat(d.fsys, d.path)
	if err != nil {
		return toErrno(err)
	}
	fillAttrFromFileInfo(&out.Attr, info)
	return 0
}

// OpendirHandle opens a directory, telling the kernel to keep its listing: once one has been read in full, later reads of it do not come back here.
func (d *dirNode) OpendirHandle(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	return &dirHandle{dir: d}, fuse.FOPEN_CACHE_DIR | fuse.FOPEN_KEEP_CACHE, 0
}

// dirHandle is an open directory.  go-fuse reads a directory through whatever handle opening it returned, and lists nothing if that cannot be read.
type dirHandle struct {
	dir     *dirNode
	entries []fuse.DirEntry // nil until first wanted, which is never if the kernel already has them
	next    int
}

var _ fs.FileReaddirenter = (*dirHandle)(nil)
var _ fs.FileSeekdirer = (*dirHandle)(nil)

func (h *dirHandle) load() syscall.Errno {
	if h.entries != nil {
		return 0
	}
	entries, err := iofs.ReadDir(h.dir.fsys, h.dir.path)
	if err != nil {
		return toErrno(err)
	}
	h.entries = make([]fuse.DirEntry, 0, len(entries))
	for i, e := range entries {
		h.entries = append(h.entries, fuse.DirEntry{
			Name: e.Name(),
			Mode: goModeToFuseType(e.Type()),
			Off:  uint64(i + 1), // where to carry on from after this entry
		})
	}
	return 0
}

func (h *dirHandle) Readdirent(ctx context.Context) (*fuse.DirEntry, syscall.Errno) {
	if errno := h.load(); errno != 0 {
		return nil, errno
	}
	if h.next >= len(h.entries) {
		return nil, 0
	}
	entry := h.entries[h.next]
	h.next++
	return &entry, 0
}

func (h *dirHandle) Seekdir(ctx context.Context, off uint64) syscall.Errno {
	if errno := h.load(); errno != 0 {
		return errno
	}
	h.next = int(min(off, uint64(len(h.entries))))
	return 0
}

func (d *dirNode) newChild(childPath string, info iofs.FileInfo) (fs.InodeEmbedder, fs.StableAttr) {
	// (go-fuse takes the type of a file from here, not from its attributes)
	stable := fs.StableAttr{Mode: goModeToFuseType(info.Mode())}
	if linked, ok := info.(linkedFileInfo); ok {
		// zero leaves go-fuse to give the file a number of its own; otherwise names with the same one are the same file
		stable.Ino, _ = linked.Link()
	}

	switch {
	case info.Mode()&iofs.ModeSymlink != 0:
		return &symlinkNode{
			fsys: d.fsys,
			path: childPath,
		}, stable

	case info.IsDir():
		return &dirNode{
			fsys: d.fsys,
			path: childPath,
		}, stable
	}

	return &fileNode{
		fsys: d.fsys,
		path: childPath,
	}, stable
}

func (d *dirNode) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	return getxattr(d.fsys, d.path, attr, dest)
}

func (d *dirNode) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	return listxattr(d.fsys, d.path, dest)
}

// fileNode represents a regular file in the adapted filesystem.
type fileNode struct {
	fs.Inode
	fsys iofs.FS
	path string
}

// Compile-time interface checks.
var _ fs.InodeEmbedder = (*fileNode)(nil)
var _ fs.NodeGetattrer = (*fileNode)(nil)
var _ fs.NodeOpener = (*fileNode)(nil)
var _ fs.NodeReader = (*fileNode)(nil)
var _ fs.NodeGetxattrer = (*fileNode)(nil)
var _ fs.NodeListxattrer = (*fileNode)(nil)

func (f *fileNode) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	return getxattr(f.fsys, f.path, attr, dest)
}

func (f *fileNode) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	return listxattr(f.fsys, f.path, dest)
}

func (f *fileNode) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	info, err := iofs.Stat(f.fsys, f.path)
	if err != nil {
		return toErrno(err)
	}
	fillAttrFromFileInfo(&out.Attr, info)
	return 0
}

func (f *fileNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	// Reject writes.
	if flags&(syscall.O_WRONLY|syscall.O_RDWR) != 0 {
		return nil, 0, syscall.EROFS
	}

	file, err := f.fsys.Open(f.path)
	if err != nil {
		return nil, 0, toErrno(err)
	}

	return &fileHandle{file: file}, fuse.FOPEN_KEEP_CACHE, 0
}

// Read implements fs.NodeReader to handle reads that arrive without a prior
// Open call, which can happen when the kernel negotiates CAP_NO_OPEN_SUPPORT.
// When a file handle is present (normal Open → Read path) it is used directly;
// otherwise the file is opened inline and Read is called on a temporary handle.
func (f *fileNode) Read(ctx context.Context, fh fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	if fh != nil {
		return fh.(*fileHandle).Read(ctx, dest, off)
	}
	file, err := f.fsys.Open(f.path)
	if err != nil {
		return nil, toErrno(err)
	}
	defer file.Close()
	return (&fileHandle{file: file}).Read(ctx, dest, off)
}

// symlinkNode represents a symbolic link in the adapted filesystem.
type symlinkNode struct {
	fs.Inode
	fsys iofs.FS
	path string
}

// Compile-time interface checks.
var _ fs.InodeEmbedder = (*symlinkNode)(nil)
var _ fs.NodeGetattrer = (*symlinkNode)(nil)
var _ fs.NodeReadlinker = (*symlinkNode)(nil)
var _ fs.NodeGetxattrer = (*symlinkNode)(nil)
var _ fs.NodeListxattrer = (*symlinkNode)(nil)

func (s *symlinkNode) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	return getxattr(s.fsys, s.path, attr, dest)
}

func (s *symlinkNode) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	return listxattr(s.fsys, s.path, dest)
}

func (s *symlinkNode) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	info, err := lstat(s.fsys, s.path)
	if err != nil {
		return toErrno(err)
	}
	fillAttrFromFileInfo(&out.Attr, info)
	return 0
}

func (s *symlinkNode) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	target, err := readLink(s.fsys, s.path)
	if err != nil {
		return nil, toErrno(err)
	}
	return []byte(target), 0
}

// fileHandle wraps an open fs.File for FUSE read operations.
type fileHandle struct {
	mu   sync.Mutex
	file iofs.File
	pos  int64 // current read position for sequential access (no Seeker)
}

// Compile-time interface checks.
var _ fs.FileReader = (*fileHandle)(nil)
var _ fs.FileReleaser = (*fileHandle)(nil)

func (fh *fileHandle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	// Use ReaderAt for correct offset-based reads when available.
	// ReaderAt is defined as safe for concurrent use.
	if ra, ok := fh.file.(io.ReaderAt); ok {
		n, err := ra.ReadAt(dest, off)
		if err != nil && err != io.EOF {
			return nil, toErrno(err)
		}
		return fuse.ReadResultData(dest[:n]), 0
	}

	// Both remaining paths require serialization: the seeker path needs
	// seek+read atomicity, and the sequential path needs pos consistency.
	fh.mu.Lock()
	defer fh.mu.Unlock()

	// Seek to the requested offset and read. This handles arbitrary
	// offsets (including concurrent FUSE async reads) correctly.
	if s, ok := fh.file.(io.Seeker); ok {
		if _, err := s.Seek(off, io.SeekStart); err != nil {
			return nil, toErrno(err)
		}
		n, err := fh.file.Read(dest)
		if err != nil && err != io.EOF {
			return nil, toErrno(err)
		}
		return fuse.ReadResultData(dest[:n]), 0
	}

	// For sequential readers, use plain Read when the requested offset
	// matches the current position. This is the common case — FUSE reads
	// arrive sequentially on a file handle.
	if off != fh.pos {
		return nil, syscall.EIO
	}

	n, err := fh.file.Read(dest)
	fh.pos += int64(n)
	if err != nil && err != io.EOF {
		return nil, toErrno(err)
	}
	return fuse.ReadResultData(dest[:n]), 0
}

func (fh *fileHandle) Release(ctx context.Context) syscall.Errno {
	if err := fh.file.Close(); err != nil {
		return toErrno(err)
	}
	return 0
}

// fillAttrFromFileInfo populates a fuse.Attr from an fs.FileInfo.
func fillAttrFromFileInfo(attr *fuse.Attr, info iofs.FileInfo) {
	attr.Size = uint64(info.Size())
	attr.Mode = goModeToFuseMode(info.Mode())

	// Nlink must be non-zero: a zero value is indistinguishable from a
	// deleted (unlinked) inode and causes runc's dead-inode guard to reject
	// directories when using this filesystem as an overlayfs lower layer.
	if info.IsDir() {
		attr.Nlink = 2 // . and parent
	} else {
		attr.Nlink = 1
		if linked, ok := info.(linkedFileInfo); ok {
			if ino, nlink := linked.Link(); ino != 0 {
				attr.Nlink = nlink
			}
		}
	}

	// ownership and device numbers are not things which a FileInfo says, but a tar header does
	if header, ok := info.Sys().(*tar.Header); ok {
		attr.Uid, attr.Gid = uint32(header.Uid), uint32(header.Gid)
		if header.Typeflag == tar.TypeChar || header.Typeflag == tar.TypeBlock {
			attr.Rdev = uint32(unix.Mkdev(uint32(header.Devmajor), uint32(header.Devminor)))
		}
	}

	mtime := info.ModTime()
	if !mtime.IsZero() {
		sec := uint64(mtime.Unix())
		nsec := uint32(mtime.Nanosecond())
		attr.Mtime = sec
		attr.Mtimensec = nsec
		attr.Atime = sec
		attr.Atimensec = nsec
		attr.Ctime = sec
		attr.Ctimensec = nsec
	}
}

// goModeToFuseMode converts Go's fs.FileMode to a POSIX mode (type + permission bits).
func goModeToFuseMode(m iofs.FileMode) uint32 {
	mode := goModeToFuseType(m) | uint32(m.Perm())
	if m&iofs.ModeSetuid != 0 {
		mode |= syscall.S_ISUID
	}
	if m&iofs.ModeSetgid != 0 {
		mode |= syscall.S_ISGID
	}
	if m&iofs.ModeSticky != 0 {
		mode |= syscall.S_ISVTX
	}
	return mode
}

// goModeToFuseType converts Go's fs.FileMode to the FUSE file type bits only
// (for use in DirEntry.Mode).
func goModeToFuseType(m iofs.FileMode) uint32 {
	switch {
	case m.IsDir():
		return syscall.S_IFDIR
	case m&iofs.ModeSymlink != 0:
		return syscall.S_IFLNK
	case m&iofs.ModeNamedPipe != 0:
		return syscall.S_IFIFO
	case m&iofs.ModeSocket != 0:
		return syscall.S_IFSOCK
	case m&iofs.ModeCharDevice != 0:
		return syscall.S_IFCHR
	case m&iofs.ModeDevice != 0:
		return syscall.S_IFBLK
	default:
		return syscall.S_IFREG
	}
}

// xattrsOf returns the extended attributes of name, or ENOSYS if there are none anywhere in fsys, which the kernel remembers and stops asking.
func xattrsOf(fsys iofs.FS, name string) (map[string]string, syscall.Errno) {
	xfs, ok := fsys.(XattrFS)
	if !ok || !xfs.HasXattrs() {
		return nil, syscall.ENOSYS
	}
	xattrs, err := xfs.Xattrs(name)
	if err != nil {
		return nil, toErrno(err)
	}
	return xattrs, 0
}

// reply copies value into dest, or returns ERANGE with the size needed to hold it.
func reply(dest, value []byte) (uint32, syscall.Errno) {
	if len(dest) < len(value) {
		return uint32(len(value)), syscall.ERANGE
	}
	return uint32(copy(dest, value)), 0
}

func getxattr(fsys iofs.FS, name, attr string, dest []byte) (uint32, syscall.Errno) {
	xattrs, errno := xattrsOf(fsys, name)
	if errno != 0 {
		return 0, errno
	}
	value, ok := xattrs[attr]
	if !ok {
		return 0, syscall.ENODATA
	}
	return reply(dest, []byte(value))
}

func listxattr(fsys iofs.FS, name string, dest []byte) (uint32, syscall.Errno) {
	xattrs, errno := xattrsOf(fsys, name)
	if errno != 0 {
		return 0, errno
	}
	var names []byte
	for _, attr := range slices.Sorted(maps.Keys(xattrs)) {
		names = append(append(names, attr...), 0)
	}
	return reply(dest, names)
}

// toErrno converts a Go error to a syscall.Errno.
func toErrno(err error) syscall.Errno {
	if err == nil {
		return 0
	}
	return fs.ToErrno(err)
}
