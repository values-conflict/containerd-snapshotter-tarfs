package main

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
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
	layer *layer
	gzip  *gzipBlob // nil when reading the layer takes no decompressor
}

// cachedBlob returns the layer cached under key, or nil.  One whose blob is no longer there is dropped, since reading it would fail.
func (s *Snapshotter) cachedBlob(ctx context.Context, key layerKey) *layer {
	v, ok := s.layers.Load(key)
	if !ok {
		return nil
	}
	if _, err := s.cs.Info(ctx, key.blob); err != nil {
		s.layers.Delete(key)
		return nil
	}
	return v.(*cachedLayer).layer
}

// cacheLayer keeps opened under key, dropping any cached layers whose blobs have since been removed, and returns the layer to use, which is the one already cached if another caller got there first.
func (s *Snapshotter) cacheLayer(key layerKey, opened *cachedLayer) *layer {
	s.layers.Range(func(k, _ any) bool {
		other := k.(layerKey)
		ctx := namespaces.WithNamespace(context.Background(), other.namespace)
		if _, err := s.cs.Info(ctx, other.blob); errdefs.IsNotFound(err) {
			s.layers.Delete(other)
		}
		return true
	})
	v, _ := s.layers.LoadOrStore(key, opened)
	return v.(*cachedLayer).layer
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

const (
	blockSize        = 256 << 10 // gzip blobs are decompressed this much at a time
	blockCacheSize   = 32 << 20  // how much of what has been decompressed is kept, for all layers together
	readThrough      = 4         // how many blocks it is better to decompress on the way somewhere than to start again from a checkpoint
	maxDecompressors = 16        // for one layer, each of which holds about 1 MiB
)

// gzipBlob reads the uncompressed content of a gzip blob at any offset.  A [gsip.Reader] only carries on decompressing for a read which starts exactly where one of its decompressors stopped, and any other starts a new one from an earlier checkpoint, so the files of a layer, which have tar headers between them, would each cost one.  Reading whole blocks and keeping them for a while has neighbours share the work.
type gzipBlob struct {
	blob  io.ReaderAt
	size  int64
	index []byte // gsip checkpoint index, to start again from
	cache *blockCache

	mu     sync.Mutex     // held while decompressing
	reader *gsip.Reader   // nil after release, until the next read
	next   map[int64]bool // the blocks which the reader has a decompressor ready to go on with
}

// newGzipBlob returns a [gzipBlob] of the compressed blob of the given size, having checked that index decodes.
func newGzipBlob(blob io.ReaderAt, size int64, index io.Reader, cache *blockCache) (*gzipBlob, error) {
	data, err := io.ReadAll(index)
	if err != nil {
		return nil, fmt.Errorf("reading gsip index: %w", err)
	}
	g := &gzipBlob{blob: blob, size: size, index: data, cache: cache, next: map[int64]bool{}}
	if _, err := g.open(); err != nil {
		return nil, err
	}
	return g, nil
}

// open returns the current reader, starting a new one if there is none.  The caller holds mu, unless nothing else can have g yet.
func (g *gzipBlob) open() (*gsip.Reader, error) {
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
	read := 0
	for read < len(p) {
		at := off + int64(read)
		block, err := g.block(at / blockSize)
		if err != nil {
			return read, err
		}
		if start := at % blockSize; start < int64(len(block)) {
			read += copy(p[read:], block[start:])
		}
		if len(block) < blockSize && read < len(p) {
			return read, io.EOF
		}
	}
	return read, nil
}

// block returns the nth block of the uncompressed content, which is short, or empty, at the end of it.
func (g *gzipBlob) block(n int64) ([]byte, error) {
	if data, ok := g.cache.get(blockKey{g, n}); ok {
		return data, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if data, ok := g.cache.get(blockKey{g, n}); ok {
		return data, nil // decompressed by whoever had the lock
	}

	// go on with a decompressor which is there or shortly before it, if there is one
	from := n
	for i := n; i >= max(0, n-readThrough); i-- {
		if g.next[i] {
			from = i
			break
		}
	}
	if !g.next[from] && len(g.next) >= maxDecompressors {
		// gsip offers no way to be rid of one, so they all go
		g.reader = nil
		clear(g.next)
	}
	r, err := g.open()
	if err != nil {
		return nil, err
	}

	for i := from; ; i++ {
		data := make([]byte, blockSize)
		read, err := r.ReadAt(data, i*blockSize)
		delete(g.next, i)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if err == nil {
			g.next[i+1] = true
		} else {
			data = bytes.Clone(data[:read])
		}
		g.cache.put(blockKey{g, i}, data)
		if i == n {
			return data, nil
		}
		if err != nil {
			return nil, nil // the content ends before the block wanted
		}
	}
}

// release drops the current reader, and with it the decompressors.
func (g *gzipBlob) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reader = nil
	clear(g.next)
}

type blockKey struct {
	blob *gzipBlob
	n    int64
}

type cachedBlock struct {
	key  blockKey
	data []byte
}

// blockCache keeps the most recently used blocks of decompressed layers, up to [blockCacheSize] of them.  The zero value is ready to use.
type blockCache struct {
	mu     sync.Mutex
	blocks map[blockKey]*list.Element
	recent list.List // of *cachedBlock, the most recently used first
	size   int
}

func (c *blockCache) get(key blockKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.blocks[key]
	if !ok {
		return nil, false
	}
	c.recent.MoveToFront(e)
	return e.Value.(*cachedBlock).data, true
}

func (c *blockCache) put(key blockKey, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.blocks[key]; ok {
		c.recent.MoveToFront(e)
		return // what a block holds never changes
	}
	if c.blocks == nil {
		c.blocks = map[blockKey]*list.Element{}
	}
	c.blocks[key] = c.recent.PushFront(&cachedBlock{key, data})
	for c.size += len(data); c.size > blockCacheSize; {
		old := c.recent.Remove(c.recent.Back()).(*cachedBlock)
		delete(c.blocks, old.key)
		c.size -= len(old.data)
	}
}
