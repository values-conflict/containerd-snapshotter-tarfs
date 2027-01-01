package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	go2fuse "github.com/cpuguy83/go2fuse"
	gofusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/klauspost/compress/zstd"

	"github.com/jonjohnsonjr/targz/gsip"
	"github.com/jonjohnsonjr/targz/tarfs"
)

const (
	labelNS               = "tianon.xyz/values-conflict/tarfs"
	labelBlobChainID      = labelNS + "/chain-id"                      // label on content-store blobs: chainID of the snapshot that uses this blob
	labelGsipIndex        = "containerd.io/gc.ref.content.gsip-index"  // label on compressed blobs: digest of the pre-built gsip checkpoint index blob; the gc.ref.content prefix anchors the index blob under GC
	labelTarfsIndex       = "containerd.io/gc.ref.content.tarfs-index" // label on layer blobs: digest of the pre-built tarfs entry index blob; with both gsip and tarfs indices present, openBlobAsFS needs zero decompression
	labelUncompressedSize = labelNS + "/uncompressed-size"             // label on compressed blobs: uncompressed byte count, enabling Apply short-circuit on re-pulls without a cached uncompressed blob
)

// Snapshotter implements snapshots.Snapshotter by serving OCI image layers directly from the containerd content store via FUSE, without extraction.
// All persistent state lives in the content store (blob labels).  stateDir holds FUSE mountpoints and overlay upper/work dirs, which are only good until the next reboot; what this process knows about them is lost when it restarts.
// Snapshot kinds and parent chains are tracked in-memory; View/Active snapshots do not survive process restarts.
type Snapshotter struct {
	root string
	cs   content.Store

	mu           sync.Mutex
	mounts       map[string]*activeMount // backend key → live FUSE mount
	kinds        sync.Map                // backend key → snapshots.Kind
	layerChains  sync.Map                // backend key → topChainID (View/Active with parents only)
	parentChains sync.Map                // newChainID → parentChainID (for docker commit/build layers whose manifest isn't labeled)
	upperDirs    sync.Map                // committed snapshot name → []string, its upper dir and those of the committed snapshots beneath it, bottom first, so that Views of it and snapshots on top of it can serve the changes
	layers       sync.Map                // layerKey → *cachedLayer
}

// activeMount tracks a live FUSE server for a single snapshot.
type activeMount struct {
	server      *fuse.Server
	mountpoint  string   // FUSE mount directory; empty when the snapshot has no parent layer chain to mount
	upperDir    string   // non-empty for writable (KindActive) snapshots
	workDir     string   // overlay workdir for writable snapshots
	lowerUppers []string // upper dirs of the committed snapshots beneath this one, bottom first
}

// NewSnapshotter creates a Snapshotter rooted at stateDir using cs for layer blob access.  stateDir will be created if it does not exist, and emptied if it is from before a reboot.
func NewSnapshotter(ctx context.Context, stateDir string, cs content.Store) (*Snapshotter, error) {
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, fmt.Errorf("reading the boot ID: %w", err)
	}
	if err := emptyAfterReboot(stateDir, bootID); err != nil {
		return nil, fmt.Errorf("emptying state dir %q after a reboot: %w", stateDir, err)
	}
	for _, sub := range []string{"mounts", "upper", "work"} {
		if err := os.MkdirAll(filepath.Join(stateDir, sub), 0o700); err != nil {
			return nil, fmt.Errorf("creating state dir %q: %w", filepath.Join(stateDir, sub), err)
		}
	}
	return &Snapshotter{root: stateDir, cs: cs, mounts: map[string]*activeMount{}}, nil
}

// emptyAfterReboot removes what an earlier boot left in stateDir, which nothing can be using, and which would otherwise pile up: the upper dirs hold whatever containers write, so stateDir is on disk rather than on a tmpfs which would have forgotten them by itself.
// Across a mere restart of this process everything stays, since running containers still have their upper dirs mounted.
func emptyAfterReboot(stateDir string, bootID []byte) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	marker := filepath.Join(stateDir, "boot-id")
	last, err := os.ReadFile(marker)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// not a state dir which this has used before, so nothing in it is known to be ours

	case err != nil:
		return err

	case bytes.Equal(last, bootID):
		return nil

	default:
		for _, sub := range []string{"mounts", "upper", "work"} {
			if err := os.RemoveAll(filepath.Join(stateDir, sub)); err != nil {
				return err
			}
		}
	}
	return os.WriteFile(marker, bootID, 0o600)
}

// keyPath converts a snapshot key to a path-safe directory basename.
// Snapshot keys may contain slashes, colons, and other characters unsuitable for paths.
func keyPath(key string) string {
	sum := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%x", sum)
}

// --- snapshots.Snapshotter interface ---

func (s *Snapshotter) Stat(ctx context.Context, key string) (snapshots.Info, error) {
	kind := snapshots.KindCommitted
	if v, ok := s.kinds.Load(key); ok {
		kind = v.(snapshots.Kind)
	}
	return snapshots.Info{Kind: kind}, nil
}

func (s *Snapshotter) Update(ctx context.Context, info snapshots.Info, fieldpaths ...string) (snapshots.Info, error) {
	// containerd's own metadata BoltDB stores all snapshot labels; we have nothing to update
	return s.Stat(ctx, info.Name)
}

func (s *Snapshotter) Usage(ctx context.Context, key string) (snapshots.Usage, error) {
	return snapshots.Usage{}, nil
}

func (s *Snapshotter) Prepare(ctx context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error) {
	return s.createSnapshot(ctx, snapshots.KindActive, key, parent)
}

func (s *Snapshotter) View(ctx context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error) {
	return s.createSnapshot(ctx, snapshots.KindView, key, parent)
}

func (s *Snapshotter) Mounts(ctx context.Context, key string) ([]mount.Mount, error) {
	kind := snapshots.KindView
	if v, ok := s.kinds.Load(key); ok {
		kind = v.(snapshots.Kind)
	}

	s.mu.Lock()
	am := s.mounts[key]
	s.mu.Unlock()

	if am == nil {
		// mount not live -- rebuild if we have the chain info (fails after restart by design)
		topChainID, ok := s.layerChains.Load(key)
		if !ok {
			return nil, fmt.Errorf("snapshot %q not in memory (process restart requires re-mount): %w", key, errdefs.ErrNotFound)
		}
		var err error
		am, err = s.buildMount(ctx, key, kind, topChainID.(string), nil)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.mounts[key] = am
		s.mu.Unlock()
	}

	return s.mountsFor(key, kind, am), nil
}

func (s *Snapshotter) Commit(ctx context.Context, name, key string, opts ...snapshots.Opt) error {
	s.mu.Lock()
	am := s.mounts[key]
	s.mu.Unlock()

	// an upper dir which overlayfs wrote to records deletions its own way, and LayeredFS reads the OCI one; rewrite them before anything else changes, so that a failure leaves the snapshot as it was
	if am != nil && am.upperDir != "" && am.mountpoint != "" {
		if err := ociWhiteouts(am.upperDir); err != nil {
			return fmt.Errorf("committing %q: %w", key, err)
		}
	}

	s.kinds.Store(name, snapshots.KindCommitted)
	s.kinds.Delete(key)
	// propagate layer chain through init layers (Docker commits an init snapshot on top of the image layers; its committed name isn't a valid chainID digest, but its parent IS)
	if chain, ok := s.layerChains.Load(key); ok {
		s.layerChains.Store(name, chain)
		// record newChainID → parentChainID for the blob-level fallback in buildLayerStack
		chainID := name[strings.LastIndex(name, "/")+1:]
		if _, err := digest.Parse(chainID); err == nil && chainID != chain.(string) {
			s.parentChains.Store(chainID, chain.(string))
		}
	}
	s.layerChains.Delete(key)

	s.mu.Lock()
	delete(s.mounts, key)
	s.mu.Unlock()

	if am != nil {
		// preserve the upper dir, and those beneath it, so that Views of this committed snapshot can diff it correctly and further build steps see every earlier one; BuildKit calls Commit before computing the diff blob, then creates a View
		if am.upperDir != "" {
			s.upperDirs.Store(name, append(slices.Clone(am.lowerUppers), am.upperDir))
		}
		s.stopMount(am)
	}

	if chainID := name[strings.LastIndex(name, "/")+1:]; chainID == "" {
		log.Printf("tarfs: Commit %q: could not extract chainID from name", name)
	} else {
		log.Printf("tarfs: Commit %q (chainID %s)", name, chainID)
	}

	return nil
}

func (s *Snapshotter) Remove(ctx context.Context, key string) error {
	s.kinds.Delete(key)
	s.layerChains.Delete(key)
	if v, ok := s.upperDirs.LoadAndDelete(key); ok {
		// only its own: the ones beneath belong to the snapshots beneath, which containerd won't remove while this one exists
		dirs := v.([]string)
		_ = os.RemoveAll(dirs[len(dirs)-1])
	}

	s.mu.Lock()
	am := s.mounts[key]
	delete(s.mounts, key)
	s.mu.Unlock()

	if am != nil {
		s.stopMount(am)
	}

	id := keyPath(key)
	_ = os.RemoveAll(filepath.Join(s.root, "upper", id))
	_ = os.RemoveAll(filepath.Join(s.root, "work", id))

	return nil
}

func (s *Snapshotter) Walk(ctx context.Context, fn snapshots.WalkFunc, filters ...string) error {
	var walkErr error
	s.kinds.Range(func(k, v any) bool {
		if err := fn(ctx, snapshots.Info{Name: k.(string), Kind: v.(snapshots.Kind)}); err != nil {
			walkErr = err
			return false
		}
		return true
	})
	return walkErr
}

func (s *Snapshotter) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, am := range s.mounts {
		s.stopMount(am)
	}
	s.mounts = map[string]*activeMount{}
	return nil
}

// findNewLayerBlob finds the compressed blob for a new layer by walking blobs with containerd.io/uncompressed labels and checking whether sha256(parentChainID + " " + uncompressed_digest) == newChainID.  Used as a fallback for docker commit/build images whose manifest isn't labeled.
func (s *Snapshotter) findNewLayerBlob(ctx context.Context, parentChainID, newChainID string) digest.Digest {
	var result digest.Digest
	_ = s.cs.Walk(ctx, func(info content.Info) error {
		diffIDStr := info.Labels["containerd.io/uncompressed"]
		if diffIDStr == "" {
			return nil
		}
		if digest.Canonical.FromString(parentChainID+" "+diffIDStr).String() == newChainID {
			result = info.Digest
		}
		return nil
	}, `labels."containerd.io/uncompressed"`)
	return result
}

// findBlobByDiffID returns the compressed blob digest for the given diffID.
// For uncompressed blobs (e.g. in tests) the blob lives at the diffID address itself.
// For compressed blobs the digest is found via the containerd.io/uncompressed label.
func (s *Snapshotter) findBlobByDiffID(ctx context.Context, diffIDStr string) digest.Digest {
	diffID, err := digest.Parse(diffIDStr)
	if err != nil {
		return ""
	}
	// fast path: uncompressed blob stored at its own digest
	if _, err := s.cs.Info(ctx, diffID); err == nil {
		return diffID
	}
	// compressed blob labeled with containerd.io/uncompressed=diffID
	var result digest.Digest
	_ = s.cs.Walk(ctx, func(info content.Info) error {
		result = info.Digest
		return nil
	}, `labels."containerd.io/uncompressed"==`+strconv.Quote(diffIDStr))
	return result
}

// --- internal helpers ---

// buildLayerStack walks image manifests to find all layers up to and including topChainID, opens each as an fs.FS, and returns them bottom-first.  It also labels each blob with labelBlobChainID for fast future lookup.
func (s *Snapshotter) buildLayerStack(ctx context.Context, topChainID string) ([]fs.FS, error) {
	type layerBlob struct {
		blobDigest digest.Digest
		chainID    string
	}
	var layers []layerBlob

	// tryManifest attempts to parse info as an OCI manifest and, if it contains topChainID in its layer chain, populates layers with the full ordered set.
	tryManifest := func(info content.Info) error {
		if layers != nil {
			return nil
		}
		manifestData, err := s.readContentBlob(ctx, info.Digest)
		if err != nil {
			return nil
		}
		var manifest struct {
			Config struct {
				Digest digest.Digest `json:"digest"`
			} `json:"config"`
			Layers []struct {
				Digest digest.Digest `json:"digest"`
			} `json:"layers"`
		}
		if err := json.Unmarshal(manifestData, &manifest); err != nil {
			return nil
		}
		if len(manifest.Layers) == 0 {
			return nil
		}

		configData, err := s.readContentBlob(ctx, manifest.Config.Digest)
		if err != nil {
			return nil
		}
		var config struct {
			RootFS struct {
				DiffIDs []digest.Digest `json:"diff_ids"`
			} `json:"rootfs"`
		}
		if err := json.Unmarshal(configData, &config); err != nil {
			return nil
		}
		if len(config.RootFS.DiffIDs) != len(manifest.Layers) {
			return nil
		}

		var chain digest.Digest
		for i, diffID := range config.RootFS.DiffIDs {
			if i == 0 {
				chain = diffID
			} else {
				chain = digest.Canonical.FromString(chain.String() + " " + diffID.String())
			}
			if chain.String() == topChainID {
				var collected []layerBlob
				var c digest.Digest
				for j, d := range config.RootFS.DiffIDs[:i+1] {
					if j == 0 {
						c = d
					} else {
						c = digest.Canonical.FromString(c.String() + " " + d.String())
					}
					collected = append(collected, layerBlob{manifest.Layers[j].Digest, c.String()})
				}
				layers = collected
				return nil
			}
		}
		return nil
	}

	// first pass: only labeled manifests (fast -- covers normal image pulls)
	if err := s.cs.Walk(ctx, tryManifest, `labels."containerd.io/gc.ref.content.config"`); err != nil {
		return nil, fmt.Errorf("searching manifests for chainID %s: %w", topChainID, err)
	}
	// second pass: all blobs (covers docker commit images whose manifest isn't labeled)
	if layers == nil {
		_ = s.cs.Walk(ctx, tryManifest)
	}

	if layers == nil {
		// fast path: single-layer uncompressed blob (tests; chainID == diffID == blob digest)
		if d, err := digest.Parse(topChainID); err == nil {
			if _, csErr := s.cs.Info(ctx, d); csErr == nil {
				layers = []layerBlob{{d, topChainID}}
			}
		}
	}

	if layers == nil {
		// third fallback: reconstruct from parentChains map (populated in Commit for docker commit/build layers).
		// walks containerd.io/uncompressed blobs to find the new layer blob via the chainID formula.
		if parentChainID, ok := s.parentChains.Load(topChainID); ok {
			if parentFSLayers, err2 := s.buildLayerStack(ctx, parentChainID.(string)); err2 == nil {
				if newBlob := s.findNewLayerBlob(ctx, parentChainID.(string), topChainID); newBlob != "" {
					pctx2 := propagateNamespace(context.WithoutCancel(ctx))
					_, _ = s.cs.Update(pctx2, content.Info{
						Digest: newBlob,
						Labels: map[string]string{labelBlobChainID: topChainID},
					}, "labels."+labelBlobChainID)
					if newFS, err3 := s.openBlobAsFS(ctx, newBlob); err3 == nil {
						return append(parentFSLayers, newFS), nil // bottom-first; new layer at end
					}
				}
			}
		}
	}

	if layers == nil {
		return nil, fmt.Errorf("no manifest found for chainID %s: %w", topChainID, errdefs.ErrNotFound)
	}

	// open each layer blob and cache its chainID label for future fast lookup
	pctx := propagateNamespace(context.WithoutCancel(ctx))
	fsLayers := make([]fs.FS, len(layers))
	for i, layer := range layers {
		if _, err := s.cs.Update(pctx, content.Info{
			Digest: layer.blobDigest,
			Labels: map[string]string{labelBlobChainID: layer.chainID},
		}, "labels."+labelBlobChainID); err != nil {
			log.Printf("tarfs: caching blob label for chainID %s: %v (continuing)", layer.chainID, err)
		}
		fsys, err := s.openBlobAsFS(ctx, layer.blobDigest)
		if err != nil {
			return nil, fmt.Errorf("opening layer blob %s: %w", layer.blobDigest, err)
		}
		fsLayers[i] = fsys
	}
	return fsLayers, nil
}

// isExtractionKey reports whether key was created by the containerd unpacker for layer extraction.
//
// The metadata wrapper in containerd transforms the original key to "<namespace>/<seq>/<original_key>" before forwarding to the snapshotter backend, so we check whether the last "/" component starts with the extraction prefix rather than checking the whole key.
func isExtractionKey(key string) bool {
	if i := strings.LastIndex(key, "/"); i >= 0 {
		return strings.HasPrefix(key[i+1:], snapshots.UnpackKeyPrefix)
	}
	return strings.HasPrefix(key, snapshots.UnpackKeyPrefix)
}

// buildMount constructs (or rebuilds) the mount setup for a snapshot.
//
// For extraction-type snapshots we return empty mounts so containerd extracts the layer tar into a throwaway temp dir (to compute and verify the DiffID) without requiring a bind mount syscall.  The blob stays in the content store and is read at FUSE mount time.
//
// For container-serving snapshots (View / non-extraction Prepare) we mount the parent layer chain via FUSE.  If the layer stack cannot be built or the FUSE mount fails, the error is returned and the snapshot is not created -- we never hand back mounts that point at an empty directory, because a container with an empty rootfs fails far from the real cause (runc reporting that the image's entrypoint is "not found in $PATH").
func (s *Snapshotter) buildMount(ctx context.Context, key string, kind snapshots.Kind, topChainID string, lowerUppers []string) (*activeMount, error) {
	am := &activeMount{lowerUppers: lowerUppers}

	extraction := isExtractionKey(key)
	if extraction && kind == snapshots.KindActive {
		// return empty mounts: extraction runs into containerd's throwaway temp dir
		return am, nil
	}

	if (topChainID != "" || len(lowerUppers) > 0) && !extraction {
		var fsLayers []fs.FS
		if topChainID != "" {
			var err error
			fsLayers, err = s.buildLayerStack(propagateNamespace(ctx), topChainID)
			if err != nil {
				return nil, fmt.Errorf("building layer stack for %q (chain %s): %w", key, topChainID, err)
			}
		}

		// what earlier build steps wrote goes on top: their snapshots were committed, possibly before BuildKit computed any diff blob of them
		for _, dir := range lowerUppers {
			fsLayers = append(fsLayers, os.DirFS(dir)) // top layer goes at end (bottom-first)
		}

		// buildLayerStack returns bottom-first; LayeredFS wants top-first
		if len(fsLayers) > 1 {
			for i, j := 0, len(fsLayers)-1; i < j; i, j = i+1, j-1 {
				fsLayers[i], fsLayers[j] = fsLayers[j], fsLayers[i]
			}
		}

		var merged fs.FS
		if len(fsLayers) == 1 && len(lowerUppers) == 0 { // (a lone upper dir still needs LayeredFS to hide its whiteout files)
			merged = fsLayers[0]
		} else {
			merged = &LayeredFS{layers: fsLayers}
		}

		mountpoint := filepath.Join(s.root, "mounts", keyPath(key))
		if err := os.MkdirAll(mountpoint, 0o755); err != nil {
			return nil, fmt.Errorf("creating mountpoint %q: %w", mountpoint, err)
		}

		// the tarfs content is immutable (fixed tar archive), so it is safe to
		// cache FUSE dentries and attrs indefinitely -- the kernel default of 1s
		// causes ESTALE when overlayfs tries to reconstruct expired dentries via
		// d_real() without CAP_EXPORT_SUPPORT, breaking ctr run
		forever := time.Duration(math.MaxInt64)
		server, err := go2fuse.Mount(mountpoint, merged, &gofusefs.Options{
			EntryTimeout: &forever,
			AttrTimeout:  &forever,
			MountOptions: fuse.MountOptions{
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
			_ = os.Remove(mountpoint)
			return nil, fmt.Errorf("mounting FUSE filesystem for %q at %q: %w", key, mountpoint, err)
		}
		am.server = server
		am.mountpoint = mountpoint
	}

	if kind == snapshots.KindActive {
		upperDir := filepath.Join(s.root, "upper", keyPath(key))
		workDir := filepath.Join(s.root, "work", keyPath(key))
		// the snapshot is not created if we fail from here on, so nothing else will ever unmount or clean up after it
		if err := os.MkdirAll(upperDir, 0o755); err != nil {
			s.stopMount(am)
			return nil, fmt.Errorf("creating upper dir: %w", err)
		}
		if err := os.MkdirAll(workDir, 0o711); err != nil {
			s.stopMount(am)
			_ = os.Remove(upperDir)
			return nil, fmt.Errorf("creating work dir: %w", err)
		}
		am.upperDir = upperDir
		am.workDir = workDir
	}

	return am, nil
}

func (s *Snapshotter) createSnapshot(ctx context.Context, kind snapshots.Kind, key, parent string) (_ []mount.Mount, err error) {
	s.kinds.Store(key, kind)

	// extract topChainID from parent backend key ("namespace/seq/chainID")
	topChainID := ""
	if parent != "" {
		candidate := parent[strings.LastIndex(parent, "/")+1:]
		if _, err := digest.Parse(candidate); err == nil {
			topChainID = candidate
		} else if chain, ok := s.layerChains.Load(parent); ok {
			// parent is a non-chainID key (e.g. Docker's init layer whose name ends in "-init"); inherit the image chain that was propagated through Commit
			topChainID = chain.(string)
		}
		if topChainID != "" {
			s.layerChains.Store(key, topChainID)
		}
	}

	// if the parent is a committed snapshot that preserved upper dirs (BuildKit build containers), include them as the top layers so Views used for diff computation, and the steps which follow, see the changes
	var lowerUppers []string
	if v, ok := s.upperDirs.Load(parent); ok {
		lowerUppers = v.([]string)
	}

	am, err := s.buildMount(ctx, key, kind, topChainID, lowerUppers)
	if err != nil {
		s.kinds.Delete(key)
		s.layerChains.Delete(key)
		return nil, err
	}

	s.mu.Lock()
	s.mounts[key] = am
	s.mu.Unlock()

	return s.mountsFor(key, kind, am), nil
}

// mountsFor returns the []mount.Mount instructions for the given snapshot.
func (s *Snapshotter) mountsFor(key string, kind snapshots.Kind, am *activeMount) []mount.Mount {
	// extraction snapshot: return empty (nil) mounts -- this is the signal tardiffs uses to identify tarfs extractions; tardiffs returns codes.Unimplemented for non-empty mounts so the diff service falls through to walking for other snapshotters; without tardiffs in [plugins."io.containerd.service.v1.diff-service"] default, the walking differ runs and extracts into a temporary directory under /var/lib/containerd/tmpmounts/ which it then fails to clean up (see core/mount/temp.go WithTempMount, os.Remove vs os.RemoveAll bug)
	if kind == snapshots.KindActive && am.upperDir == "" && am.mountpoint == "" {
		return nil
	}

	// no FUSE mount (no parents, or FUSE unavailable): use upper dir directly
	if am.mountpoint == "" {
		if kind == snapshots.KindActive {
			return []mount.Mount{{
				Type:    "bind",
				Source:  am.upperDir,
				Options: []string{"rw", "rbind"},
			}}
		}
		// view with no parents: synthetic empty bind mount
		emptyDir := filepath.Join(s.root, "mounts", keyPath(key))
		_ = os.MkdirAll(emptyDir, 0o755)
		return []mount.Mount{{
			Type:    "bind",
			Source:  emptyDir,
			Options: []string{"ro", "rbind"},
		}}
	}

	if kind == snapshots.KindView {
		return []mount.Mount{{
			Type:    "bind",
			Source:  am.mountpoint,
			Options: []string{"ro", "rbind"},
		}}
	}

	// KindActive with parents: overlayfs on top of the FUSE lowerdir (requires kernel ≥ 5.11 for FUSE as overlayfs lowerdir)
	return []mount.Mount{{
		Type:   "overlay",
		Source: "overlay",
		Options: []string{
			fmt.Sprintf("lowerdir=%s", am.mountpoint),
			fmt.Sprintf("upperdir=%s", am.upperDir),
			fmt.Sprintf("workdir=%s", am.workDir),
		},
	}}
}

// openLayerByDiffID finds the blob in the content store for diffID and returns it as an fs.FS.
// Used directly by tests.
func (s *Snapshotter) openLayerByDiffID(ctx context.Context, diffID digest.Digest) (fs.FS, error) {
	blobDigest := s.findBlobByDiffID(ctx, diffID.String())
	if blobDigest == "" {
		return nil, fmt.Errorf("no content blob found for diffID %s: %w", diffID, errdefs.ErrNotFound)
	}
	return s.openBlobAsFS(ctx, blobDigest)
}

// readContentBlob reads the full content of a blob from the content store.
func (s *Snapshotter) readContentBlob(ctx context.Context, d digest.Digest) ([]byte, error) {
	ra, err := s.cs.ReaderAt(ctx, ocispec.Descriptor{Digest: d})
	if err != nil {
		return nil, err
	}
	defer ra.Close()
	return io.ReadAll(io.NewSectionReader(ra, 0, ra.Size()))
}

// openBlobAsFS opens the blob at blobDigest from the content store and returns it as an fs.FS backed by tarfs.  When both a gsip checkpoint index (labelGsipIndex) and a tarfs entry index (labelTarfsIndex) are present, the function returns without any decompression; FUSE reads then decompress on demand from the nearest checkpoint.  What is opened from saved indices is cached for later calls.
func (s *Snapshotter) openBlobAsFS(ctx context.Context, blobDigest digest.Digest) (fs.FS, error) {
	// blob data is immutable (content-addressed); detach from the snapshot RPC context so the ReaderAt outlives it, while preserving gRPC metadata (namespace etc.)
	pctx := propagateNamespace(context.WithoutCancel(ctx))
	namespace, _ := namespaces.Namespace(pctx)
	key := layerKey{namespace, blobDigest}
	if fsys := s.cachedBlobFS(pctx, key); fsys != nil {
		return fsys, nil
	}

	ra, size, err := s.openBlob(pctx, ocispec.Descriptor{Digest: blobDigest})
	if err != nil {
		return nil, fmt.Errorf("opening blob %s: %w", blobDigest, err)
	}

	// detect compression by magic bytes
	header := make([]byte, 4)
	if _, err := ra.ReadAt(header, 0); err != nil {
		ra.Close()
		return nil, fmt.Errorf("reading blob header for %s: %w", blobDigest, err)
	}

	var tarRA interface {
		ReadAt([]byte, int64) (int, error)
	}
	tarSize := size

	// gsipReader is set during a fresh gzip scan; drained and encoded after tarfs.New
	var gsipReader *gsip.Reader
	// saveTarfsIndex is true when tarfs.New ran against a content-store-backed reader; false for the in-memory bytes.Buffer zstd fallback (offsets are not meaningful outside that buffer)
	saveTarfsIndex := true

	switch {
	case header[0] == 0x1f && header[1] == 0x8b:
		// gzip-compressed blob (application/vnd.oci.image.layer.v1.tar+gzip)
		blobInfo, _ := s.cs.Info(pctx, blobDigest)
		gsipStr := blobInfo.Labels[labelGsipIndex]
		tarfsStr := blobInfo.Labels[labelTarfsIndex]

		if gsipStr != "" && tarfsStr != "" {
			// full fast path: both indices present -- reconstruct fs.FS with zero decompression
			if gsipRA := s.loadContentBlob(pctx, gsipStr); gsipRA != nil {
				if tarfsRA := s.loadContentBlob(pctx, tarfsStr); tarfsRA != nil {
					gz, decErr := newGzipBlob(ra, size, io.NewSectionReader(gsipRA, 0, gsipRA.Size()))
					gsipRA.Close()
					if decErr == nil {
						fsys, tDecErr := tarfs.Decode(gz, io.NewSectionReader(tarfsRA, 0, tarfsRA.Size()))
						tarfsRA.Close()
						if tDecErr == nil {
							return s.cacheLayer(key, &cachedLayer{fsys: fsys, gzip: gz}), nil
						}
						log.Printf("tarfs: tarfs decode for %s failed, rebuilding: %v", blobDigest, tDecErr)
					} else {
						tarfsRA.Close()
						log.Printf("tarfs: gsip decode for %s failed, rebuilding: %v", blobDigest, decErr)
					}
				} else {
					gsipRA.Close()
				}
			}
		} else if gsipStr != "" {
			// partial fast path: gsip index present, tarfs index absent -- skip gsip scan, save tarfs index after tarfs.New
			if gsipRA := s.loadContentBlob(pctx, gsipStr); gsipRA != nil {
				zr, decErr := gsip.Decode(ra, size, io.NewSectionReader(gsipRA, 0, gsipRA.Size()))
				gsipRA.Close()
				if decErr == nil {
					tarRA = zr
					tarSize = 1<<63 - 1 // uncompressed size unknown
					break
				}
				log.Printf("tarfs: gsip decode for %s failed, rebuilding: %v", blobDigest, decErr)
			}
		}
		// fresh scan: build gsip checkpoints and tarfs index in one pass
		zr, gsipErr := gsip.NewReader(ra, size)
		if gsipErr != nil {
			ra.Close()
			return nil, fmt.Errorf("creating gsip reader for %s: %w", blobDigest, gsipErr)
		}
		gsipReader = zr
		tarRA = zr
		tarSize = 1<<63 - 1 // uncompressed size unknown

	case header[0] == 0x28 && header[1] == 0xB5 && header[2] == 0x2F && header[3] == 0xFD:
		// zstd-compressed blob (application/vnd.oci.image.layer.v1.tar+zstd, produced by BuildKit); cache the full uncompressed content in the content store so the result is file-backed, falling back to bytes.Buffer only if the content store path fails
		zr, zstdErr := zstd.NewReader(io.NewSectionReader(ra, 0, size))
		if zstdErr != nil {
			ra.Close()
			return nil, fmt.Errorf("creating zstd reader for %s: %w", blobDigest, zstdErr)
		}
		ucRA, ucSize, cacheErr := s.ingestDecompressedBlob(ctx, blobDigest, zr)
		zr.Close()
		if cacheErr == nil {
			ra.Close()
			// tarfs fast path: skip tarfs.New if entry index is already saved
			if tarfsStr := func() string {
				info, _ := s.cs.Info(pctx, blobDigest)
				return info.Labels[labelTarfsIndex]
			}(); tarfsStr != "" {
				if tarfsRA := s.loadContentBlob(pctx, tarfsStr); tarfsRA != nil {
					fsys, decErr := tarfs.Decode(ucRA, io.NewSectionReader(tarfsRA, 0, tarfsRA.Size()))
					tarfsRA.Close()
					if decErr == nil {
						return s.cacheLayer(key, &cachedLayer{fsys: fsys}), nil
					}
					log.Printf("tarfs: tarfs decode for %s failed, rebuilding: %v", blobDigest, decErr)
				}
			}
			tarRA = ucRA
			tarSize = ucSize
		} else {
			log.Printf("tarfs: zstd %s: content-store cache failed (%v); falling back to bytes.Buffer", blobDigest, cacheErr)
			zr2, zstdErr2 := zstd.NewReader(io.NewSectionReader(ra, 0, size))
			if zstdErr2 != nil {
				ra.Close()
				return nil, fmt.Errorf("creating zstd reader for %s: %w", blobDigest, zstdErr2)
			}
			var buf bytes.Buffer
			if _, zstdErr2 = io.Copy(&buf, zr2); zstdErr2 != nil {
				ra.Close()
				return nil, fmt.Errorf("decompressing zstd blob for %s: %w", blobDigest, zstdErr2)
			}
			zr2.Close()
			data := buf.Bytes()
			tarRA = bytes.NewReader(data)
			tarSize = int64(len(data))
			saveTarfsIndex = false // in-memory buffer; entry offsets are not meaningful outside this call
		}

	default:
		// uncompressed tar: check for tarfs fast path
		if tarfsStr := func() string {
			info, _ := s.cs.Info(pctx, blobDigest)
			return info.Labels[labelTarfsIndex]
		}(); tarfsStr != "" {
			if tarfsRA := s.loadContentBlob(pctx, tarfsStr); tarfsRA != nil {
				fsys, decErr := tarfs.Decode(ra, io.NewSectionReader(tarfsRA, 0, tarfsRA.Size()))
				tarfsRA.Close()
				if decErr == nil {
					return s.cacheLayer(key, &cachedLayer{fsys: fsys}), nil
				}
				log.Printf("tarfs: tarfs decode for %s failed, rebuilding: %v", blobDigest, decErr)
			}
		}
		tarRA = ra
	}

	fsys, err := tarfs.New(tarRA, tarSize)

	// always drain the gsip goroutine before returning, regardless of tarfs.New success, to avoid a goroutine leak
	if gsipReader != nil {
		gsipReader.Wait()
		if err == nil {
			var indexBuf bytes.Buffer
			if encErr := gsipReader.Encode(&indexBuf); encErr == nil {
				ingestGsipIndex(pctx, s.cs, blobDigest, &indexBuf)
			} else {
				log.Printf("tarfs: gsip encode for %s: %v (skipping index save)", blobDigest, encErr)
			}
		}
	}

	// save tarfs entry index so future openBlobAsFS calls can skip tarfs.New entirely
	if saveTarfsIndex && err == nil {
		var tarfsBuf bytes.Buffer
		if encErr := fsys.Encode(&tarfsBuf); encErr == nil {
			ingestTarfsIndex(pctx, s.cs, blobDigest, &tarfsBuf)
		} else {
			log.Printf("tarfs: tarfs encode for %s: %v (skipping index save)", blobDigest, encErr)
		}
	}

	if err != nil {
		ra.Close()
		return nil, fmt.Errorf("building tarfs for %s: %w", blobDigest, err)
	}
	return fsys, nil
}

// ingestDecompressedBlob streams decompressed content directly into the content store; if containerd.io/uncompressed is already set on compressedDigest, its algorithm is passed to the writer via WithDescriptor so cw.Digest() uses the right algorithm and we commit at the correct address without a re-hash; sets containerd.io/gc.ref.content.uncompressed to anchor the cached blob under GC, and containerd.io/uncompressed if not already set
func (s *Snapshotter) ingestDecompressedBlob(ctx context.Context, compressedDigest digest.Digest, decompressed io.Reader) (content.ReaderAt, int64, error) {
	pctx := propagateNamespace(context.WithoutCancel(ctx))

	// read the compressed blob's labels once; used for fast path and writer algorithm selection
	info, _ := s.cs.Info(pctx, compressedDigest)

	// fast path: gc.ref.content.uncompressed is our own cache marker; also check containerd.io/uncompressed which may reference a blob at a different algorithm address
	for _, labelKey := range []string{"containerd.io/gc.ref.content.uncompressed", "containerd.io/uncompressed"} {
		if dgstStr := info.Labels[labelKey]; dgstStr != "" {
			if dgst, parseErr := digest.Parse(dgstStr); parseErr == nil {
				if ucInfo, cacheErr := s.cs.Info(pctx, dgst); cacheErr == nil {
					if ra, raErr := s.cs.ReaderAt(pctx, ocispec.Descriptor{Digest: dgst, Size: ucInfo.Size}); raErr == nil {
						return ra, ucInfo.Size, nil
					}
				}
			}
		}
	}

	// if we know the expected diffID, pass it to the writer so it hashes with the right algorithm;
	// cw.Digest() then returns the correct digest and we avoid a re-hash on Commit
	writerOpts := []content.WriterOpt{content.WithRef("decompress-" + compressedDigest.String())}
	knownDiffIDStr := info.Labels["containerd.io/uncompressed"]
	if knownDiffIDStr != "" {
		if d, parseErr := digest.Parse(knownDiffIDStr); parseErr == nil {
			writerOpts = append(writerOpts, content.WithDescriptor(ocispec.Descriptor{Digest: d}))
		}
	}

	cw, err := s.cs.Writer(pctx, writerOpts...)
	if err != nil {
		return nil, 0, fmt.Errorf("opening content writer: %w", err)
	}
	defer cw.Close()

	// truncate any partial data from an interrupted previous attempt
	if status, statusErr := cw.Status(); statusErr == nil && status.Offset > 0 {
		if truncErr := cw.Truncate(0); truncErr != nil {
			return nil, 0, fmt.Errorf("resetting partial write for %s: %w", compressedDigest, truncErr)
		}
	}

	n, err := io.Copy(cw, decompressed)
	if err != nil {
		return nil, 0, fmt.Errorf("streaming decompressed content for %s: %w", compressedDigest, err)
	}

	cachedDgst := cw.Digest()
	if err := cw.Commit(pctx, n, cachedDgst); err != nil && !errdefs.IsAlreadyExists(err) {
		return nil, 0, fmt.Errorf("committing decompressed blob %s: %w", cachedDgst, err)
	}

	// always set gc.ref to anchor the cached blob under GC; only set containerd.io/uncompressed if
	// it was not already present (to avoid clobbering an existing diffID of a different algorithm)
	newLabels := map[string]string{"containerd.io/gc.ref.content.uncompressed": cachedDgst.String()}
	fieldpaths := []string{"labels.containerd.io/gc.ref.content.uncompressed"}
	if knownDiffIDStr == "" {
		newLabels["containerd.io/uncompressed"] = cachedDgst.String()
		fieldpaths = append(fieldpaths, "labels.containerd.io/uncompressed")
	}
	if _, updateErr := s.cs.Update(pctx, content.Info{
		Digest: compressedDigest,
		Labels: newLabels,
	}, fieldpaths...); updateErr != nil {
		log.Printf("tarfs: labeling %s: %v (continuing)", compressedDigest, updateErr)
	}

	ra, err := s.cs.ReaderAt(pctx, ocispec.Descriptor{Digest: cachedDgst, Size: n})
	if err != nil {
		return nil, 0, fmt.Errorf("opening freshly ingested decompressed blob %s: %w", cachedDgst, err)
	}
	return ra, n, nil
}

// ingestGsipIndex saves the pre-built gsip checkpoint index for compressedDigest into the content store and labels the source blob with labelGsipIndex for fast lookup on future openBlobAsFS calls.  The index blob is anchored under GC via the gc.ref.content prefix on the label key.  Errors are logged and do not fail the caller -- a missing index is always correctable by a fresh scan.
func ingestGsipIndex(ctx context.Context, cs content.Store, compressedDigest digest.Digest, indexData *bytes.Buffer) {
	// fast-exit if the label is already set (e.g. index built by a concurrent Apply or a previous process)
	if info, infoErr := cs.Info(ctx, compressedDigest); infoErr == nil && info.Labels[labelGsipIndex] != "" {
		return
	}

	cw, err := cs.Writer(ctx, content.WithRef("gsip-index-"+compressedDigest.String()))
	if err != nil {
		log.Printf("tarfs: gsip index for %s: open writer: %v (skipping)", compressedDigest, err)
		return
	}
	defer cw.Close()

	if status, statusErr := cw.Status(); statusErr == nil && status.Offset > 0 {
		if truncErr := cw.Truncate(0); truncErr != nil {
			log.Printf("tarfs: gsip index for %s: truncate: %v (skipping)", compressedDigest, truncErr)
			return
		}
	}

	n, copyErr := io.Copy(cw, indexData)
	if copyErr != nil {
		log.Printf("tarfs: gsip index for %s: write: %v (skipping)", compressedDigest, copyErr)
		return
	}

	indexDigest := cw.Digest()
	if commitErr := cw.Commit(ctx, n, indexDigest); commitErr != nil && !errdefs.IsAlreadyExists(commitErr) {
		log.Printf("tarfs: gsip index for %s: commit: %v (skipping)", compressedDigest, commitErr)
		return
	}

	if _, updateErr := cs.Update(ctx, content.Info{
		Digest: compressedDigest,
		Labels: map[string]string{labelGsipIndex: indexDigest.String()},
	}, "labels."+labelGsipIndex); updateErr != nil {
		log.Printf("tarfs: gsip index for %s: label: %v (continuing)", compressedDigest, updateErr)
	}
}

// ingestTarfsIndex saves the pre-built tarfs entry index for blobDigest into the content store and labels the source blob with labelTarfsIndex.  Combined with a pre-built gsip index, this allows openBlobAsFS to reconstruct the fs.FS without any decompression.  Errors are logged and do not fail the caller.
func ingestTarfsIndex(ctx context.Context, cs content.Store, blobDigest digest.Digest, indexData *bytes.Buffer) {
	if info, infoErr := cs.Info(ctx, blobDigest); infoErr == nil && info.Labels[labelTarfsIndex] != "" {
		return
	}

	cw, err := cs.Writer(ctx, content.WithRef("tarfs-index-"+blobDigest.String()))
	if err != nil {
		log.Printf("tarfs: tarfs index for %s: open writer: %v (skipping)", blobDigest, err)
		return
	}
	defer cw.Close()

	if status, statusErr := cw.Status(); statusErr == nil && status.Offset > 0 {
		if truncErr := cw.Truncate(0); truncErr != nil {
			log.Printf("tarfs: tarfs index for %s: truncate: %v (skipping)", blobDigest, truncErr)
			return
		}
	}

	n, copyErr := io.Copy(cw, indexData)
	if copyErr != nil {
		log.Printf("tarfs: tarfs index for %s: write: %v (skipping)", blobDigest, copyErr)
		return
	}

	indexDigest := cw.Digest()
	if commitErr := cw.Commit(ctx, n, indexDigest); commitErr != nil && !errdefs.IsAlreadyExists(commitErr) {
		log.Printf("tarfs: tarfs index for %s: commit: %v (skipping)", blobDigest, commitErr)
		return
	}

	if _, updateErr := cs.Update(ctx, content.Info{
		Digest: blobDigest,
		Labels: map[string]string{labelTarfsIndex: indexDigest.String()},
	}, "labels."+labelTarfsIndex); updateErr != nil {
		log.Printf("tarfs: tarfs index for %s: label: %v (continuing)", blobDigest, updateErr)
	}
}

// loadContentBlob resolves dgstStr as a content-store digest, opens the blob, and returns its ReaderAt.  Returns nil on any error; callers check for nil and fall back gracefully.
func (s *Snapshotter) loadContentBlob(ctx context.Context, dgstStr string) content.ReaderAt {
	dgst, err := digest.Parse(dgstStr)
	if err != nil {
		return nil
	}
	info, err := s.cs.Info(ctx, dgst)
	if err != nil {
		return nil
	}
	ra, err := s.cs.ReaderAt(ctx, ocispec.Descriptor{Digest: dgst, Size: info.Size})
	if err != nil {
		return nil
	}
	return ra
}

// openBlob returns a ReaderAt and size for the blob described by desc.
func (s *Snapshotter) openBlob(ctx context.Context, desc ocispec.Descriptor) (content.ReaderAt, int64, error) {
	ra, err := s.cs.ReaderAt(ctx, desc)
	if err != nil {
		return nil, 0, err
	}
	return ra, ra.Size(), nil
}

// propagateNamespace extracts the containerd namespace from an incoming gRPC context and re-stamps it as an outgoing gRPC header so that downstream calls to the content-store proxy include the namespace correctly.
func propagateNamespace(ctx context.Context) context.Context {
	if ns, ok := namespaces.Namespace(ctx); ok {
		return namespaces.WithNamespace(ctx, ns)
	}
	return namespaces.WithNamespace(ctx, "default")
}

// stopMount unmounts the FUSE server and removes its mount directory.
func (s *Snapshotter) stopMount(am *activeMount) {
	if am.server != nil {
		am.server.Unmount()
		_ = os.RemoveAll(am.mountpoint)
		// the cached layers outlive their mounts, but what reading them built up need not
		s.releaseDecompressors()
	}
}
