package main

import (
	"archive/tar"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/values-conflict/containerd-snapshotter-tarfs/internal/go2fuse"

	gofusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// skipUnlessFUSEMounts skips the test unless a trivial FUSE mount actually works in this environment.  It does not require a fusermount binary: DirectMount only needs access to /dev/fuse and CAP_SYS_ADMIN, and the snapshotter's own mounts rely on that.  The probe must use the same mount options as the snapshotter's real mount (see buildMount) so that it skips exactly where View cannot mount -- notably AllowOther, which the fusermount fallback (non-root) refuses unless /etc/fuse.conf sets user_allow_other.
func skipUnlessFUSEMounts(tb testing.TB) {
	tb.Helper()
	probe := mergeLayers(makeTar(tb, []struct{ name, body string }{{"probe", ""}}))
	server, err := go2fuse.Mount(tb.TempDir(), probe, &gofusefs.Options{
		MountOptions: fuse.MountOptions{
			FsName:      "tarfs-probe",
			Name:        "tarfs-probe",
			DirectMount: true,
			AllowOther:  true,
		},
	})
	if err != nil {
		tb.Skipf("FUSE mount unavailable in this environment: %v", err)
	}
	_ = server.Unmount()
}

func TestFUSEMount_singleLayer(t *testing.T) {
	skipUnlessFUSEMounts(t)

	image := mergeLayers(makeTar(t, []struct{ name, body string }{
		{"etc/", ""},
		{"etc/hostname", "fusehost"},
		{"usr/", ""},
		{"usr/bin/", ""},
		{"usr/bin/hello", "#!/bin/sh\necho hello\n"},
	}))

	mnt := t.TempDir()
	// DirectMount uses syscall.Mount directly (no fusermount3 subprocess),
	// which avoids the go-fuse env-stripping issue where it only passes
	// _FUSE_COMMFD=3 to fusermount3 (dropping $USER).
	// Falls back to fusermount3 if syscall.Mount fails.
	server, err := go2fuse.Mount(mnt, image, &gofusefs.Options{
		MountOptions: fuse.MountOptions{
			FsName:      "tarfs-test",
			Name:        "tarfs-test",
			DirectMount: true,
		},
	})
	if err != nil {
		t.Skipf("FUSE mount failed (likely insufficient privileges in this environment): %v", err)
	}
	defer server.Unmount()

	// give the FUSE server a moment to start
	time.Sleep(100 * time.Millisecond)

	// read a file through the FUSE mount
	data, err := os.ReadFile(mnt + "/etc/hostname")
	if err != nil {
		t.Fatalf("ReadFile through FUSE: %v", err)
	}
	if string(data) != "fusehost" {
		t.Errorf("etc/hostname = %q, want %q", data, "fusehost")
	}

	// readdir
	entries, err := os.ReadDir(mnt + "/usr/bin")
	if err != nil {
		t.Fatalf("ReadDir through FUSE: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "hello" {
		t.Errorf("usr/bin entries = %v, want [hello]", entries)
	}

	// stat
	info, err := os.Stat(mnt + "/usr/bin/hello")
	if err != nil {
		t.Fatalf("Stat through FUSE: %v", err)
	}
	if info.Mode()&fs.ModeType != 0 {
		t.Errorf("hello should be a regular file, got mode %v", info.Mode())
	}
}

// TestView_servesLayersViaFUSE drives the real View path (layer stack resolution, FUSE mount, teardown) over a two-layer image and reads each layer's files back through the returned mount.  A View that cannot mount must fail rather than hand back an empty directory, so once FUSE is known to work here any View error is a genuine failure.
func TestView_servesLayersViaFUSE(t *testing.T) {
	skipUnlessFUSEMounts(t)

	ctx := context.Background()
	fx := buildStackFixture(t, 2, true)
	sn, err := NewSnapshotter(ctx, t.TempDir(), fx.sn.cs)
	if err != nil {
		t.Fatalf("NewSnapshotter: %v", err)
	}

	key := "default/2/view"
	mounts, err := sn.View(ctx, key, "default/1/"+fx.topChainID)
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	removed := false
	t.Cleanup(func() {
		if !removed {
			_ = sn.Remove(ctx, key)
		}
	})
	if len(mounts) != 1 {
		t.Fatalf("View: got %d mounts, want 1: %+v", len(mounts), mounts)
	}
	src := mounts[0].Source

	// each layer contributes one file (see buildStackFixture)
	for name, want := range map[string]string{"l0/f": "0\n", "l1/f": "1\n"} {
		got, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Errorf("ReadFile %s: %v", name, err)
			continue
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	if err := sn.Remove(ctx, key); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	removed = true

	// the mount stays for whatever comes next, until the snapshotter is closed or it has been idle for a while
	if _, err := os.Stat(filepath.Join(src, "l0/f")); err != nil {
		t.Errorf("image was unmounted as soon as its View was removed: %v", err)
	}
	if err := sn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("mountpoint %q still present after Close (stat err: %v)", src, err)
	}
}

// TestPrepare_dirFailureReleasesMount covers a Prepare whose FUSE mount succeeds but whose upper/work directory creation then fails: the snapshot is never created, so nothing else would ever give up the mount or remove what was set up.
func TestPrepare_dirFailureReleasesMount(t *testing.T) {
	skipUnlessFUSEMounts(t)

	for _, tc := range []struct {
		name string
		// state subdirectory that is replaced by a regular file so creating anything beneath it fails
		blocked string
		// whether the upper dir is expected to have been created (and so must have been removed again)
		upperCreated bool
	}{
		{"upper", "upper", false},
		{"work", "work", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			fx := buildStackFixture(t, 1, true)
			root := t.TempDir()
			sn, err := NewSnapshotter(ctx, root, fx.sn.cs)
			if err != nil {
				t.Fatalf("NewSnapshotter: %v", err)
			}
			if err := os.Remove(filepath.Join(root, tc.blocked)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, tc.blocked), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			key := "default/2/active"

			if _, err := sn.Prepare(ctx, key, "default/1/"+fx.topChainID); err == nil {
				_ = sn.Remove(ctx, key)
				t.Fatal("Prepare succeeded, want an error")
			}

			sn.mu.Lock()
			_, tracked := sn.mounts[key]
			sn.mu.Unlock()
			if tracked {
				t.Errorf("failed Prepare left %q in sn.mounts", key)
			}
			sn.imageMountsMu.Lock()
			for _, m := range sn.imageMounts {
				if m.users != 0 {
					t.Errorf("failed Prepare left %d user(s) of %q", m.users, m.mountpoint)
				}
			}
			sn.imageMountsMu.Unlock()
			if err := sn.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if mi, err := os.ReadFile("/proc/self/mountinfo"); err != nil {
				t.Errorf("reading mountinfo: %v", err)
			} else if strings.Contains(string(mi), " "+filepath.Join(root, "mounts")+"/") {
				t.Errorf("FUSE filesystem still mounted under %q after Close", root)
			}
			if tc.upperCreated {
				if _, err := os.Stat(filepath.Join(root, "upper", keyPath(key))); !os.IsNotExist(err) {
					t.Errorf("upper dir still present after failed Prepare (stat err: %v)", err)
				}
			}
		})
	}
}

// TestMountFUSE_metadata checks that what a tar says of a file is what is seen of it through the snapshotter's own kind of mount.
func TestMountFUSE_metadata(t *testing.T) {
	skipUnlessFUSEMounts(t)

	owned := fileEntry("owned", "x")
	owned.header.Mode, owned.header.Uid, owned.header.Gid = 0o640, 1000, 2000
	su := fileEntry("su", "x")
	su.header.Mode = 0o4755
	tmp := dirEntry("tmp/")
	tmp.header.Mode = 0o1777
	shadow := fileEntry("shadow", "x")
	shadow.header.Mode = 0
	git := fileEntry("git", "the real contents")
	git.header.Mode = 0o755
	null := tarEntry{header: tar.Header{Typeflag: tar.TypeChar, Name: "null", Mode: 0o666, Devmajor: 1, Devminor: 3}}
	fifo := tarEntry{header: tar.Header{Typeflag: tar.TypeFifo, Name: "fifo", Mode: 0o644}}
	ping := fileEntry("ping", "x")
	ping.header.Format = tar.FormatPAX
	ping.header.PAXRecords = map[string]string{xattrPrefix + "user.test": "value"}

	mnt := t.TempDir()
	server, err := mountFUSE(mnt, mergeLayers(makeLayer(t, owned, su, tmp, shadow, git, hardlinkEntry("git-upload-pack", "git"), null, fifo, ping, symlinkEntry("link", "git"))))
	if err != nil {
		t.Fatalf("mountFUSE: %v", err)
	}
	t.Cleanup(func() { _ = server.Unmount() })

	stat := func(name string) syscall.Stat_t {
		t.Helper()
		var st syscall.Stat_t
		if err := syscall.Lstat(filepath.Join(mnt, name), &st); err != nil {
			t.Fatalf("Lstat %q: %v", name, err)
		}
		return st
	}
	for name, want := range map[string]uint32{
		"owned":  syscall.S_IFREG | 0o640,
		"su":     syscall.S_IFREG | syscall.S_ISUID | 0o755,
		"tmp":    syscall.S_IFDIR | syscall.S_ISVTX | 0o777,
		"shadow": syscall.S_IFREG,
		"null":   syscall.S_IFCHR | 0o666,
		"fifo":   syscall.S_IFIFO | 0o644,
	} {
		if got := stat(name).Mode; got != want {
			t.Errorf("%s has mode %o, want %o", name, got, want)
		}
	}
	if st := stat("owned"); st.Uid != 1000 || st.Gid != 2000 {
		t.Errorf("owned is %d:%d, want 1000:2000", st.Uid, st.Gid)
	}
	if st := stat("null"); st.Rdev != 1<<8|3 {
		t.Errorf("null is device %#x, want 1,3", st.Rdev)
	}
	if st := stat("link"); st.Size != int64(len("git")) {
		t.Errorf("link has size %d", st.Size)
	}

	original, link := stat("git"), stat("git-upload-pack")
	if original.Ino != link.Ino || link.Nlink != 2 {
		t.Errorf("git and git-upload-pack are files %d and %d with %d names, want one file with 2", original.Ino, link.Ino, link.Nlink)
	}
	if data, err := os.ReadFile(filepath.Join(mnt, "git-upload-pack")); err != nil || string(data) != "the real contents" {
		t.Errorf("git-upload-pack holds %q (%v)", data, err)
	}

	value := make([]byte, 64)
	if n, err := syscall.Getxattr(filepath.Join(mnt, "ping"), "user.test", value); err != nil || string(value[:n]) != "value" {
		t.Errorf("user.test of ping = %q (%v)", value[:max(n, 0)], err)
	}
	if n, err := syscall.Listxattr(filepath.Join(mnt, "ping"), value); err != nil || string(value[:n]) != "user.test\x00" {
		t.Errorf("xattrs of ping = %q (%v)", value[:max(n, 0)], err)
	}
}
