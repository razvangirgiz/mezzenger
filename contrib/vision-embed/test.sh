#!/usr/bin/env bash
set -euo pipefail

BIN="${1:-./vision-embed}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

python3 - "$BIN" "$TMP" <<'PY'
import base64
import json
import math
import os
import shutil
import struct
import subprocess
import sys

bin_path, tmp_dir = os.path.abspath(sys.argv[1]), sys.argv[2]

def run(*args, stdin_text=None):
    p = subprocess.run(
        [bin_path, *args],
        input=stdin_text,
        text=True,
        capture_output=True,
    )
    return p

def hamming(h1, h2):
    return (int(h1, 16) ^ int(h2, 16)).bit_count()

def cos_i8(b1, b2):
    v1 = struct.unpack(f"{len(b1)}b", b1)
    v2 = struct.unpack(f"{len(b2)}b", b2)
    dot = sum(a * b for a, b in zip(v1, v2))
    n1 = sum(a * a for a in v1)
    n2 = sum(b * b for b in v2)
    if n1 == 0 or n2 == 0:
        return 0.0
    return dot / math.sqrt(n1 * n2)

# 1. info command
res = run("info")
assert res.returncode == 0, res.stderr
info = json.loads(res.stdout)
assert info["backend"] == "apple-vision", info
assert info["model"] == "apple-vision-fp2", info
assert info["dims"] == 768, info
assert info["quant"] == "int8", info
assert info["phash"] == "dhash64", info
assert info["animals"] is True, info
print("[PASS] info:", info)

# 2. missing, directory & corrupt file handling
bad = os.path.join(tmp_dir, "corrupt.jpg")
with open(bad, "wb") as f:
    f.write(b"not a real jpeg")
missing = os.path.join(tmp_dir, "does-not-exist.jpg")
res = run("extract", "--", bad, missing, tmp_dir)
assert res.returncode == 0, res.stderr
rows = [json.loads(line) for line in res.stdout.strip().splitlines()]
assert len(rows) == 3
assert rows[0]["ok"] is False and rows[0]["error"]
assert rows[1]["ok"] is False and rows[1]["error"]
assert rows[2]["ok"] is False and "regular" in rows[2]["error"], rows[2]
print("[PASS] error handling on corrupt/missing/directory inputs")

# 2b. Transparent PNG with black pattern on transparent alpha must NOT collapse dhash to 0
import zlib
def write_rgba_png(path, w, h, pixel_fn):
    def chunk(tag, data):
        return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", zlib.crc32(tag + data) & 0xFFFFFFFF)
    raw = bytearray()
    for y in range(h):
        raw.append(0)
        for x in range(w):
            raw.extend(pixel_fn(x, y))
    ihdr = struct.pack(">IIBBBBB", w, h, 8, 6, 0, 0, 0)
    with open(path, "wb") as f:
        f.write(b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", ihdr) + chunk(b"IDAT", zlib.compress(bytes(raw))) + chunk(b"IEND", b""))

trans_png = os.path.join(tmp_dir, "transparent_black.png")
# Left half transparent (should composite to white 255), right half opaque black (0):
# white -> black transition produces 1-bits in dhash; without white fill both halves would be 0.
write_rgba_png(trans_png, 64, 64, lambda x, y: (0, 0, 0, 0) if x < 32 else (0, 0, 0, 255))
t_res = run("extract", "--", trans_png)
assert t_res.returncode == 0, t_res.stderr
t_row = json.loads(t_res.stdout.strip())
assert t_row["ok"] is True and t_row["dhash"] != "0000000000000000", t_row
print("[PASS] transparent PNG composited on white:", t_row["dhash"])

# 2c. --stdin0 handles spaces, newlines, and leading dashes in filenames safely
nl_path = os.path.join(tmp_dir, "with\nnewline .png")
dash_path = os.path.join(tmp_dir, "-leading-dash.png")
shutil.copy2(trans_png, nl_path)
shutil.copy2(trans_png, dash_path)
p0 = subprocess.run(
    [bin_path, "extract", "--stdin0"],
    input=(nl_path + "\0" + dash_path + "\0").encode("utf-8"),
    capture_output=True,
)
assert p0.returncode == 0, p0.stderr
rows0 = [json.loads(line) for line in p0.stdout.decode("utf-8").strip().splitlines()]
assert len(rows0) == 2 and rows0[0]["path"] == nl_path and rows0[0]["ok"] is True, rows0
assert rows0[1]["path"] == dash_path and rows0[1]["ok"] is True, rows0
# Also verify `--` protects a relative leading-dash filename
p_dash = subprocess.run([bin_path, "extract", "--rotations", "--", "-leading-dash.png"], cwd=tmp_dir, capture_output=True, text=True)
assert p_dash.returncode == 0 and json.loads(p_dash.stdout.strip())["ok"] is True, p_dash.stderr
print("[PASS] --stdin0 newline/space safety and `--` flag separator")

# 3. Synthetic real-photo transforms using macOS sips (resize, recompress, rotate 90/180/270, flip)
# on a photo of a dog or a cat: VISION_EMBED_SAMPLE=/path/to/photo.jpg make test
sample = os.environ.get("VISION_EMBED_SAMPLE", "")
if not os.path.exists(sample):
    print("[SKIP] photo transforms: set VISION_EMBED_SAMPLE to a photo of a dog or a cat")
    sys.exit(0)

orig = os.path.join(tmp_dir, "orig.jpg")
shutil.copy2(sample, orig)

variants = {}
for name, sips_args in [
    ("resized_768", ["-Z", "768", "-s", "formatOptions", "75"]),
    ("resized_320", ["-Z", "320", "-s", "formatOptions", "50"]),
    ("recompressed_q30", ["-s", "formatOptions", "30"]),
    ("rot90", ["-r", "90"]),
    ("rot180", ["-r", "180"]),
    ("rot270", ["-r", "270"]),
    ("flip_h", ["-f", "horizontal"]),
    ("flip_v", ["-f", "vertical"]),
]:
    out_p = os.path.join(tmp_dir, f"{name}.jpg")
    subprocess.run(["sips", *sips_args, orig, "--out", out_p], check=True, capture_output=True)
    variants[name] = out_p

# Batch extract via --stdin
all_paths = [orig, *variants.values()]
res = run("extract", "--stdin", stdin_text="\n".join(all_paths) + "\n")
assert res.returncode == 0, res.stderr
by_path = {}
for line in res.stdout.strip().splitlines():
    row = json.loads(line)
    assert row["ok"] is True, row
    assert row["dims"] == 768
    assert len(base64.b64decode(row["vec"])) == 768
    by_path[row["path"]] = row

orig_row = by_path[orig]
assert orig_row["animal_label"] in ("Dog", "Cat"), orig_row
assert orig_row["animal_vec"], "expected animal_vec on dog photo"
orig_vec = base64.b64decode(orig_row["vec"])
orig_avec = base64.b64decode(orig_row["animal_vec"])

# Check resized & recompressed direct match
for name, min_cos in [("resized_768", 0.96), ("recompressed_q30", 0.94), ("resized_320", 0.75)]:
    r = by_path[variants[name]]
    h = hamming(orig_row["dhash"], r["dhash"])
    c = cos_i8(orig_vec, base64.b64decode(r["vec"]))
    ac = cos_i8(orig_avec, base64.b64decode(r["animal_vec"]))
    print(f"  {name:18s}: hamming={h:2d} full_cos={c:.4f} animal_cos={ac:.4f}")
    assert h <= 4, f"{name} hamming too high: {h}"
    assert c >= min_cos, f"{name} cos too low: {c} < {min_cos}"

# Check rotated/flipped queries WITH --rotations match orig dhash!
for name in ["rot90", "rot180", "rot270", "flip_h", "flip_v"]:
    q_res = run("extract", "--rotations", variants[name])
    assert q_res.returncode == 0, q_res.stderr
    q_row = json.loads(q_res.stdout.strip())
    assert q_row["ok"] is True and q_row["dhash_rot"]
    min_h = min(hamming(orig_row["dhash"], dh) for dh in q_row["dhash_rot"])
    print(f"  {name:18s}: min_dihedral_hamming={min_h:2d} (rot_hashes={len(q_row['dhash_rot'])})")
    assert min_h <= 8, f"{name} min dihedral hamming too high: {min_h}"

print("[PASS] all transforms, batch --stdin, animal detection, and dihedral rotations verified!")
PY
