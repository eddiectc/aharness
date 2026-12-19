package tools

import (
	"bytes"
	stdimage "image"
	"strings"
	"testing"
)

// FuzzGenerateImageResponse covers the provider response trust boundary:
// arbitrary bytes are decoded as an images envelope, base64-decoded, and
// validated as images. The contract is no panic, no key leak in an error, and
// at most the requested number of bounded, decodable images.
func FuzzGenerateImageResponse(f *testing.F) {
	valid := []byte(imageEnvelope(solidPNGBytes()))
	f.Add(valid)
	f.Add([]byte(`{"data":[{"b64_json":"***"}]}`))
	f.Add([]byte(`{"data":[{"url":"https://example.com/a.png"}]}`))
	f.Add([]byte(`{"data":[]}`))
	f.Add([]byte(`{"error":{"message":"fuzz-key rejected"}}`))
	f.Add([]byte(`{"data":[{"b64_json":"data:image/png;base64,` + "not-base64" + `"}]}`))
	f.Add([]byte(`{`))
	f.Add([]byte{})

	const key = "fuzz-key"
	tool := &imageGenerationTool{key: key}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 256<<10 {
			t.Skip("input exceeds the fuzz budget")
		}
		images, err := tool.decodeImages(data, maxImageGenCount)
		if err != nil {
			if strings.Contains(err.Error(), key) {
				t.Fatalf("error leaked the provider key: %q", err.Error())
			}
			if len(images) != 0 {
				t.Fatalf("decodeImages returned images with an error")
			}
			return
		}
		if len(images) > maxImageGenCount {
			t.Fatalf("returned %d images, cap %d", len(images), maxImageGenCount)
		}
		for _, img := range images {
			if len(img.Data) == 0 || len(img.Data) > maxReadFileBytes {
				t.Fatalf("image is %d bytes, cap %d", len(img.Data), maxReadFileBytes)
			}
			if img.MediaType != "image/png" && img.MediaType != "image/jpeg" {
				t.Fatalf("image media type = %q", img.MediaType)
			}
			decoded, _, err := stdimage.Decode(bytes.NewReader(img.Data))
			if err != nil {
				t.Fatalf("returned image does not decode: %v", err)
			}
			if b := decoded.Bounds(); b.Dx() != img.Width || b.Dy() != img.Height {
				t.Fatalf("returned image decodes to %dx%d, recorded %dx%d", b.Dx(), b.Dy(), img.Width, img.Height)
			}
		}
	})
}
