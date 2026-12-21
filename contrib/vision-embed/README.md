# vision-embed

The macOS helper behind Mezzenger's `search_by_image`. It turns a photo into a feature vector and a perceptual hash with Apple Vision, on this machine, with no model to download. It needs macOS and the Xcode Command Line Tools.

Install it, then start Mezzenger with `MEZZENGER_VISUAL_INDEX=local`. [wazap](https://github.com/razvangirgiz/wazap) uses the same helper.

## Features
- EXIF-aware bounded image decoding (`CGImageSourceCreateThumbnailAtIndex`, max 1024px side).
- 64-bit horizontal difference hash (`dhash64`), plus optional 8-way dihedral symmetry hashes (`--rotations`) for rotated or mirrored query photos.
- `VNGenerateImageFeaturePrintRequest` revision 2 (768-dim visual embedding), quantized to peak-scaled signed `int8` (768 bytes, base64-encoded).
- `VNRecognizeAnimalsRequest` foreground animal detection + padded animal crop FeaturePrint (`animal_vec`), improving cross-angle matching for animals in different scenes.
- Streaming `--stdin` (newline) and `--stdin0` (NUL-delimited, safe for spaces/newlines in filenames) JSONL batch modes with per-image `autoreleasepool` so indexing thousands of photos stays fast (~25-40 ms/image warm) and flat in memory.
- White-background alpha compositing for transparent PNGs, pre-decode size/dimension bomb guards (50 MB / 100 MP), and clean `SIGPIPE` handling.

## Usage

```sh
make build
make install   # installs to ~/.local/bin/vision-embed
make test

vision-embed info
vision-embed extract --rotations -- /path/to/query.jpg
printf '/a.jpg\0/b.jpg\0' | vision-embed extract --stdin0
```
