package tools

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	stdimage "image"
	"image/jpeg"
	"image/png"
	"testing"
)

// FuzzNormalizeImage covers the image trust boundary: arbitrary bytes are
// sniffed, header-decoded, and possibly fully decoded. The contract is that it
// never panics and either returns an error or a bounded image.
func FuzzNormalizeImage(f *testing.F) {
	f.Add([]byte("\x89PNG\r\n\x1a\n"))
	f.Add([]byte("\xff\xd8\xff\xe0"))
	f.Add([]byte("GIF89a"))
	f.Add([]byte("RIFF\x00\x00\x00\x00WEBP"))
	f.Add(solidPNGBytes())
	f.Add(solidJPEGBytes())
	f.Add(mismatchedPNGBytes())

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip("input exceeds the fuzz budget")
		}
		img, err := normalizeImageBytes("fuzz", data, "")
		if err != nil {
			if len(img.Data) != 0 {
				t.Fatalf("normalizeImageBytes returned data with an error")
			}
			return
		}
		if len(img.Data) > MaxImageBytes {
			t.Fatalf("delivered %d bytes, cap %d", len(img.Data), MaxImageBytes)
		}
		if img.Width <= 0 || img.Height <= 0 {
			t.Fatalf("delivered %dx%d", img.Width, img.Height)
		}
		if img.MediaType != "image/png" && img.MediaType != "image/jpeg" {
			t.Fatalf("delivered unsupported media type %q", img.MediaType)
		}
		// A returned image is always recordable: it must survive the full
		// decode a provider performs, at the delivered dimensions.
		decoded, _, err := stdimage.Decode(bytes.NewReader(img.Data))
		if err != nil {
			t.Fatalf("delivered image does not decode: %v", err)
		}
		if b := decoded.Bounds(); b.Dx() != img.Width || b.Dy() != img.Height {
			t.Fatalf("delivered image decodes to %dx%d, recorded %dx%d", b.Dx(), b.Dy(), img.Width, img.Height)
		}
	})
}

// solidPNGBytes and solidJPEGBytes provide deterministic seeds without a
// testing.T, so the fuzz target can use them.
func solidPNGBytes() []byte {
	img := stdimage.NewRGBA(stdimage.Rect(0, 0, 16, 16))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func solidJPEGBytes() []byte {
	img := stdimage.NewRGBA(stdimage.Rect(0, 0, 16, 16))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// mismatchedPNGBytes rewrites the seed PNG's IHDR color type between 2 and 6
// (CRC fixed), the header-valid but undecodable shape the fix targets.
func mismatchedPNGBytes() []byte {
	out := append([]byte(nil), solidPNGBytes()...)
	out[25] ^= 4
	binary.BigEndian.PutUint32(out[29:33], crc32.ChecksumIEEE(out[12:29]))
	return out
}
