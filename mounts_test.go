package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/namespaces"
)

// fakeMounts stands in for FUSE, keeping count of what would be mounted
type fakeMounts struct {
	mu            sync.Mutex
	mounted       map[string]fs.FS // by mountpoint
	total         int
	failMount     bool
	busy          bool          // unmounting fails
	unmountCalled chan struct{} // receives after each attempt to unmount, if there is room
}

type fakeMount struct {
	f          *fakeMounts
	mountpoint string
}

func (f *fakeMounts) mount(mountpoint string, fsys fs.FS) (unmounter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failMount {
		return nil, errors.New("no mounting today")
	}
	f.mounted[mountpoint] = fsys
	f.total++
	return fakeMount{f, mountpoint}, nil
}

func (m fakeMount) Unmount() error {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	defer func() {
		select {
		case m.f.unmountCalled <- struct{}{}:
		default:
		}
	}()
	if m.f.busy {
		return errors.New("busy")
	}
	delete(m.f.mounted, m.mountpoint)
	return nil
}

func (f *fakeMounts) counts() (now, total int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.mounted), f.total
}

// wait waits for an attempt to unmount
func (f *fakeMounts) wait(tb testing.TB) {
	tb.Helper()
	select {
	case <-f.unmountCalled:
	case <-time.After(10 * time.Second):
		tb.Fatal("nothing tried to unmount")
	}
}

// fakeSnapshotter is a Snapshotter over an image of one layer, holding "l0/f", whose mounts are fake.  It returns the parent key for snapshots on top of that image.
func fakeSnapshotter(t *testing.T) (*Snapshotter, *fakeMounts, string) {
	t.Helper()
	fx := buildStackFixture(t, 1, true)
	sn, err := NewSnapshotter(context.Background(), t.TempDir(), fx.sn.cs)
	if err != nil {
		t.Fatalf("NewSnapshotter: %v", err)
	}
	f := &fakeMounts{mounted: map[string]fs.FS{}, unmountCalled: make(chan struct{}, 1)}
	sn.mountFS = f.mount
	sn.idleTimeout = time.Hour
	t.Cleanup(func() { _ = sn.Close() })
	return sn, f, "default/1/" + fx.topChainID
}

// option returns the value of one of an overlay mount's "name=value" options
func option(tb testing.TB, mounts []mount.Mount, name string) string {
	tb.Helper()
	if len(mounts) == 1 {
		for _, o := range mounts[0].Options {
			if value, ok := strings.CutPrefix(o, name+"="); ok {
				return value
			}
		}
	}
	tb.Fatalf("no %q option in %+v", name, mounts)
	return ""
}

// Docker puts an init layer, written to and committed, between an image and each container, and a build commits each step and carries straight on, so the upper dirs have to be stacked on a mount of the image which all of them share.
func TestPrepare_sharesImageMount(t *testing.T) {
	ctx := context.Background()
	sn, f, image := fakeSnapshotter(t)

	var lowers [][]string
	for _, container := range []string{"a", "b"} {
		init, initCommitted := "default/2/"+container+"-init-active", "default/2/"+container+"-init"
		mounts, err := sn.Prepare(ctx, init, image)
		if err != nil {
			t.Fatalf("Prepare init: %v", err)
		}
		initUpper := option(t, mounts, "upperdir")
		if err := sn.Commit(ctx, initCommitted, init); err != nil {
			t.Fatalf("Commit init: %v", err)
		}
		mounts, err = sn.Prepare(ctx, "default/3/"+container, initCommitted)
		if err != nil {
			t.Fatalf("Prepare container: %v", err)
		}
		lower := strings.Split(option(t, mounts, "lowerdir"), ":")
		if len(lower) != 2 || lower[0] != initUpper {
			t.Fatalf("lowerdir = %q, want the init upper dir %q and then the image", lower, initUpper)
		}
		lowers = append(lowers, lower)
	}

	if lowers[0][1] != lowers[1][1] {
		t.Errorf("the two containers got different mounts of the image: %q and %q", lowers[0][1], lowers[1][1])
	}
	if _, total := f.counts(); total != 1 {
		t.Errorf("mounted %d times, want once", total)
	}
	if _, err := fs.Stat(f.mounted[lowers[0][1]], "l0/f"); err != nil {
		t.Errorf("image mount: %v", err)
	}
}

// A build commits each step's snapshot and prepares the next one on top of it, without making layer blobs in between, so every earlier step has to still be there, the latest on top.
func TestPrepare_stacksCommittedUppers(t *testing.T) {
	ctx := context.Background()
	sn, _, parent := fakeSnapshotter(t)

	var uppers []string
	for _, name := range []string{"one", "two"} {
		active := "default/2/" + name + "-active"
		mounts, err := sn.Prepare(ctx, active, parent)
		if err != nil {
			t.Fatalf("Prepare %s: %v", name, err)
		}
		uppers = append(uppers, option(t, mounts, "upperdir"))
		parent = "default/2/" + name
		if err := sn.Commit(ctx, parent, active); err != nil {
			t.Fatalf("Commit %s: %v", name, err)
		}
	}

	mounts, err := sn.Prepare(ctx, "default/3/three", parent)
	if err != nil {
		t.Fatalf("Prepare three: %v", err)
	}
	lower := strings.Split(option(t, mounts, "lowerdir"), ":")
	if len(lower) != 3 || !slices.Equal(lower[:2], []string{uppers[1], uppers[0]}) {
		t.Errorf("lowerdir = %q, want %q, %q, and then the image", lower, uppers[1], uppers[0])
	}

	// a View of the same thing is an overlay with nothing to write to
	mounts, err = sn.View(ctx, "default/3/view", parent)
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	if got := option(t, mounts, "lowerdir"); got != strings.Join(lower, ":") || len(mounts[0].Options) != 1 {
		t.Errorf("View options = %q, want only lowerdir=%s", mounts[0].Options, strings.Join(lower, ":"))
	}
}

func TestImageMount_idle(t *testing.T) {
	ctx := context.Background()
	sn, f, image := fakeSnapshotter(t)
	view := func(key string) string {
		t.Helper()
		mounts, err := sn.View(ctx, key, image)
		if err != nil {
			t.Fatalf("View: %v", err)
		}
		return mounts[0].Source
	}
	remove := func(key string) {
		t.Helper()
		if err := sn.Remove(ctx, key); err != nil {
			t.Fatalf("Remove: %v", err)
		}
	}

	first := view("default/2/one")
	view("default/2/two")
	remove("default/2/one")
	remove("default/2/two")
	if now, _ := f.counts(); now != 1 {
		t.Fatalf("%d mounted while idle, want 1", now)
	}
	if again := view("default/2/three"); again != first {
		t.Errorf("an idle mount was not reused: %q and then %q", first, again)
	}

	// once the last user has been gone for long enough, it goes
	sn.idleTimeout = time.Millisecond
	remove("default/2/three")
	f.wait(t)
	if now, _ := f.counts(); now != 0 {
		t.Errorf("%d mounted after the idle timeout, want 0", now)
	}
	sn.idleTimeout = time.Hour
	view("default/2/four")
	if now, total := f.counts(); now != 1 || total != 2 {
		t.Errorf("after expiring: %d mounted of %d in total, want 1 of 2", now, total)
	}
}

// something else may still hold a mount, which then has to be kept track of and tried again
func TestImageMount_busy(t *testing.T) {
	ctx := context.Background()
	sn, f, image := fakeSnapshotter(t)
	sn.idleTimeout = time.Millisecond
	f.busy = true

	if _, err := sn.View(ctx, "default/2/view", image); err != nil {
		t.Fatalf("View: %v", err)
	}
	if err := sn.Remove(ctx, "default/2/view"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	f.wait(t)
	f.wait(t) // again

	f.mu.Lock()
	f.busy = false
	f.mu.Unlock()
	for range 100 {
		f.wait(t)
		if now, _ := f.counts(); now == 0 {
			return
		}
	}
	t.Error("never unmounted")
}

func TestImageMount_namespaces(t *testing.T) {
	sn, f, image := fakeSnapshotter(t)
	for _, ns := range []string{"default", "other"} {
		if _, err := sn.View(namespaces.WithNamespace(context.Background(), ns), ns+"/2/view", image); err != nil {
			t.Fatalf("View: %v", err)
		}
	}
	if now, _ := f.counts(); now != 2 {
		t.Errorf("%d mounted, want one per namespace", now)
	}
}

func TestImageMount_failure(t *testing.T) {
	ctx := context.Background()
	sn, f, image := fakeSnapshotter(t)

	f.failMount = true
	if _, err := sn.View(ctx, "default/2/view", image); err == nil {
		t.Fatal("View succeeded without a mount")
	}
	if len(sn.imageMounts) != 0 {
		t.Errorf("a mount which failed is still tracked")
	}
	leftovers, err := os.ReadDir(sn.root + "/mounts")
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("a mount which failed left %v behind", leftovers)
	}

	f.failMount = false
	if _, err := sn.View(ctx, "default/2/view", image); err != nil {
		t.Errorf("View after a failure: %v", err)
	}
}
