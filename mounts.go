package main

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/values-conflict/containerd-snapshotter-tarfs/internal/go2fuse"

	"github.com/containerd/containerd/v2/pkg/namespaces"

	gofusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// idleMountTimeout is how long an image's mount is kept after the last snapshot using it goes away, so that the next one finds the kernel's caches of its files and directories still warm.
const idleMountTimeout = 5 * time.Minute

// unmounter is what can be done with a mount once it has been made.
type unmounter interface{ Unmount() error }

// chainKey identifies a stack of image layers.  As for a [layerKey], what can be seen of it depends on the namespace.
type chainKey struct {
	namespace string
	chainID   string
}

// imageMount is the FUSE mount of one stack of image layers, shared by every snapshot on top of them, which is safe because what it serves never changes.
type imageMount struct {
	key chainKey

	mu         sync.Mutex // held while mounting
	mountpoint string
	mounted    unmounter // nil until mounted

	// these are guarded by Snapshotter.imageMountsMu
	users int
	idle  *time.Timer // running while there are no users
}

// mountFUSE serves fsys, which must never change, read-only at mountpoint.
func mountFUSE(mountpoint string, fsys fs.FS) (unmounter, error) {
	// fsys never changes, so it is safe to cache FUSE dentries and attrs indefinitely -- the kernel default of 1s causes ESTALE when overlayfs tries to reconstruct expired dentries via d_real() without CAP_EXPORT_SUPPORT, breaking ctr run
	forever := time.Duration(math.MaxInt64)
	server, err := go2fuse.Mount(mountpoint, fsys, &gofusefs.Options{
		EntryTimeout: &forever,
		AttrTimeout:  &forever,
		// serve a mode of 0 as it is, rather than as the 0644 which go-fuse would have in its place
		NullPermissions: true,
		MountOptions: fuse.MountOptions{
			// have the kernel hold everyone to the modes and owners of the files, as it does with an unpacked image
			Options: []string{"default_permissions"},
			// try mount(2) directly and only fall back to fusermount if that fails (we normally run as root, and fusermount3 has been seen refusing mountpoints under our state dir on ubuntu-26.04 runners with "Permission denied")
			DirectMount: true,
			AllowOther:  true,
			FsName:      "tarfs",
			Name:        "tarfs",
			// one read at a time per open file, in order: gsip only carries on from a read that starts exactly where an idle decompressor stopped, so the overlapping reads of kernel readahead have it decompress the same data over and over from earlier checkpoints
			SyncRead: true,
		},
	})
	if err != nil {
		return nil, err
	}
	return server, nil
}

// acquireImageMount returns the mount of the image layers up to topChainID, mounting them if they are not mounted already.  The caller must hand it to [Snapshotter.releaseImageMount] when done with it.
func (s *Snapshotter) acquireImageMount(ctx context.Context, topChainID string) (*imageMount, error) {
	namespace, _ := namespaces.Namespace(ctx)
	key := chainKey{namespace, topChainID}

	s.imageMountsMu.Lock()
	m := s.imageMounts[key]
	if m == nil {
		m = &imageMount{key: key}
		s.imageMounts[key] = m
	}
	m.users++
	if m.idle != nil {
		m.idle.Stop()
		m.idle = nil
	}
	s.imageMountsMu.Unlock()

	// anyone else who wants this one waits here while it is mounted, which can take a while, and others are not held up
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mounted == nil {
		if err := s.mountImage(ctx, m); err != nil {
			s.releaseImageMount(m)
			return nil, err
		}
	}
	return m, nil
}

// mountImage mounts the layers which m is for.
func (s *Snapshotter) mountImage(ctx context.Context, m *imageMount) error {
	layers, err := s.buildLayerStack(ctx, m.key.chainID)
	if err != nil {
		return fmt.Errorf("building layer stack: %w", err)
	}
	merged := mergeLayers(layers...)

	dir := filepath.Join(s.root, "mounts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating %q: %w", dir, err)
	}
	// a new directory each time, so that nothing left over from before can be in the way
	mountpoint, err := os.MkdirTemp(dir, keyPath(m.key.namespace+"/"+m.key.chainID)+"-*")
	if err != nil {
		return fmt.Errorf("creating mountpoint: %w", err)
	}
	mounted, err := s.mountFS(mountpoint, merged)
	if err != nil {
		_ = os.Remove(mountpoint)
		return fmt.Errorf("mounting FUSE filesystem at %q: %w", mountpoint, err)
	}
	m.mountpoint, m.mounted = mountpoint, mounted
	return nil
}

// releaseImageMount gives up one use of m.  Once it has none it stays mounted until it has been idle for a while.
func (s *Snapshotter) releaseImageMount(m *imageMount) {
	// the cached layers outlive their users, but what reading them built up need not
	s.releaseDecompressors()

	s.imageMountsMu.Lock()
	defer s.imageMountsMu.Unlock()
	m.users--
	switch {
	case m.users > 0:
	case m.mounted == nil: // mounting it failed
		delete(s.imageMounts, m.key)
	default:
		m.idle = time.AfterFunc(s.idleTimeout, func() { s.expireImageMount(m) })
	}
}

// expireImageMount unmounts m, unless it has found a user again.
func (s *Snapshotter) expireImageMount(m *imageMount) {
	s.imageMountsMu.Lock()
	defer s.imageMountsMu.Unlock()
	if m.users > 0 || s.imageMounts[m.key] != m {
		return
	}
	if err := s.unmountImage(m); err != nil {
		log.Printf("tarfs: %v (trying again later)", err)
		m.idle = time.AfterFunc(s.idleTimeout, func() { s.expireImageMount(m) })
	}
}

// unmountImage unmounts m and forgets it, or does neither.  The caller holds imageMountsMu.
func (s *Snapshotter) unmountImage(m *imageMount) error {
	if err := m.mounted.Unmount(); err != nil {
		return fmt.Errorf("unmounting %q: %w", m.mountpoint, err)
	}
	_ = os.Remove(m.mountpoint)
	delete(s.imageMounts, m.key)
	return nil
}

// closeImageMounts unmounts every image, idle or not.
func (s *Snapshotter) closeImageMounts() {
	s.imageMountsMu.Lock()
	defer s.imageMountsMu.Unlock()
	for _, m := range s.imageMounts {
		if m.idle != nil {
			m.idle.Stop()
		}
		if m.mounted == nil {
			continue
		}
		if err := s.unmountImage(m); err != nil {
			log.Printf("tarfs: %v", err)
		}
	}
}
