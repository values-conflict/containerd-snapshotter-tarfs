# containerd-snapshotter-tarfs

A FUSE-based snapshotter for containerd that mounts container image layers directly from the content store as live tar filesystems -- no extraction step, no duplicate disk usage.

## Style

This is a Tianon-maintained repository -- [tianonfmt style guides](https://github.com/values-conflict/tianonfmt/tree/cc3b1f1b172d6e35c773a19ab8b12733105730a8/docs) apply as authoritative for all file types.  Prose mode is **Cute/Lenient** (not Strict): the curated set of Unicode characters documented in [prose.md](https://github.com/values-conflict/tianonfmt/blob/cc3b1f1b172d6e35c773a19ab8b12733105730a8/docs/prose.md) is acceptable to leave in place.

## Why?

The standard containerd snapshotters (overlay, native) extract each layer's tar into a separate directory tree.  For large images or read-heavy workloads this wastes both disk space and startup time.  The goal here is to skip extraction entirely and serve the filesystem directly from the compressed blobs already sitting in the content store.

## Goals

- Mount OCI image layers directly from the containerd content store without extracting them to disk
- Support arbitrary layer depth (the full parent-chain of any image)
- Implement the whiteout semantics (`.wh.<name>` and `.wh..wh..opq`) required by the OCI layer spec so upper layers correctly shadow lower ones
- Register as a proxy snapshotter so containerd can delegate to it over a Unix socket
- Keep the implementation self-contained: one binary, one Unix socket, no kernel modules
- Support containerd proxy snapshotter clients from v1.7.x through current (v2.x) — the gRPC proxy protocol is stable across versions

## Architecture

**Package layout:** all Go source lives at the module root (`package main`), giving us a single binary.

**Core pipeline:** for each snapshot view/mount request, we:
1. Extract the topChainID from the parent snapshot's backend key (last `"/"` component)
2. Call `buildLayerStack(topChainID)` to find all layer blobs from base to topChainID
3. Open each blob: gzip via `gsip.NewReader` (or zero-decompression `gsip.Decode` from a persisted checkpoint index), zstd via `klauspost/compress/zstd`, uncompressed tarballs directly
4. List the tar entries of each with their offsets (`tarfs.Index`, or the index saved from an earlier time)
5. Apply the layers one on top of another, base first, into one in-memory tree (`mergeLayers` in `layers.go`), as unpacking them would: whiteouts delete, symlinked directories are written through, missing parents are made, and hardlinks share a node
6. Mount that tree as a FUSE filesystem, one per stack of image layers and shared by every snapshot on top of it (`mounts.go`), via `internal/go2fuse` (which adapts `io/fs.FS` to hanwen/go-fuse), with go-fuse's `DirectMount` so it calls `mount(2)` itself and only falls back to the setuid `fusermount` helper if that fails
7. Return the FUSE mount point as a bind mount (View) or as the lowerdir of an overlayfs mount (Active/writable), with the upper dirs of any committed snapshots stacked above it as further lowerdirs

**Snapshot kinds:**
- `Prepare` (writable active) -- mounts the image layers or shares the mount of them, creates `upper/` and `work/` dirs, returns `type: overlay` with FUSE as the bottom lowerdir.  Extraction snapshots return empty mounts so containerd can extract into a throwaway temp dir.
- `View` (read-only active) -- mounts the image layers or shares the mount of them, and returns a `ro` bind mount, or a read-only overlay when there are upper dirs to stack.
- A mount nothing uses is kept for `idleMountTimeout` before it is unmounted, so that the next container finds the kernel caches warm.
- Files are served with what their tar headers say (`internal/go2fuse`): ownership, every mode bit, device numbers, hardlinks and extended attributes.  The CI step "same files as overlayfs" holds an image to what unpacking it gives.
- `Commit` -- records kind and parent chain in memory; propagates chain info for Docker init-layer continuity.

**`tardiffs` proxy differ:** handles `Apply` calls from containerd's `diff-service` (the `docker pull` path).  Zero-mount calls are tarfs extractions -- `tardiffs` decompresses the layer blob in memory (gzip: streaming hash via `gsip.NewReader`; zstd: via `klauspost/compress/zstd`; uncompressed: direct hash) to compute the diffID, saves `containerd.io/uncompressed` and `tianon.xyz/values-conflict/tarfs/uncompressed-size` labels (gzip blobs), and persists the tarfs entry index, built on the same pass, plus the gsip checkpoint index for gzip blobs.  Re-pulls short-circuit: if both labels are already present, `Apply` returns immediately.  Non-zero-mount calls return `codes.Unimplemented`, signaling the diff service to fall through to the walking differ for non-tarfs snapshotters.

**Layer→blob mapping** (`buildLayerStack`): walks content-store blobs labeled `containerd.io/gc.ref.content.config` (image manifests), parses each manifest's config `rootfs.diff_ids`, recomputes the OCI chain formula (`chainID[i] = sha256(chainID[i-1] + " " + diffID[i])`) to find which layer index matches topChainID, and collects all layer blobs from base up to that index.  Found blobs are labeled `tianon.xyz/values-conflict/tarfs/chain-id = chainID` for fast future lookup.  Three-pass fallback: labeled manifests → all blobs → chainID formula (for docker commit/build layers whose manifests aren't labeled).

**FUSE mount lifecycle:**
- One mount per namespace and stack of image layers, at `<state-root>/mounts/<hash>-<random>/`
- Mounts and their users are tracked in-process; View/Active snapshots do NOT survive process restarts (FUSE mounts are gone, FUSE directories are stale)
- `Commit` and `Remove` give up a snapshot's use of its mount, which is unmounted once it has had no users for `idleMountTimeout`, and `Close` unmounts them all
- A snapshot that cannot be served is never created: if `buildLayerStack` or the FUSE mount fails, the error is returned from `Prepare`/`View`/`Mounts` rather than handing back mounts over an empty directory.  An empty rootfs otherwise surfaces much later and far from the cause, as the runtime's `executable file not found in $PATH` for the image's entrypoint.

## Key dependencies

- `github.com/containerd/containerd/v2` -- snapshots storage, content store, GRPC proxy server
- `internal/go2fuse` -- our copy of `github.com/cpuguy83/go2fuse`, which bridges `io/fs.FS` to `hanwen/go-fuse` FUSE nodes, changed so that the kernel caches directory listings
- `github.com/jonjohnsonjr/targz` (`tarfs` + `gsip` sub-packages) -- tar-as-FS with random-access gzip
- `github.com/hanwen/go-fuse/v2` -- low-level Linux FUSE implementation

## `.tmp/` directory

Local reference clones (or symlinks) used during development for code reading.  They are **not** used as Go module replacements; the `go.mod` references published versions.  These are listed in `.gitignore`.

If you already have local checkouts, **symlinks are preferred** -- you get a full clone with history and avoid redundant disk usage:

```console
$ mkdir -p .tmp
$ ln -s /path/to/targz .tmp/targz
$ ln -s /path/to/dagdotdev .tmp/dagdotdev
$ ln -s /path/to/containerd .tmp/containerd
```

Otherwise, clone with `--depth=1`:

```console
$ mkdir -p .tmp
$ git clone --depth=1 https://github.com/jonjohnsonjr/targz .tmp/targz
$ git clone --depth=1 https://github.com/jonjohnsonjr/dagdotdev .tmp/dagdotdev
$ git clone --depth=1 https://github.com/containerd/containerd .tmp/containerd
```

**What each clone provides:**
- `.tmp/targz` -- `tarfs` and `gsip` source; the `tarfs.FS` type and `gsip.Reader` are the innermost layer of our stack
- `.tmp/dagdotdev` -- `pkg/soci` contains a `MultiFS` and whiteout-aware `ReadDir`, another take on merging layers
- `.tmp/containerd` -- containerd source; interface and type definitions for the snapshotter/content-store APIs; run `make` inside this directory to produce the `bin/containerd` and `bin/ctr` binaries used in *How to run* below

## Dependency notes

The containerd v2 project splits its API (gRPC-generated protobuf stubs) into a separate Go module: `github.com/containerd/containerd/api` (currently at v1.11.1 independently versioned).  Our `main.go` imports `github.com/containerd/containerd/api/services/snapshots/v1` for the `RegisterSnapshotsServer` call, while the core types (`snapshots.Snapshotter`, `content.Store`, `mount.Mount`) come from `github.com/containerd/containerd/v2`.

## Hard-won lessons (debugging notes)

**containerd metadata key transformation:** the metadata wrapper transforms snapshot keys before forwarding them to the backend -- `"extract-uuid chainID"` becomes `"default/<seq>/extract-uuid chainID"`.  `isExtractionKey` must check the LAST `/`-separated component, not the whole key.

**Transfer service is required for diffID labels:** the `--local` flag in `ctr images pull` uses the old `applyLayers` code path which does NOT set `containerd.io/snapshot/diff-id` in the Prepare opts.  The transfer service (default path, without `--local`) DOES set them.  To use the transfer service, the snapshotter must be registered in `[plugins.'io.containerd.transfer.v1.local'.unpack_config]`.

**Layer blobs and the unpack pipeline:** the transfer service's `fetchHandler` fetches manifests and configs but NOT layer blobs.  Layer blobs are fetched inside the unpacker goroutine.  If we skip extraction entirely (via skipExtraction returning ErrAlreadyExists), the layer blobs are never fetched to the content store.  The workaround is to let extraction run but return EMPTY mounts -- the extraction then writes to a throwaway temp dir, the DiffID is computed correctly, and the blob stays in the content store.

**Empty-mount extraction:** returning `[]mount.Mount{}` from Prepare for extraction keys is the correct approach.  `archive.Apply` with empty mounts creates its own temp dir for extraction.  The DiffID verification passes because it's computed from the tar stream, not from the directory.  This avoids both the bind mount EPERM and any need to skip blob fetching.

**Extraction EPERM (lchown):** in non-root environments, `archive.Apply` fails when the tar has UID=0 entries because `os.Lchown(path, 0, 0)` returns EPERM.  `archive.WithNoSameOwner()` would fix it but there's no way to inject it from outside the applier.  The `skipExtraction` approach (pre-commit without running extraction) avoids this but also skips the blob fetch.  Resolution: needs root or CAP_SYS_ADMIN for real image pulls; integration tests use manually-ingested blobs.

**`containerd.io/uncompressed` label:** this label is set on the compressed blob by the unpacker after successful extraction.  `buildLayerStack` uses the manifest walk (not this label) to find layer blobs, which avoids depending on extraction timing.  The label IS used by `findBlobByDiffID` (the test path for uncompressed blobs) and by `findNewLayerBlob` (the chainID-formula fallback for docker commit/build layers).

**BuildKit snapshot ordering (Commit-before-diff):** BuildKit calls `Commit` on our proxy BEFORE computing the diff blob for the new image layer.  After Commit, BuildKit creates a `View` of the committed snapshot and diffs it against the parent to produce the layer tar.  Our Commit was calling `stopMount` (unmounting FUSE), so the View fell back to serving only the parent's OCI layers -- the diff came out empty, and the new layer blob had no files.  Fix: preserve the active snapshot's `upperDir` in `upperDirs` at Commit time so that any subsequent View of the committed snapshot has the new files on top.  The next build step is also prepared on top of the committed snapshot with no layer blob for it, so `upperDirs` holds the whole chain of upper dirs, not only the last.  They are stacked as overlayfs lowerdirs above the FUSE mount, so overlayfs reads the deletions it recorded in them (0:0 character devices and opaque xattrs) itself; `mergeLayers` only ever sees image layers and their OCI `.wh.` names.  The classic builder (`DOCKER_BUILDKIT=0`) does NOT have this issue because it computes the diff from the overlay's upper dir directly before calling Commit.

**BuildKit layer compression:** BuildKit produces zstd-compressed layers (`application/vnd.oci.image.layer.v1.tar+zstd`, magic `0x28 0xB5 0x2F 0xFD`) while the classic builder produces gzip.  Failing to detect zstd risks parsing the compressed frame as an uncompressed tar.

**gsip and random-access reads:** `gsip.NewReader` builds gzip checkpoints asynchronously via a goroutine; `zr.Wait()` (called in both `Apply` and `openLayer` after the initial scan) ensures the goroutine drains before `Encode` is called.  The old `runtime.Gosched()` workaround is gone -- `Wait()` is the correct fix.  For tests, use uncompressed tar blobs (diffID == blob digest, no gsip involved) to test the FS layer without gsip timing concerns.

## FUSE and namespace setup

Running in the dev container requires entering a user+mount namespace so that:
- `syscall.Mount` is allowed (CAP_SYS_ADMIN inside the namespace)
- `lchown` to uid=0 works (uid 1000 maps to uid=0 inside the namespace)
- FUSE mounts are private to the namespace (avoiding host privilege requirements)

The anchor for all processes is `unshare --user --map-root-user --mount`.  ALL processes that need to share FUSE mounts (containerd, the snapshotter, ctr) must run inside the SAME namespace -- each separate `unshare` call creates a different mount namespace and FUSE mounts do not propagate across them.

**How to run locally:** build both binaries first (`go build -o /tmp/containerd-snapshotter-tarfs .` and `make` inside `.tmp/containerd`), write a minimal containerd config (version 3, `[grpc] address`, `[proxy_plugins.tarfs]` pointing at the tarfs socket, and `[[plugins."io.containerd.transfer.v1.local".unpack_config]]` with `snapshotter = "tarfs"`), then launch containerd + snapshotter + ctr all inside a single `unshare --user --map-root-user --mount -- bash -c '...'` invocation so they share the same mount namespace.

**How to run tests:**
```console
$ go test -exec "unshare --user --map-root-user --mount" ./...
```

**When `/dev/fuse` is not usable:** some environments (for example containers whose device allowlist omits `/dev/fuse`) refuse to open it even as root, so entering a user namespace does not help and the FUSE-dependent tests (`TestFUSEMount_singleLayer`, `TestView_servesLayersViaFUSE`, `TestPrepare_dirFailureUnmounts`) skip themselves.  To exercise them anyway, build the test binary and run it somewhere the device is available, for example in a container that is given the device and `CAP_SYS_ADMIN`:
```console
$ go test -c -o /tmp/tarfs.test .
$ docker run --rm --device /dev/fuse --cap-add SYS_ADMIN --volume /tmp/tarfs.test:/t:ro ubuntu:26.04 /t -test.run 'FUSE|TestView_|TestPrepare_'
```
`--device /dev/fuse` needs the node to exist where the container runtime runs, and the test binary is dynamically linked, so the image's libc must be compatible with the build host's.  The snapshotter mounts with `DirectMount`, so `fuse3` does not need to be installed in that container; the `fusermount3` fallback (for non-root runs) does need it.

## gsip (gzip random-access) notes

`openLayer` uses a tiered approach for gzip layers.  On first access: `gsip.NewReader` builds deflate checkpoints asynchronously; `tarfs.Index` does one uncompressed pass to build the entry index; `zr.Wait()` (not `runtime.Gosched()`) ensures the checkpoint goroutine drains before `Encode` is called.  Both indices are then persisted as content-store blobs: `containerd.io/gc.ref.content.gsip-index` (checkpoint index) and `containerd.io/gc.ref.content.tarfs-index` (tar entry index).  On subsequent accesses, `gsip.Decode` and the saved entry index give everything needed with zero decompression -- FUSE reads decompress on demand from the nearest gsip checkpoint.  Index blobs carry `gc.ref.content` labels and are GC-collected alongside their source blob.

`tardiffs.Apply` also builds and persists both indices as a side effect of computing the diffID (only the tarfs one for zstd and uncompressed layers), so a pulled layer typically has nothing left to scan by the time `openLayer` runs.

**Layer cache** (`cache.go`): a layer opened from its saved indices is kept, by namespace and blob digest, for every later mount, because fetching and decoding them is most of the cost of a `Prepare`.  `gsip.Reader` never lets go of a decompressor it has started, so gzip layers are read through `gzipBlob`, which can replace its reader; every unmount does that to all cached layers.  Layers whose blobs are gone are dropped from the cache.

**Reading gzip layers** (`gzipBlob`): `gsip` carries on decompressing only for a read which starts exactly where a decompressor stopped, and never lets go of one, so reads go by blocks of `blockSize`, kept in one size-limited cache for all layers, and each layer has at most `maxDecompressors`.  Without that every file costs a decompressor of its own, since tar headers lie between them.

## Content store access

The proxy snapshotter must connect back to containerd's gRPC socket (not directly open the metadata BoltDB) to read content store labels like `containerd.io/uncompressed`.  Direct BoltDB access would block on containerd's exclusive flock.  The gRPC content proxy requires the containerd namespace in the outgoing gRPC context; `propagateNamespace(ctx)` converts the incoming namespace from the snapshot RPC into an outgoing header for content store calls.

## Maintaining this file

If the architecture section diverges from the implementation, fix the architecture section to match.  This file is the primary handoff document between sessions.
