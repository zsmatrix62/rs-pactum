package ocr

import (
	"context"
	"fmt"
	"math"
	"sync"
)

func parallelFor(ctx context.Context, n, workers int, fn func(start, end int)) {
	if n <= 0 {
		return
	}
	if workers <= 1 || n < workers*4 {
		fn(0, n)
		return
	}
	chunk := (n + workers - 1) / workers
	var wg sync.WaitGroup
	for start := 0; start < n; start += chunk {
		end := start + chunk
		if end > n {
			end = n
		}
		wg.Add(1)
		go func(s, e int) {
			defer wg.Done()
			if ctx.Err() != nil {
				return
			}
			fn(s, e)
		}(start, end)
	}
	wg.Wait()
}

func (m *model) conv(ctx context.Context, x []float32, inH, inW int, l *convLayer, workers int) ([]float32, int, int) {
	outH := (inH+2*l.pad-l.k)/l.stride + 1
	outW := (inW+2*l.pad-l.k)/l.stride + 1
	out := make([]float32, l.outCh*outH*outW)
	kk := l.k * l.k
	parallelFor(ctx, l.outCh, workers, func(ocStart, ocEnd int) {
		for oc := ocStart; oc < ocEnd; oc++ {
			ob := out[oc*outH*outW : (oc+1)*outH*outW]
			bias := l.bias[oc]
			for i := range ob {
				ob[i] = bias
			}
			for ic := 0; ic < l.inCh; ic++ {
				inBase := ic * inH * inW
				wBase := (oc*l.inCh + ic) * kk
				for ky := 0; ky < l.k; ky++ {
					oyOff := ky - l.pad
					oyStart := 0
					if oyOff < 0 {
						oyStart = (-oyOff + l.stride - 1) / l.stride
					}
					oyEnd := outH
					if max := (inH - 1 - oyOff) / l.stride; max+1 < oyEnd {
						oyEnd = max + 1
					}
					if oyStart >= oyEnd {
						continue
					}
					for kx := 0; kx < l.k; kx++ {
						wv := l.w[wBase+ky*l.k+kx]
						if wv == 0 {
							continue
						}
						oxOff := kx - l.pad
						oxStart := 0
						if oxOff < 0 {
							oxStart = (-oxOff + l.stride - 1) / l.stride
						}
						oxEnd := outW
						if max := (inW - 1 - oxOff) / l.stride; max+1 < oxEnd {
							oxEnd = max + 1
						}
						if oxStart >= oxEnd {
							continue
						}
						for oy := oyStart; oy < oyEnd; oy++ {
							iy := oy*l.stride + oyOff
							inRow := inBase + iy*inW
							outRow := oy * outW
							if l.stride == 1 {
								inSlice := x[inRow+oxStart+oxOff : inRow+oxEnd+oxOff]
								outSlice := ob[outRow+oxStart : outRow+oxEnd]
								for i := range outSlice {
									outSlice[i] += wv * inSlice[i]
								}
							} else {
								for ox := oxStart; ox < oxEnd; ox++ {
									ob[outRow+ox] += wv * x[inRow+ox*l.stride+oxOff]
								}
							}
						}
					}
				}
			}
		}
	})
	return out, outH, outW
}

func swish(x []float32) {
	for i, v := range x {
		s := float32(1 / (1 + math.Exp(-float64(v))))
		x[i] = v * s
	}
}

func addInto(dst, src []float32) {
	for i := range dst {
		dst[i] += src[i]
	}
}

func sigmoid(x float32) float32 {
	if x >= 0 {
		return 1 / (1 + float32(math.Exp(float64(-x))))
	}
	e := float32(math.Exp(float64(x)))
	return e / (1 + e)
}

func (m *model) lstm(ctx context.Context, seq []float32, seqLen int) ([]float32, error) {
	feat := make([]float32, seqLen*2*lstmHidden)
	for d := 0; d < lstmDirs; d++ {
		w := m.lstmW[d]
		r := m.lstmR[d]
		b := m.lstmB[d]
		h := make([]float32, lstmHidden)
		c := make([]float32, lstmHidden)
		gates := make([]float32, lstmGates)
		for step := 0; step < seqLen; step++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			t := step
			if d == 1 {
				t = seqLen - 1 - step
			}
			for j := 0; j < lstmGates; j++ {
				gates[j] = b[j] + b[lstmGates+j]
			}
			xRow := seq[t*lstmInput : (t+1)*lstmInput]
			for i, xi := range xRow {
				if xi == 0 {
					continue
				}
				wr := w[i*lstmGates : (i+1)*lstmGates]
				for j := range gates {
					gates[j] += xi * wr[j]
				}
			}
			for i, hi := range h {
				if hi == 0 {
					continue
				}
				rr := r[i*lstmGates : (i+1)*lstmGates]
				for j := range gates {
					gates[j] += hi * rr[j]
				}
			}
			outBase := t*2*lstmHidden + d*lstmHidden
			for j := 0; j < lstmHidden; j++ {
				iGate := sigmoid(gates[j])
				oGate := sigmoid(gates[lstmHidden+j])
				fGate := sigmoid(gates[2*lstmHidden+j])
				cBar := float32(math.Tanh(float64(gates[3*lstmHidden+j])))
				c[j] = fGate*c[j] + iGate*cBar
				h[j] = oGate * float32(math.Tanh(float64(c[j])))
				feat[outBase+j] = h[j]
			}
		}
	}
	return feat, nil
}

func (m *model) classify(feat []float32, seqLen int) string {
	cols := len(m.classes)
	logits := make([]float32, cols)
	out := make([]byte, 0, 8)
	prev := -1
	for t := 0; t < seqLen; t++ {
		copy(logits, m.clsB)
		row := feat[t*1024 : (t+1)*1024]
		for i, fi := range row {
			if fi == 0 {
				continue
			}
			wr := m.clsW[i*cols : (i+1)*cols]
			for c := 0; c < cols; c++ {
				logits[c] += fi * wr[c]
			}
		}
		best := 0
		for c := 1; c < cols; c++ {
			if logits[c] > logits[best] {
				best = c
			}
		}
		if best != prev && best != 0 {
			cls := m.classes[best]
			if len(cls) == 1 {
				out = append(out, cls[0])
			}
		}
		prev = best
	}
	return string(out)
}

func (m *model) recognize(ctx context.Context, gray []float32, width, height, workers int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	x := gray
	w, h := width, height
	x, h, w = m.conv(ctx, x, h, w, &m.convs[0], workers)
	swish(x)
	block := func(dw, pw int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		d, dh, dwW := m.conv(ctx, x, h, w, &m.convs[dw], workers)
		swish(d)
		y, yh, yw := m.conv(ctx, d, dh, dwW, &m.convs[pw], workers)
		addInto(x, y)
		h, w = yh, yw
		return ctx.Err()
	}
	transition := func(dw, pw int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		d, dh, dwW := m.conv(ctx, x, h, w, &m.convs[dw], workers)
		swish(d)
		x, h, w = m.conv(ctx, d, dh, dwW, &m.convs[pw], workers)
		return ctx.Err()
	}
	for _, step := range []struct {
		dw, pw int
		trans  bool
	}{{1, 2, false}, {3, 4, false}, {5, 6, true}, {7, 8, false}, {9, 10, false}, {11, 12, false}, {13, 14, true}, {15, 16, false}, {17, 18, false}, {19, 20, false}} {
		var err error
		if step.trans {
			err = transition(step.dw, step.pw)
		} else {
			err = block(step.dw, step.pw)
		}
		if err != nil {
			return "", err
		}
	}
	const featH = 8
	if h != featH {
		return "", fmt.Errorf("unexpected feature height %d", h)
	}
	seqLen := w
	seq := make([]float32, seqLen*lstmInput)
	for t := 0; t < seqLen; t++ {
		base := t * lstmInput
		for c := 0; c < 64; c++ {
			for yy := 0; yy < featH; yy++ {
				seq[base+c*featH+yy] = x[(c*featH+yy)*seqLen+t]
			}
		}
	}
	feat, err := m.lstm(ctx, seq, seqLen)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return m.classify(feat, seqLen), nil
}
