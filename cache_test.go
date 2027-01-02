package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"io/fs"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/opencontainers/go-digest"
)

// ingestGzipLayer adds to cs a gzip layer holding one file, and returns its digest
func ingestGzipLayer(tb testing.TB, cs content.Store, name, body string) digest.Digest {
	tb.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := writeTarStream(zw, []struct{ name, body string }{{name, body}}); err != nil {
		tb.Fatalf("writeTarStream: %v", err)
	}
	if err := zw.Close(); err != nil {
		tb.Fatalf("closing gzip writer: %v", err)
	}
	d := digest.FromBytes(buf.Bytes())
	ingestBlob(tb, cs, buf.Bytes(), d, "application/vnd.oci.image.layer.v1.tar+gzip")
	return d
}

// openAndRead opens blob through s and checks that name holds body
func openAndRead(tb testing.TB, s *Snapshotter, ctx context.Context, blob digest.Digest, name, body string) *layer {
	tb.Helper()
	opened, err := s.openLayer(ctx, blob)
	if err != nil {
		tb.Fatalf("openLayer: %v", err)
	}
	data, err := fs.ReadFile(mergeLayers(opened), name)
	if err != nil {
		tb.Fatalf("ReadFile(%q): %v", name, err)
	}
	if string(data) != body {
		tb.Fatalf("ReadFile(%q) = %q, want %q", name, data, body)
	}
	return opened
}

func TestOpenBlobAsFS_cache(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "default")
	cs := newTestStore(t)
	s := &Snapshotter{cs: cs}
	blob := ingestGzipLayer(t, cs, "greeting", "hello")
	open := func() *layer {
		t.Helper()
		return openAndRead(t, s, ctx, blob, "greeting", "hello")
	}

	open()           // scans the blob and saves its indices
	cached := open() // opens it from those
	if open() != cached {
		t.Fatal("layer opened from its saved indices was not kept")
	}

	v, ok := s.layers.Load(layerKey{"default", blob})
	if !ok {
		t.Fatal("no cache entry")
	}
	gz := v.(*cachedLayer).gzip
	s.releaseDecompressors()
	if gz.reader != nil {
		t.Error("decompressors were not released")
	}
	if open() != cached { // which also reads the file again, starting over from the index
		t.Error("releasing decompressors dropped the layer")
	}

	if err := cs.Delete(ctx, blob); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.openLayer(ctx, blob); err == nil {
		t.Error("a layer whose blob is gone was served from the cache")
	}
}

func TestOpenBlobAsFS_cacheDropsRemovedBlobs(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "default")
	cs := newTestStore(t)
	s := &Snapshotter{cs: cs}

	removed := ingestGzipLayer(t, cs, "removed", "a")
	openAndRead(t, s, ctx, removed, "removed", "a")
	openAndRead(t, s, ctx, removed, "removed", "a")
	if err := cs.Delete(ctx, removed); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// caching another layer is when the cache looks for ones to let go of
	kept := ingestGzipLayer(t, cs, "kept", "b")
	openAndRead(t, s, ctx, kept, "kept", "b")
	openAndRead(t, s, ctx, kept, "kept", "b")

	if _, ok := s.layers.Load(layerKey{"default", removed}); ok {
		t.Error("the removed blob's layer is still cached")
	}
}
