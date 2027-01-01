package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"sync"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"

	"github.com/jonjohnsonjr/targz/gsip"
)

// layerKey identifies a cached layer.  Which content can be seen depends on the namespace, so a layer opened for one is not handed to another.
type layerKey struct {
	namespace string
	blob      digest.Digest
}

// cachedLayer is an opened layer kept for later mounts, so that its file index is fetched and decoded once rather than for every mount of every image which has it.
type cachedLayer struct {
	fsys fs.FS
	gzip *gzipBlob // nil when reading the layer takes no decompressor
}

// cachedBlobFS returns the layer cached under key, or nil.  One whose blob is no longer there is dropped, since reading it would fail.
func (s *Snapshotter) cachedBlobFS(ctx context.Context, key layerKey) fs.FS {
	v, ok := s.layers.Load(key)
	if !ok {
		return nil
	}
	if _, err := s.cs.Info(ctx, key.blob); err != nil {
		s.layers.Delete(key)
		return nil
	}
	return v.(*cachedLayer).fsys
}

// cacheLayer keeps layer under key, dropping any cached layers whose blobs have since been removed, and returns the [fs.FS] to use, which is the one already cached if another caller got there first.
func (s *Snapshotter) cacheLayer(key layerKey, layer *cachedLayer) fs.FS {
	s.layers.Range(func(k, _ any) bool {
		other := k.(layerKey)
		ctx := namespaces.WithNamespace(context.Background(), other.namespace)
		if _, err := s.cs.Info(ctx, other.blob); errdefs.IsNotFound(err) {
			s.layers.Delete(other)
		}
		return true
	})
	v, _ := s.layers.LoadOrStore(key, layer)
	return v.(*cachedLayer).fsys
}

// releaseDecompressors lets go of the decompressors which reading the cached layers has built up.  A mount still using one of those layers starts again from its index on its next read.
func (s *Snapshotter) releaseDecompressors() {
	s.layers.Range(func(_, v any) bool {
		if gz := v.(*cachedLayer).gzip; gz != nil {
			gz.release()
		}
		return true
	})
}

// gzipBlob reads the uncompressed content of a gzip blob at any offset, through a [gsip.Reader] which can be let go of: gsip keeps every decompressor it has ever started, each with its own buffer, for as long as the reader lives.
type gzipBlob struct {
	blob  io.ReaderAt
	size  int64
	index []byte // gsip checkpoint index, to start again from

	mu     sync.Mutex
	reader *gsip.Reader // nil after release, until the next read
}

// newGzipBlob returns a [gzipBlob] of the compressed blob of the given size, having checked that index decodes.
func newGzipBlob(blob io.ReaderAt, size int64, index io.Reader) (*gzipBlob, error) {
	data, err := io.ReadAll(index)
	if err != nil {
		return nil, fmt.Errorf("reading gsip index: %w", err)
	}
	g := &gzipBlob{blob: blob, size: size, index: data}
	if _, err := g.open(); err != nil {
		return nil, err
	}
	return g, nil
}

// open returns the current reader, starting a new one if there is none.
func (g *gzipBlob) open() (*gsip.Reader, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reader == nil {
		r, err := gsip.Decode(g.blob, g.size, bytes.NewReader(g.index))
		if err != nil {
			return nil, fmt.Errorf("decoding gsip index: %w", err)
		}
		g.reader = r
	}
	return g.reader, nil
}

func (g *gzipBlob) ReadAt(p []byte, off int64) (int, error) {
	r, err := g.open()
	if err != nil {
		return 0, err
	}
	return r.ReadAt(p, off)
}

// release drops the current reader.  Reads already in progress finish with it.
func (g *gzipBlob) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reader = nil
}
