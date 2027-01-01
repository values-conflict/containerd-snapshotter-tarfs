package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"strconv"

	diffapi "github.com/containerd/containerd/api/services/diff/v1"
	containerdtypes "github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/jonjohnsonjr/targz/gsip"
	"github.com/jonjohnsonjr/targz/tarfs"
	"github.com/klauspost/compress/zstd"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TarfsDiffer implements the diff.v1.Diff gRPC service for the tardiffs proxy plugin, computing the diffID (sha256 of the uncompressed layer tar) by streaming and hashing the blob in memory without writing any files to disk -- unlike the default walking differ, which extracts each layer to a temporary directory.
type TarfsDiffer struct {
	diffapi.UnimplementedDiffServer
	cs content.Store
}

// NewTarfsDiffer creates a TarfsDiffer backed by cs for blob access.
func NewTarfsDiffer(cs content.Store) *TarfsDiffer {
	return &TarfsDiffer{cs: cs}
}

// Apply streams and decompresses the blob described by req, hashing the uncompressed bytes to produce the diffID without writing any files to disk.  On the same pass it builds and persists the tarfs entry index of the layer, and for gzip blobs the gsip checkpoint index, so that openBlobAsFS has nothing left to scan.  Non-empty mounts indicate a non-tarfs snapshotter (overlayfs, native, etc.); in that case Apply returns codes.Unimplemented so the diff service falls through to the walking differ, which handles the extraction correctly.  The tarfs snapshotter always returns nil mounts for extraction-keyed snapshots, so zero-mount calls are always tarfs extractions.
func (d *TarfsDiffer) Apply(ctx context.Context, req *diffapi.ApplyRequest) (*diffapi.ApplyResponse, error) {
	// non-empty mounts = non-tarfs snapshotter; signal the diff service to fall through to walking
	if len(req.Mounts) > 0 {
		return nil, status.Errorf(codes.Unimplemented, "non-empty mounts: not a tarfs extraction snapshot")
	}

	if req.Diff == nil {
		return nil, fmt.Errorf("apply request missing diff descriptor")
	}

	blobDigest, err := digest.Parse(req.Diff.Digest)
	if err != nil {
		return nil, fmt.Errorf("parsing blob digest %q: %w", req.Diff.Digest, err)
	}

	// use WithoutCancel so content-store writes complete even if the RPC context is cancelled
	pctx := propagateNamespace(context.WithoutCancel(ctx))

	// fast path: if a prior Apply already computed and labeled the diffID + uncompressed size, return immediately
	blobInfo, _ := d.cs.Info(pctx, blobDigest)
	if diffIDStr := blobInfo.Labels["containerd.io/uncompressed"]; diffIDStr != "" {
		if nStr := blobInfo.Labels[labelUncompressedSize]; nStr != "" {
			if cachedN, parseErr := strconv.ParseInt(nStr, 10, 64); parseErr == nil && cachedN > 0 {
				return &diffapi.ApplyResponse{
					Applied: &containerdtypes.Descriptor{
						MediaType: ocispec.MediaTypeImageLayer,
						Digest:    diffIDStr,
						Size:      cachedN,
					},
				}, nil
			}
		}
	}

	ra, err := d.cs.ReaderAt(pctx, ocispec.Descriptor{Digest: blobDigest, Size: req.Diff.Size})
	if err != nil {
		return nil, fmt.Errorf("opening blob %s: %w", blobDigest, err)
	}
	defer ra.Close()

	size := ra.Size()

	// detect compression by magic bytes (same scheme as openBlobAsFS)
	header := make([]byte, 4)
	if _, err := ra.ReadAt(header, 0); err != nil {
		return nil, fmt.Errorf("reading header of %s: %w", blobDigest, err)
	}

	var (
		r  io.Reader    // the uncompressed tar
		gz *gsip.Reader // what r reads from, for a gzip blob
	)
	switch {
	case header[0] == 0x1f && header[1] == 0x8b:
		// gzip-compressed blob: the one pass also builds the gsip checkpoint index
		gz, err = gsip.NewReader(ra, size)
		if err != nil {
			return nil, fmt.Errorf("creating gsip reader for %s: %w", blobDigest, err)
		}
		r = io.NewSectionReader(gz, 0, 1<<63-1) // uncompressed size unknown
	case header[0] == 0x28 && header[1] == 0xB5 && header[2] == 0x2F && header[3] == 0xFD:
		// zstd-compressed blob
		zr, zstdErr := zstd.NewReader(io.NewSectionReader(ra, 0, size))
		if zstdErr != nil {
			return nil, fmt.Errorf("creating zstd reader for %s: %w", blobDigest, zstdErr)
		}
		defer zr.Close()
		r = zr
	default:
		// uncompressed tar
		r = io.NewSectionReader(ra, 0, size)
	}

	diffID, uncompressedSize, tarfsIndex, err := readLayer(blobDigest, r)
	if err != nil {
		return nil, fmt.Errorf("reading blob %s: %w", blobDigest, err)
	}

	// save the indices; failure is non-fatal
	if tarfsIndex != nil {
		ingestTarfsIndex(pctx, d.cs, blobDigest, tarfsIndex)
	}
	if gz != nil {
		gz.Wait()

		var indexBuf bytes.Buffer
		if encErr := gz.Encode(&indexBuf); encErr == nil {
			ingestGsipIndex(pctx, d.cs, blobDigest, &indexBuf)
		} else {
			log.Printf("tarfs: gsip encode for %s: %v (skipping index save)", blobDigest, encErr)
		}

		// label the compressed blob so future Apply calls can short-circuit
		labels := map[string]string{
			"containerd.io/uncompressed": diffID.String(),
			labelUncompressedSize:        strconv.FormatInt(uncompressedSize, 10),
		}
		if _, updateErr := d.cs.Update(pctx, content.Info{
			Digest: blobDigest,
			Labels: labels,
		}, "labels.containerd.io/uncompressed", "labels."+labelUncompressedSize); updateErr != nil {
			log.Printf("tarfs: labeling %s: %v (continuing)", blobDigest, updateErr)
		}
	}

	return &diffapi.ApplyResponse{
		Applied: &containerdtypes.Descriptor{
			MediaType: ocispec.MediaTypeImageLayer,
			Digest:    diffID.String(),
			Size:      uncompressedSize,
		},
	}, nil
}

// readLayer reads the whole of the uncompressed layer tar of blobDigest from r, and returns its diffID, its size, and its encoded tarfs entry index.  The index is nil, and why is logged, if it could not be made.
func readLayer(blobDigest digest.Digest, r io.Reader) (digest.Digest, int64, *bytes.Buffer, error) {
	digester := digest.Canonical.Digester()
	hashed := io.TeeReader(r, digester.Hash())

	tarRA := &sequentialReaderAt{r: hashed}
	fsys, tarErr := tarfs.New(tarRA, 1<<63-1)

	// what follows the end of the tar (or whatever tarfs gave up on) is part of the diffID too
	rest, err := io.Copy(io.Discard, hashed)
	if err != nil {
		return "", 0, nil, err
	}

	index := &bytes.Buffer{}
	if tarErr == nil {
		tarErr = fsys.Encode(index)
	}
	if tarErr != nil {
		log.Printf("tarfs: tarfs index for %s: %v (skipping index save)", blobDigest, tarErr)
		index = nil
	}

	return digester.Digest(), tarRA.off + rest, index, nil
}

// sequentialReaderAt reads r through [io.ReaderAt], for a caller which never goes back or skips ahead.
type sequentialReaderAt struct {
	r   io.Reader
	off int64
}

func (s *sequentialReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off != s.off {
		return 0, fmt.Errorf("read at offset %d of a stream which is at %d", off, s.off)
	}
	n, err := io.ReadFull(s.r, p)
	s.off += int64(n)
	if err == io.ErrUnexpectedEOF {
		err = io.EOF
	}
	return n, err
}
