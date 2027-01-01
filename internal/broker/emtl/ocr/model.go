package ocr

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
)

//go:embed model.bin
var modelBytes []byte

const (
	convCount  = 21
	lstmDirs   = 2
	lstmInput  = 512
	lstmHidden = 512
	lstmGates  = 4 * lstmHidden
)

type convLayer struct {
	outCh, inCh, k, stride, pad int
	w                           []float32
	bias                        []float32
}

type model struct {
	classes []string
	convs   [convCount]convLayer
	lstmW   [lstmDirs][]float32 // [input][4*hidden]
	lstmR   [lstmDirs][]float32 // [hidden][4*hidden]
	lstmB   [lstmDirs][]float32 // [8*hidden] = concat(Wb,Rb)
	clsW    []float32           // [1024][classes]
	clsB    []float32
}

type reader struct {
	b []byte
	p int
}

func (r *reader) take(n int) ([]byte, error) {
	if n < 0 || r.p+n > len(r.b) {
		return nil, errors.New("model data truncated")
	}
	out := r.b[r.p : r.p+n]
	r.p += n
	return out, nil
}

func (r *reader) u32() (uint32, error) {
	b, err := r.take(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (r *reader) i32() (int32, error) {
	v, err := r.u32()
	return int32(v), err
}

func (r *reader) f32() (float32, error) {
	v, err := r.u32()
	return math.Float32frombits(v), err
}

func (r *reader) f32s(n int) ([]float32, error) {
	out := make([]float32, n)
	for i := range out {
		v, err := r.f32()
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func parseModel(data []byte) (*model, error) {
	if len(data) < 12 {
		return nil, errors.New("ocr model too short")
	}
	payload, crc := data[:len(data)-4], binary.LittleEndian.Uint32(data[len(data)-4:])
	if crc32.ChecksumIEEE(payload) != crc {
		return nil, errors.New("ocr model checksum mismatch")
	}
	if !bytes.Equal(payload[:8], []byte("PCTMOCR1")) {
		return nil, errors.New("ocr model bad magic")
	}
	r := &reader{b: payload, p: 8}
	m := &model{}
	nClasses, err := r.u32()
	if err != nil {
		return nil, err
	}
	if nClasses == 0 || nClasses > 64 {
		return nil, errors.New("ocr model invalid class count")
	}
	m.classes = make([]string, nClasses)
	for i := range m.classes {
		n, err := r.u32()
		if err != nil || n > 4 {
			return nil, errors.New("ocr model invalid class name")
		}
		b, err := r.take(int(n))
		if err != nil {
			return nil, err
		}
		m.classes[i] = string(b)
	}
	nConvs, err := r.u32()
	if err != nil || int(nConvs) != convCount {
		return nil, errors.New("ocr model unexpected conv count")
	}
	for i := 0; i < convCount; i++ {
		vals := make([]uint32, 5)
		for j := range vals {
			if vals[j], err = r.u32(); err != nil {
				return nil, err
			}
		}
		zp, err := r.i32()
		if err != nil {
			return nil, err
		}
		scale, err := r.f32()
		if err != nil {
			return nil, err
		}
		l := convLayer{outCh: int(vals[0]), inCh: int(vals[1]), k: int(vals[2]), stride: int(vals[3]), pad: int(vals[4])}
		if l.outCh <= 0 || l.inCh <= 0 || l.k <= 0 || l.stride <= 0 || l.outCh > 1024 || l.inCh > 1024 || l.k > 7 {
			return nil, fmt.Errorf("ocr model invalid conv %d dimensions", i)
		}
		qn := l.outCh * l.inCh * l.k * l.k
		q, err := r.take(qn)
		if err != nil {
			return nil, err
		}
		l.w = make([]float32, qn)
		for j, v := range q {
			l.w[j] = (float32(v) - float32(zp)) * scale
		}
		if l.bias, err = r.f32s(l.outCh); err != nil {
			return nil, err
		}
		m.convs[i] = l
	}
	for pass := 0; pass < 2; pass++ {
		dirs, err := r.u32()
		if err != nil {
			return nil, err
		}
		inSize, err := r.u32()
		if err != nil {
			return nil, err
		}
		hidden, err := r.u32()
		if err != nil {
			return nil, err
		}
		if int(dirs) != lstmDirs || int(hidden) != lstmHidden || (pass == 0 && int(inSize) != lstmInput) || (pass == 1 && int(inSize) != lstmHidden) {
			return nil, fmt.Errorf("ocr model invalid LSTM %d dimensions", pass)
		}
		qn := lstmDirs * int(inSize) * lstmGates
		q, err := r.take(qn)
		if err != nil {
			return nil, err
		}
		scales := make([]float32, lstmDirs)
		zps := make([]float32, lstmDirs)
		for d := 0; d < lstmDirs; d++ {
			if scales[d], err = r.f32(); err != nil {
				return nil, err
			}
			zp, err := r.i32()
			if err != nil {
				return nil, err
			}
			zps[d] = float32(zp)
		}
		for d := 0; d < lstmDirs; d++ {
			base := d * int(inSize) * lstmGates
			dst := make([]float32, int(inSize)*lstmGates)
			for j := 0; j < len(dst); j++ {
				dst[j] = (float32(int8(q[base+j])) - zps[d]) * scales[d]
			}
			if pass == 0 {
				m.lstmW[d] = dst
			} else {
				m.lstmR[d] = dst
			}
		}
	}
	for d := 0; d < lstmDirs; d++ {
		if m.lstmB[d], err = r.f32s(2 * lstmGates); err != nil {
			return nil, err
		}
	}
	rows, err := r.u32()
	if err != nil {
		return nil, err
	}
	cols, err := r.u32()
	if err != nil {
		return nil, err
	}
	if int(rows) != 1024 || int(cols) != len(m.classes) || cols == 0 || cols > 64 {
		return nil, errors.New("ocr model invalid classifier dimensions")
	}
	clsZP, err := r.i32()
	if err != nil {
		return nil, err
	}
	clsScale, err := r.f32()
	if err != nil {
		return nil, err
	}
	qn := int(rows) * int(cols)
	q, err := r.take(qn)
	if err != nil {
		return nil, err
	}
	m.clsW = make([]float32, qn)
	for j, v := range q {
		m.clsW[j] = (float32(v) - float32(clsZP)) * clsScale
	}
	if m.clsB, err = r.f32s(int(cols)); err != nil {
		return nil, err
	}
	if r.p != len(r.b) {
		return nil, errors.New("ocr model has trailing data")
	}
	return m, nil
}
