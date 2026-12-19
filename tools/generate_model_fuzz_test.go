package tools

import (
	"encoding/base64"
	"strings"
	"testing"
)

// FuzzGenerateModelResponse covers the provider response trust boundary:
// arbitrary bytes are decoded as a 3D model envelope, base64-decoded, and
// validated as a GLB. The contract is no panic, no key leak in an error, and at
// most one bounded GLB that validates.
func FuzzGenerateModelResponse(f *testing.F) {
	valid := []byte(modelEnvelope(minimalGLBBytes()))
	f.Add(valid)
	f.Add([]byte(`{"data":[{"b64_glb":"***"}]}`))
	f.Add([]byte(`{"data":[{"url":"https://example.com/a.glb"}]}`))
	f.Add([]byte(`{"data":[]}`))
	f.Add([]byte(`{"error":{"message":"fuzz-key rejected"}}`))
	f.Add([]byte(`{"data":[{"b64_glb":"data:model/gltf-binary;base64,` + "not-base64" + `"}]}`))
	f.Add([]byte(`{"data":[{"b64_glb":"` + base64.StdEncoding.EncodeToString([]byte("not a glb")) + `"}]}`))
	f.Add([]byte(`{`))
	f.Add([]byte{})

	const key = "fuzz-key"
	tool := &modelGenerationTool{key: key}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 256<<10 {
			t.Skip("input exceeds the fuzz budget")
		}
		raw, err := tool.decodeModel(data)
		if err != nil {
			if strings.Contains(err.Error(), key) {
				t.Fatalf("error leaked the provider key: %q", err.Error())
			}
			if len(raw) != 0 {
				t.Fatalf("decodeModel returned data with an error")
			}
			return
		}
		if len(raw) == 0 || len(raw) > maxModelGenGLBBytes {
			t.Fatalf("model is %d bytes, cap %d", len(raw), maxModelGenGLBBytes)
		}
		if err := validateGLB(raw); err != nil {
			t.Fatalf("returned model does not validate: %v", err)
		}
	})
}
