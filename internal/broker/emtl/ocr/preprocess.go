package ocr

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"math"
)

const (
	ocrHeight     = 64
	resampleBits  = 22
	resampleScale = 1 << resampleBits
	resampleHalf  = 1 << (resampleBits - 1)
)

type rgbImage struct {
	w, h int
	pix  []uint8 // RGB row-major
}

type coefficient struct {
	xmin int
	k    []int32
}

func decodeRGB(data []byte) (*rgbImage, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode captcha image: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || w > 2000 || h > 2000 {
		return nil, errors.New("captcha image dimensions out of range")
	}
	out := &rgbImage{w: w, h: h, pix: make([]uint8, w*h*3)}
	i := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bb, _ := img.At(x, y).RGBA()
			out.pix[i] = uint8(r >> 8)
			out.pix[i+1] = uint8(g >> 8)
			out.pix[i+2] = uint8(bb >> 8)
			i += 3
		}
	}
	return out, nil
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	x *= math.Pi
	return math.Sin(x) / x
}

func lanczosFilter(x float64) float64 {
	if x >= -3 && x < 3 {
		return sinc(x) * sinc(x/3)
	}
	return 0
}

// resampleCoeffs mirrors Pillow's precompute_coeffs for LANCZOS (support 3).
func resampleCoeffs(inSize, outSize int) []coefficient {
	scale := float64(inSize) / float64(outSize)
	filterScale := scale
	if filterScale < 1 {
		filterScale = 1
	}
	support := 3.0 * filterScale
	coeffs := make([]coefficient, outSize)
	for xx := 0; xx < outSize; xx++ {
		center := (float64(xx) + 0.5) * scale
		xmin := int(center - support + 0.5) // C cast truncates toward zero
		if xmin < 0 {
			xmin = 0
		}
		xmax := int(center + support + 0.5)
		if xmax > inSize {
			xmax = inSize
		}
		xmax -= xmin
		if xmax < 0 {
			xmax = 0
		}
		weights := make([]float64, xmax)
		var total float64
		for x := 0; x < xmax; x++ {
			w := lanczosFilter((float64(x+xmin) - center + 0.5) / filterScale)
			weights[x] = w
			total += w
		}
		k := make([]int32, xmax)
		if total != 0 {
			for x, w := range weights {
				w /= total
				if w < 0 {
					k[x] = int32(-0.5 + w*resampleScale)
				} else {
					k[x] = int32(0.5 + w*resampleScale)
				}
			}
		} else {
			for x := range k {
				k[x] = 0
			}
		}
		coeffs[xx] = coefficient{xmin: xmin, k: k}
	}
	return coeffs
}

func clip8(v int64) uint8 {
	v >>= resampleBits
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func resampleHorizontal(src *rgbImage, outW int, coeffs []coefficient) *rgbImage {
	dst := &rgbImage{w: outW, h: src.h, pix: make([]uint8, outW*src.h*3)}
	for y := 0; y < src.h; y++ {
		inRow := y * src.w * 3
		outRow := y * outW * 3
		for xx := 0; xx < outW; xx++ {
			c := coeffs[xx]
			s0, s1, s2 := int64(resampleHalf), int64(resampleHalf), int64(resampleHalf)
			for i, k := range c.k {
				base := inRow + (c.xmin+i)*3
				s0 += int64(src.pix[base]) * int64(k)
				s1 += int64(src.pix[base+1]) * int64(k)
				s2 += int64(src.pix[base+2]) * int64(k)
			}
			out := outRow + xx*3
			dst.pix[out] = clip8(s0)
			dst.pix[out+1] = clip8(s1)
			dst.pix[out+2] = clip8(s2)
		}
	}
	return dst
}

func resampleVertical(src *rgbImage, outH int, coeffs []coefficient) *rgbImage {
	dst := &rgbImage{w: src.w, h: outH, pix: make([]uint8, src.w*outH*3)}
	for yy := 0; yy < outH; yy++ {
		c := coeffs[yy]
		outRow := yy * src.w * 3
		for x := 0; x < src.w; x++ {
			s0, s1, s2 := int64(resampleHalf), int64(resampleHalf), int64(resampleHalf)
			for i, k := range c.k {
				base := ((c.xmin+i)*src.w + x) * 3
				s0 += int64(src.pix[base]) * int64(k)
				s1 += int64(src.pix[base+1]) * int64(k)
				s2 += int64(src.pix[base+2]) * int64(k)
			}
			out := outRow + x*3
			dst.pix[out] = clip8(s0)
			dst.pix[out+1] = clip8(s1)
			dst.pix[out+2] = clip8(s2)
		}
	}
	return dst
}

// resizeRGB matches Pillow's LANCZOS resize for an RGB image.
func resizeRGB(src *rgbImage, dstW, dstH int) *rgbImage {
	needH := dstW != src.w
	needV := dstH != src.h
	if !needH && !needV {
		return src
	}
	horizontalFirst := !((src.h-dstH) > 0 && (src.h-dstH) > (src.w-dstW)*2)
	var coeffsH, coeffsV []coefficient
	if needH {
		coeffsH = resampleCoeffs(src.w, dstW)
	}
	if needV {
		coeffsV = resampleCoeffs(src.h, dstH)
	}
	cur := src
	if horizontalFirst {
		if needH {
			cur = resampleHorizontal(cur, dstW, coeffsH)
		}
		if needV {
			cur = resampleVertical(cur, dstH, coeffsV)
		}
	} else {
		if needV {
			cur = resampleVertical(cur, dstH, coeffsV)
		}
		if needH {
			cur = resampleHorizontal(cur, dstW, coeffsH)
		}
	}
	return cur
}

// preprocess decodes, resizes to height 64 (Pillow LANCZOS), converts to
// grayscale (Pillow L24) and normalizes to [0,1].
func preprocess(data []byte) ([]float32, int, int, error) {
	src, err := decodeRGB(data)
	if err != nil {
		return nil, 0, 0, err
	}
	dstW := int(float64(src.w) * (float64(ocrHeight) / float64(src.h)))
	if dstW < 1 {
		dstW = 1
	}
	img := resizeRGB(src, dstW, ocrHeight)
	gray := make([]float32, img.w*img.h)
	for i := 0; i < len(gray); i++ {
		r := int32(img.pix[i*3])
		g := int32(img.pix[i*3+1])
		b := int32(img.pix[i*3+2])
		l := (r*19595 + g*38470 + b*7471 + 0x8000) >> 16
		gray[i] = float32(l) / 255
	}
	return gray, img.w, img.h, nil
}
