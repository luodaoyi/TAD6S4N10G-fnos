package main

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSizesIncludeDesktopAndRetina(t *testing.T) {
	for _, required := range []int{16, 24, 32, 48, 64, 72, 96, 128, 192, 256} {
		if !slices.Contains(sizes, required) {
			t.Fatalf("sizes %v missing required icon size %d", sizes, required)
		}
	}
}

func TestResizeBoxPreservesExactSize(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	src.SetNRGBA(10, 20, color.NRGBA{R: 12, G: 96, B: 240, A: 255})
	src.SetNRGBA(200, 150, color.NRGBA{R: 100, G: 150, B: 200, A: 128})

	dst := resizeBox(src, 256)
	if dst.Bounds() != image.Rect(0, 0, 256, 256) {
		t.Fatalf("bounds = %v, want 256x256", dst.Bounds())
	}
	if got := dst.RGBAAt(10, 20); got != (color.RGBA{R: 12, G: 96, B: 240, A: 255}) {
		t.Fatalf("opaque pixel = %+v, want {12 96 240 255}", got)
	}
	if got := dst.RGBAAt(0, 0); got != (color.RGBA{}) {
		t.Fatalf("transparent pixel = %+v, want zero", got)
	}
}

func TestResizeBoxAreaAveragesWithoutPremulOverflow(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for y := 32; y < 224; y++ {
		for x := 32; x < 224; x++ {
			src.SetNRGBA(x, y, color.NRGBA{R: 20, G: 110, B: 250, A: 255})
		}
	}

	for _, size := range []int{48, 72, 96, 128, 192} {
		dst := resizeBox(src, size)
		if dst.Bounds() != image.Rect(0, 0, size, size) {
			t.Fatalf("size %d bounds = %v", size, dst.Bounds())
		}
		if got := dst.RGBAAt(0, 0); got != (color.RGBA{}) {
			t.Fatalf("size %d corner = %+v, want transparent", size, got)
		}
		center := dst.RGBAAt(size/2, size/2)
		if center != (color.RGBA{R: 20, G: 110, B: 250, A: 255}) {
			t.Fatalf("size %d center = %+v, want opaque blue", size, center)
		}
		for y := 0; y < size; y++ {
			for x := 0; x < size; x++ {
				px := dst.RGBAAt(x, y)
				if px.R > px.A || px.G > px.A || px.B > px.A {
					t.Fatalf("size %d pixel (%d,%d) invalid premul RGBA %+v", size, x, y, px)
				}
			}
		}
	}
}

func TestGenerateCreatesAllIconSizes(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "icon_256.png")
	outDir := filepath.Join(dir, "out")

	src := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for y := 16; y < 240; y++ {
		for x := 16; x < 240; x++ {
			src.SetNRGBA(x, y, color.NRGBA{R: 0, G: 122, B: 255, A: 255})
		}
	}
	f, err := os.Create(inPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, src); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if err := generate(inPath, outDir, "tad-module"); err != nil {
		t.Fatal(err)
	}

	for _, size := range sizes {
		p := filepath.Join(outDir, fmt.Sprintf("tad-module-%d.png", size))
		rf, err := os.Open(p)
		if err != nil {
			t.Fatalf("open %s: %v", p, err)
		}
		img, err := png.Decode(rf)
		rf.Close()
		if err != nil {
			t.Fatalf("decode %s: %v", p, err)
		}
		if img.Bounds() != image.Rect(0, 0, size, size) {
			t.Fatalf("%s bounds = %v, want %dx%d", p, img.Bounds(), size, size)
		}
	}
}
