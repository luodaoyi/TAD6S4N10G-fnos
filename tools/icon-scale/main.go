// icon-scale 把一张 PNG 按面积平均缩放出 DSM 桌面图标所需的多尺寸副本。
// DSM 的 app/config 里 icon 路径带 {0} 占位符（如 images/tad-module-{0}.png），
// 由 DSM（SYNO.Core.Synohdpack）按桌面缩放与 Retina 倍率替换为实际文件名后缀。
//
// 用法: icon-scale -in icon_256.png -out <dir> -base tad-module
// 产出: <dir>/<base>-16.png 等
package main

import (
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
	"path/filepath"
)

// sizes 覆盖 DSM 列表/任务栏（16-48）、桌面/主菜单 1x（64/72）与 HiDPI/Retina（96-256）。
var sizes = []int{16, 24, 32, 48, 64, 72, 96, 128, 192, 256}

// resizeBox 使用预乘 RGBA 面积平均（盒式滤波）将源图缩放到 size×size；
// 源图已为目标尺寸时直接拷贝以保持无损，零第三方依赖。
func resizeBox(src image.Image, size int) *image.RGBA {
	if size <= 0 {
		return image.NewRGBA(image.Rectangle{})
	}
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 {
		return dst
	}
	if sw == size && sh == size {
		draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
		return dst
	}
	scaleX := float64(sw) / float64(size)
	scaleY := float64(sh) / float64(size)
	for y := 0; y < size; y++ {
		sy0 := float64(y) * scaleY
		sy1 := float64(y+1) * scaleY
		iyStart := clampInt(int(math.Floor(sy0)), 0, sh-1)
		iyEnd := clampInt(int(math.Ceil(sy1))-1, iyStart, sh-1)
		for x := 0; x < size; x++ {
			sx0 := float64(x) * scaleX
			sx1 := float64(x+1) * scaleX
			ixStart := clampInt(int(math.Floor(sx0)), 0, sw-1)
			ixEnd := clampInt(int(math.Ceil(sx1))-1, ixStart, sw-1)

			var rSum, gSum, bSum, aSum, wSum float64
			for iy := iyStart; iy <= iyEnd; iy++ {
				wy := math.Min(sy1, float64(iy+1)) - math.Max(sy0, float64(iy))
				if wy <= 0 {
					continue
				}
				for ix := ixStart; ix <= ixEnd; ix++ {
					wx := math.Min(sx1, float64(ix+1)) - math.Max(sx0, float64(ix))
					if wx <= 0 {
						continue
					}
					w := wx * wy
					r, g, bl, a := src.At(b.Min.X+ix, b.Min.Y+iy).RGBA()
					rSum += float64(r) * w
					gSum += float64(g) * w
					bSum += float64(bl) * w
					aSum += float64(a) * w
					wSum += w
				}
			}
			if wSum <= 0 {
				continue
			}
			a := clampU8(aSum / wSum / 257.0)
			dst.SetRGBA(x, y, color.RGBA{
				R: clampU8Max(rSum/wSum/257.0, a),
				G: clampU8Max(gSum/wSum/257.0, a),
				B: clampU8Max(bSum/wSum/257.0, a),
				A: a,
			})
		}
	}
	return dst
}

func clampInt(v, minVal, maxVal int) int {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func clampU8(v float64) uint8 {
	return clampU8Max(v, 255)
}

func clampU8Max(v float64, maxVal uint8) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= float64(maxVal) {
		return maxVal
	}
	return uint8(math.Round(v))
}

func generate(inPath, outDir, base string) error {
	srcFile, err := os.Open(inPath)
	if err != nil {
		return err
	}
	defer srcFile.Close()
	src, err := png.Decode(srcFile)
	if err != nil {
		return fmt.Errorf("decode %s: %w", inPath, err)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	for _, size := range sizes {
		dst := resizeBox(src, size)
		target := filepath.Join(outDir, fmt.Sprintf("%s-%d.png", base, size))
		f, err := os.Create(target)
		if err != nil {
			return err
		}
		if err := png.Encode(f, dst); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func run() error {
	in := flag.String("in", "", "source png")
	out := flag.String("out", "", "output dir")
	base := flag.String("base", "", "output basename (files become <base>-<size>.png)")
	flag.Parse()
	if *in == "" || *out == "" || *base == "" {
		return fmt.Errorf("-in, -out and -base are required")
	}
	return generate(*in, *out, *base)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "icon-scale:", err)
		os.Exit(1)
	}
}
