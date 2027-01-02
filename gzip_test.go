package main

import (
	"bytes"
	"io"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jonjohnsonjr/targz/gsip"
)

type countingReaderAt struct {
	ra    io.ReaderAt
	calls atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.calls.Add(1)
	return c.ra.ReadAt(p, off)
}

// indexedBlob returns size bytes of content, long enough to have several checkpoints, and a [gzipBlob] over it compressed
func indexedBlob(tb testing.TB, size int) ([]byte, *gzipBlob, *countingReaderAt) {
	tb.Helper()
	rng := rand.New(rand.NewPCG(1, 2))
	var phrases [64][32]byte
	for i := range phrases {
		for j := range phrases[i] {
			phrases[i][j] = byte('a' + rng.IntN(26))
		}
	}
	data := make([]byte, 0, size+len(phrases[0]))
	for len(data) < size {
		data = append(data, phrases[rng.IntN(len(phrases))][:]...)
	}
	data = data[:size]
	blob := gzipped(tb, data)

	scan, err := gsip.NewReader(bytes.NewReader(blob), int64(len(blob)))
	if err != nil {
		tb.Fatalf("gsip.NewReader: %v", err)
	}
	if _, err := io.Copy(io.Discard, io.NewSectionReader(scan, 0, 1<<63-1)); err != nil {
		tb.Fatalf("scanning: %v", err)
	}
	scan.Wait()
	var index bytes.Buffer
	if err := scan.Encode(&index); err != nil {
		tb.Fatalf("Encode: %v", err)
	}

	compressed := &countingReaderAt{ra: bytes.NewReader(blob)}
	g, err := newGzipBlob(compressed, int64(len(blob)), &index, &blockCache{})
	if err != nil {
		tb.Fatalf("newGzipBlob: %v", err)
	}
	return data, g, compressed
}

// checkRead reads n bytes at off from g and compares them with those of data, following the rules of [io.ReaderAt]
func checkRead(tb testing.TB, g *gzipBlob, data []byte, off int64, n int) {
	tb.Helper()
	want := data[min(off, int64(len(data))):min(off+int64(n), int64(len(data)))]
	got := make([]byte, n)
	read, err := g.ReadAt(got, off)
	if !bytes.Equal(got[:read], want) {
		tb.Errorf("ReadAt(%d bytes at %d) gave %d bytes, which are not the %d wanted", n, off, read, len(want))
	}
	if (read == n && err != nil) || (read < n && err != io.EOF) {
		tb.Errorf("ReadAt(%d bytes at %d) = %d, %v", n, off, read, err)
	}
}

func TestGzipBlob(t *testing.T) {
	// ending part of the way through a block, and exactly at the end of one
	for _, size := range []int{5<<20 + 12345, 20 * blockSize} {
		data, g, _ := indexedBlob(t, size)
		for _, off := range []int64{0, int64(size) - 10, int64(size), int64(size) + 10, int64(size) + 2*blockSize} {
			checkRead(t, g, data, off, 100)
		}

		var wg sync.WaitGroup
		for worker := range 4 {
			wg.Go(func() {
				rng := rand.New(rand.NewPCG(3, uint64(worker)))
				for i := range 16 {
					checkRead(t, g, data, rng.Int64N(int64(size)), rng.IntN(3*blockSize))
					if i == 8 {
						g.release() // as an unmount would, in the middle of things
					}
				}
			})
		}
		wg.Wait()
	}
}

// the files of a layer have tar headers between them, so reading one after another never starts where the last read stopped
func TestGzipBlob_neighbours(t *testing.T) {
	data, g, compressed := indexedBlob(t, 6<<20)
	compressed.calls.Store(0)
	for i := range 2000 {
		checkRead(t, g, data, int64(1<<20+i*1500), 1000)
	}
	if calls := compressed.calls.Load(); calls > 4 {
		t.Errorf("the blob was read %d times for 2000 neighbouring reads", calls)
	}
	if len(g.next) != 1 {
		t.Errorf("%d decompressors for one run of reads, want 1", len(g.next))
	}
}

func TestGzipBlob_boundedDecompressors(t *testing.T) {
	data, g, _ := indexedBlob(t, (maxDecompressors+8)*blockSize)
	// backwards, which no decompressor can go on to
	for off := int64(len(data)) - blockSize; off >= 0; off -= blockSize {
		checkRead(t, g, data, off, 100)
		if len(g.next) > maxDecompressors {
			t.Fatalf("%d decompressors, more than %d", len(g.next), maxDecompressors)
		}
	}
}

func TestBlockCache(t *testing.T) {
	var c blockCache
	g := &gzipBlob{}
	blocks := int64(blockCacheSize/blockSize) + 10
	for i := range blocks {
		c.put(blockKey{g, i}, make([]byte, blockSize))
		c.get(blockKey{g, 0}) // which being used keeps
	}
	if c.size > blockCacheSize {
		t.Errorf("holding %d bytes, more than %d", c.size, blockCacheSize)
	}
	for block, want := range map[int64]bool{0: true, 1: false, blocks - 1: true} {
		if _, ok := c.get(blockKey{g, block}); ok != want {
			t.Errorf("block %d: cached %v, want %v", block, ok, want)
		}
	}
}
