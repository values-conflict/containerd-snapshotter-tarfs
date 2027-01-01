package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"testing"

	diffapi "github.com/containerd/containerd/api/services/diff/v1"
	containerdtypes "github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
)

func gzipped(tb testing.TB, data []byte) []byte {
	tb.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		tb.Fatalf("gzip: %v", err)
	}
	if err := zw.Close(); err != nil {
		tb.Fatalf("gzip: %v", err)
	}
	return buf.Bytes()
}

// applyBlob adds blob to cs, applies it through the differ, and checks that the result describes uncompressed
func applyBlob(tb testing.TB, ctx context.Context, cs content.Store, blob, uncompressed []byte) digest.Digest {
	tb.Helper()
	d := digest.FromBytes(blob)
	ingestBlob(tb, cs, blob, d, "application/octet-stream")
	resp, err := NewTarfsDiffer(cs).Apply(ctx, &diffapi.ApplyRequest{
		Diff: &containerdtypes.Descriptor{Digest: d.String(), Size: int64(len(blob))},
	})
	if err != nil {
		tb.Fatalf("Apply: %v", err)
	}
	if got, want := resp.Applied.Digest, digest.FromBytes(uncompressed).String(); got != want {
		tb.Errorf("diffID = %s, want %s", got, want)
	}
	if got, want := resp.Applied.Size, int64(len(uncompressed)); got != want {
		tb.Errorf("size = %d, want %d", got, want)
	}
	return d
}

func TestApply_savesIndices(t *testing.T) {
	var buf bytes.Buffer
	if err := writeTarStream(&buf, []struct{ name, body string }{{"greeting", "hello"}}); err != nil {
		t.Fatalf("writeTarStream: %v", err)
	}
	// tar implementations commonly pad past the end of the archive, and the diffID covers that too
	buf.Write(make([]byte, 10240))
	layer := buf.Bytes()

	zw, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	for _, test := range []struct {
		name string
		blob []byte
	}{
		{"gzip", gzipped(t, layer)},
		{"zstd", zw.EncodeAll(layer, nil)},
		{"plain", layer},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := namespaces.WithNamespace(context.Background(), "default")
			cs := newTestStore(t)
			d := applyBlob(t, ctx, cs, test.blob, layer)

			// only a layer opened from saved indices is cached, so this one being cached means Apply left nothing to scan
			s := &Snapshotter{cs: cs}
			openAndRead(t, s, ctx, d, "greeting", "hello")
			if _, ok := s.layers.Load(layerKey{"default", d}); !ok {
				t.Error("the first open had to scan the layer")
			}
		})
	}
}

func TestApply_notATar(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "default")
	cs := newTestStore(t)
	data := bytes.Repeat([]byte("not a tar "), 1000)
	d := applyBlob(t, ctx, cs, gzipped(t, data), data)

	info, err := cs.Info(ctx, d)
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if index := info.Labels[labelTarfsIndex]; index != "" {
		t.Errorf("saved a file index, %s, of something which is not a tar", index)
	}
}
