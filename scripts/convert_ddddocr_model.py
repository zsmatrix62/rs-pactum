#!/usr/bin/env python3
"""Convert ddddocr common_old.onnx into the compact in-process Go OCR model.

The Go solver only needs the numeric captcha alphabet (blank + 0-9). Weight
quantization metadata is preserved so Go can dequantize exactly the same
weights as the reference ONNX graph.
"""
import argparse
import json
import struct
import zlib

import numpy as np
import onnx
from onnx import numpy_helper

CONVS = [
    ("391", "392"), ("394", "395"), ("397", "398"), ("400", "401"),
    ("403", "404"), ("406", "407"), ("409", "410"), ("412", "413"),
    ("415", "416"), ("418", "419"), ("421", "422"), ("424", "425"),
    ("427", "428"), ("430", "431"), ("433", "434"), ("436", "437"),
    ("439", "440"), ("442", "443"), ("445", "446"), ("448", "449"),
    ("451", "452"),
]
CONV_META = [
    # out, in, k, stride, pad
    (24, 1, 3, 2, 1), (24, 24, 3, 1, 1), (24, 24, 1, 1, 0),
    (24, 24, 3, 1, 1), (24, 24, 1, 1, 0), (96, 24, 3, 2, 1),
    (48, 96, 1, 1, 0), (192, 48, 3, 1, 1), (48, 192, 1, 1, 0),
    (192, 48, 3, 1, 1), (48, 192, 1, 1, 0), (192, 48, 3, 1, 1),
    (48, 192, 1, 1, 0), (192, 48, 3, 2, 1), (64, 192, 1, 1, 0),
    (256, 64, 3, 1, 1), (64, 256, 1, 1, 0), (256, 64, 3, 1, 1),
    (64, 256, 1, 1, 0), (256, 64, 3, 1, 1), (64, 256, 1, 1, 0),
]


def u32(v):
    return struct.pack("<I", v)


def f32(v):
    return struct.pack("<f", float(v))


def assert_meta(q, meta, label):
    out_ch, in_ch, k, stride, pad = meta
    if q.shape != (out_ch, in_ch, k, k):
        raise SystemExit(f"{label}: unexpected weight shape {q.shape}")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--model", required=True)
    ap.add_argument("--charset", required=True)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()

    model = onnx.load(args.model)
    inits = {i.name: numpy_helper.to_array(i) for i in model.graph.initializer}
    charset = json.load(open(args.charset, encoding="utf-8"))["charset"]
    if charset[0] != "":
        raise SystemExit("charset[0] must be the CTC blank")
    digit_idx = {c: charset.index(c) for c in "0123456789"}

    buf = bytearray()
    buf += b"PCTMOCR1"
    # classes: blank + '0'..'9'
    classes = [""] + list("0123456789")
    buf += u32(len(classes))
    for c in classes:
        raw = c.encode("utf-8")
        buf += u32(len(raw)) + raw

    buf += u32(len(CONVS))
    for (wname, bname), meta, label in zip(CONVS, CONV_META, [f"conv{i}" for i in range(len(CONVS))]):
        q = inits[wname + "_quantized"]
        scale = float(np.ravel(inits[wname + "_scale"])[0])
        zp = int(np.ravel(inits[wname + "_zero_point"])[0])
        bias = inits[bname]
        assert_meta(q, meta, label)
        if q.dtype != np.uint8 or bias.dtype != np.float32 or bias.shape != (meta[0],):
            raise SystemExit(f"{label}: unexpected dtype/bias")
        out_ch, in_ch, k, stride, pad = meta
        buf += struct.pack("<IIIIIif", out_ch, in_ch, k, stride, pad, zp, scale)
        buf += q.astype(np.uint8).tobytes()
        buf += bias.astype("<f4").tobytes()

    # DynamicQuantizeLSTM weights: [2, input=512, 4*hidden=2048] / R same / bias [2, 8*hidden]
    for wname in ("359", "360"):
        q = inits[wname + "_quantized"]
        if q.dtype != np.int8 or q.shape != (2, 512, 2048):
            raise SystemExit(f"{wname}: unexpected LSTM weight")
        buf += u32(2) + u32(512) + u32(512)
        buf += q.astype(np.int8).tobytes()
        for d in range(2):
            buf += f32(np.ravel(inits[wname + "_scale"])[d])
            buf += struct.pack("<i", int(np.ravel(inits[wname + "_zero_point"])[d]))
    bias = inits["358"]
    if bias.dtype != np.float32 or bias.shape != (2, 4096):
        raise SystemExit("unexpected LSTM bias")
    buf += bias.astype("<f4").tobytes()

    # Classifier: original [1024, 8210], restrict to blank + digit columns.
    cls_q = inits["135_quantized"]
    cls_b = inits["136"]
    cls_scale = float(np.ravel(inits["135_scale"])[0])
    cls_zp = int(np.ravel(inits["135_zero_point"])[0])
    if cls_q.dtype != np.uint8 or cls_q.shape[1] != len(charset):
        raise SystemExit("unexpected classifier weight")
    cols = [0] + [digit_idx[c] for c in "0123456789"]
    sub = cls_q[:, cols]
    sub_b = cls_b[cols]
    buf += u32(sub.shape[0]) + u32(sub.shape[1])
    buf += struct.pack("<if", cls_zp, cls_scale)
    buf += sub.astype(np.uint8).tobytes()
    buf += sub_b.astype("<f4").tobytes()

    buf += struct.pack("<I", zlib.crc32(buf) & 0xFFFFFFFF)
    with open(args.out, "wb") as f:
        f.write(buf)
    print(f"wrote {args.out}: {len(buf)} bytes, classes={classes}")


if __name__ == "__main__":
    main()
