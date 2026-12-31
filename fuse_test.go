package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/mount"
	go2fuse "github.com/cpuguy83/go2fuse"
	gofusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// skipUnlessFUSEMounts skips the test unless a trivial FUSE mount actually works in this environment.  It does not require a fusermount binary: DirectMount only needs access to /dev/fuse and CAP_SYS_ADMIN, and the snapshotter's own mounts rely on that.  The probe must use the same mount options as the snapshotter's real mount (see buildMount) so that it skips exactly where View cannot mount -- notably AllowOther, which the fusermount fallback (non-root) refuses unless /etc/fuse.conf sets user_allow_other.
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
	skipUnlessFUSEMounts(t)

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

// A build commits each step's snapshot and prepares the next one on top of it, without making layer blobs in between, so every earlier step has to still be there.
func TestPrepare_stacksCommittedUppers(t *testing.T) {
	skipUnlessFUSEMounts(t)

	ctx := context.Background()
	fx := buildStackFixture(t, 1, true)
	sn, err := NewSnapshotter(ctx, t.TempDir(), fx.sn.cs)
	if err != nil {
		t.Fatalf("NewSnapshotter: %v", err)
	}
	t.Cleanup(func() { _ = sn.Close() })

	// option returns the value of one of an overlay mount's "name=value" options
	option := func(mounts []mount.Mount, name string) string {
		for _, o := range mounts[0].Options {
			if value, ok := strings.CutPrefix(o, name+"="); ok {
				return value
			}
		}
		t.Fatalf("no %q option in %+v", name, mounts)
		return ""
	}

	parent := "default/1/" + fx.topChainID
	for _, name := range []string{"one", "two"} {
		active := "default/2/" + name + "-active"
		mounts, err := sn.Prepare(ctx, active, parent)
		if err != nil {
			t.Fatalf("Prepare %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(option(mounts, "upperdir"), name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		parent = "default/2/" + name
		if err := sn.Commit(ctx, parent, active); err != nil {
			t.Fatalf("Commit %s: %v", name, err)
		}
	}

	mounts, err := sn.Prepare(ctx, "default/3/three", parent)
	if err != nil {
		t.Fatalf("Prepare three: %v", err)
	}
	for _, name := range []string{"l0/f", "one", "two"} {
		if _, err := os.Stat(filepath.Join(option(mounts, "lowerdir"), name)); err != nil {
			t.Errorf("third step: %v", err)
		}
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

// TestPrepare_dirFailureUnmounts covers a Prepare whose FUSE mount succeeds but whose upper/work directory creation then fails: the snapshot is never created, so nothing else would ever unmount the FUSE filesystem or remove what was set up.
func TestPrepare_dirFailureUnmounts(t *testing.T) {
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
			mountpoint := filepath.Join(root, "mounts", keyPath(key))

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
			if _, err := os.Stat(mountpoint); !os.IsNotExist(err) {
				t.Errorf("mountpoint %q still present after failed Prepare (stat err: %v)", mountpoint, err)
			}
			if mi, err := os.ReadFile("/proc/self/mountinfo"); err != nil {
				t.Errorf("reading mountinfo: %v", err)
			} else if strings.Contains(string(mi), " "+mountpoint+" ") {
				t.Errorf("FUSE filesystem still mounted at %q after failed Prepare", mountpoint)
			}
			if tc.upperCreated {
				if _, err := os.Stat(filepath.Join(root, "upper", keyPath(key))); !os.IsNotExist(err) {
					t.Errorf("upper dir still present after failed Prepare (stat err: %v)", err)
				}
			}
		})
	}
}
