package main

import (
	"fmt"
	"io/fs"
	"testing"
)

// buildReadFileStack builds the layers of an image of the given depth, the base first: it holds "etc/os-release", the topmost holds "etc/hostname", and those between hold only padding.
func buildReadFileStack(b *testing.B, depth int, fileBody string) []*layer {
	b.Helper()

	base := []struct{ name, body string }{
		{"etc/", ""},
		{"etc/os-release", fileBody},
	}
	for i := range 8 {
		base = append(base, struct{ name, body string }{
			fmt.Sprintf("lib/lib%02d.so", i), "elf placeholder\n",
		})
	}
	if depth == 1 {
		return []*layer{makeTar(b, append(base, struct{ name, body string }{"etc/hostname", fileBody}))}
	}

	layers := []*layer{makeTar(b, base)}
	for i := 1; i < depth-1; i++ {
		layers = append(layers, makeTar(b, []struct{ name, body string }{
			{"etc/", ""},
			{fmt.Sprintf("usr/lib/l%d/", i), ""},
			{fmt.Sprintf("usr/lib/l%d/data", i), fmt.Sprintf("l%d\n", i)},
		}))
	}
	return append(layers, makeTar(b, []struct{ name, body string }{
		{"etc/", ""},
		{"etc/hostname", fileBody},
	}))
}

// buildReadDirStack builds the layers of an image of the given depth, the base first: the base has 20 files in "etc/", and each layer between it and the top deletes whiteoutsPerLayer of those and adds 3 more.
func buildReadDirStack(b *testing.B, depth, whiteoutsPerLayer int) []*layer {
	b.Helper()
	const baseCount = 20

	base := []struct{ name, body string }{{"etc/", ""}}
	for i := range baseCount {
		base = append(base, struct{ name, body string }{
			fmt.Sprintf("etc/file%02d", i), fmt.Sprintf("content%d\n", i),
		})
	}
	layers := []*layer{makeTar(b, base)}
	if depth == 1 {
		return layers
	}

	for i := 1; i < depth-1; i++ {
		entries := []struct{ name, body string }{{"etc/", ""}}
		for j := range whiteoutsPerLayer {
			entries = append(entries, struct{ name, body string }{
				fmt.Sprintf("etc/.wh.file%02d", j), "",
			})
		}
		for j := range 3 {
			entries = append(entries, struct{ name, body string }{
				fmt.Sprintf("etc/l%d-%d", i, j), fmt.Sprintf("l%d-%d\n", i, j),
			})
		}
		layers = append(layers, makeTar(b, entries))
	}
	return append(layers, makeTar(b, []struct{ name, body string }{
		{"etc/", ""},
		{"etc/app.conf", "app=prod\n"},
	}))
}

// BenchmarkMergeLayers measures building the tree of an image, which each mount of one does once.
func BenchmarkMergeLayers(b *testing.B) {
	for _, depth := range []int{1, 5, 10, 20} {
		b.Run(fmt.Sprintf("depth=%d", depth), func(b *testing.B) {
			layers := buildReadDirStack(b, depth, 4)
			b.ReportAllocs()
			for b.Loop() {
				_ = mergeLayers(layers...)
			}
		})
	}
}

// BenchmarkMergedFS_ReadFile measures Open+Read of a regular file from the base and from the topmost layer.
func BenchmarkMergedFS_ReadFile(b *testing.B) {
	const fileBody = "hello from the base layer -- content used to measure read throughput\n"

	for _, depth := range []int{1, 20} {
		merged := mergeLayers(buildReadFileStack(b, depth, fileBody)...)
		for which, name := range map[string]string{"topLayer": "etc/hostname", "bottomLayer": "etc/os-release"} {
			b.Run(fmt.Sprintf("depth=%d/%s", depth, which), func(b *testing.B) {
				b.SetBytes(int64(len(fileBody)))
				b.ReportAllocs()
				for b.Loop() {
					if _, err := fs.ReadFile(merged, name); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkMergedFS_ReadDir measures listing a directory which many layers have had a hand in.
func BenchmarkMergedFS_ReadDir(b *testing.B) {
	for _, depth := range []int{1, 5, 10, 20} {
		b.Run(fmt.Sprintf("depth=%d", depth), func(b *testing.B) {
			merged := mergeLayers(buildReadDirStack(b, depth, 4)...)
			var entries int
			b.ReportAllocs()
			for b.Loop() {
				got, err := fs.ReadDir(merged, "etc")
				if err != nil {
					b.Fatal(err)
				}
				entries = len(got)
			}
			b.ReportMetric(float64(entries), "entries/op")
		})
	}
}
