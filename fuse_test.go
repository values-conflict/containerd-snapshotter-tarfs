package main

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	go2fuse "github.com/cpuguy83/go2fuse"
	gofusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// checkFUSE skips the test if FUSE mounting is not available in this environment (no fusermount/fusermount3, or insufficient privileges).
func checkFUSE(tb testing.TB) {
	tb.Helper()
	if _, err := exec.LookPath("fusermount3"); err != nil {
		if _, err := exec.LookPath("fusermount"); err != nil {
			tb.Skip("FUSE not available: neither fusermount nor fusermount3 found (install fuse3 package)")
		}
	}
}

// skipUnlessFUSEMounts skips the test unless a trivial FUSE mount actually works in this environment.  Unlike checkFUSE this does not require a fusermount binary: DirectMount only needs access to /dev/fuse and CAP_SYS_ADMIN, and the snapshotter's own mounts rely on that.  The probe must use the same mount options as the snapshotter's real mount (see buildMount) so that it skips exactly where View cannot mount -- notably AllowOther, which the fusermount fallback (non-root) refuses unless /etc/fuse.conf sets user_allow_other.
func skipUnlessFUSEMounts(tb testing.TB) {
	tb.Helper()
	probe := makeTar(tb, []struct{ name, body string }{{"probe", ""}})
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
	checkFUSE(t)

	layer := makeTar(t, []struct{ name, body string }{
		{"etc/", ""},
		{"etc/hostname", "fusehost"},
		{"usr/", ""},
		{"usr/bin/", ""},
		{"usr/bin/hello", "#!/bin/sh\necho hello\n"},
	})

	mnt := t.TempDir()
	// DirectMount uses syscall.Mount directly (no fusermount3 subprocess),
	// which avoids the go-fuse env-stripping issue where it only passes
	// _FUSE_COMMFD=3 to fusermount3 (dropping $USER).
	// Falls back to fusermount3 if syscall.Mount fails.
	server, err := go2fuse.Mount(mnt, layer, &gofusefs.Options{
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
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("mountpoint %q still present after Remove (stat err: %v)", src, err)
	}
}
