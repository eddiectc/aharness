package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func buildGLB(doc string, bin []byte) []byte {
	jsonChunk := []byte(doc)
	for len(jsonChunk)%4 != 0 {
		jsonChunk = append(jsonChunk, ' ')
	}
	binLen := len(bin)
	if pad := (4 - binLen%4) % 4; pad != 0 && binLen > 0 {
		padded := make([]byte, binLen+pad)
		copy(padded, bin)
		bin = padded
		binLen = len(padded)
	}
	total := 12 + 8 + len(jsonChunk)
	if binLen > 0 {
		total += 8 + binLen
	}
	out := make([]byte, 0, total)
	out = binary.LittleEndian.AppendUint32(out, glbMagic)
	out = binary.LittleEndian.AppendUint32(out, glbVersion)
	out = binary.LittleEndian.AppendUint32(out, uint32(total))
	out = binary.LittleEndian.AppendUint32(out, uint32(len(jsonChunk)))
	out = binary.LittleEndian.AppendUint32(out, glbChunkJSON)
	out = append(out, jsonChunk...)
	if binLen > 0 {
		out = binary.LittleEndian.AppendUint32(out, uint32(binLen))
		out = binary.LittleEndian.AppendUint32(out, glbChunkBIN)
		out = append(out, bin...)
	}
	return out
}

func minimalGLBBytes() []byte {
	bin := make([]byte, 36)
	for i, v := range []float32{0, 0, 0, 1, 0, 0, 0, 1, 0} {
		binary.LittleEndian.PutUint32(bin[i*4:], math.Float32bits(v))
	}
	return buildGLB(`{"asset":{"version":"2.0"},"scene":0,"scenes":[{"nodes":[0]}],"nodes":[{"mesh":0}],"meshes":[{"primitives":[{"attributes":{"POSITION":0}}]}],"buffers":[{"byteLength":36}],"bufferViews":[{"buffer":0,"byteOffset":0,"byteLength":36,"target":34962}],"accessors":[{"bufferView":0,"componentType":5126,"count":3,"type":"VEC3","min":[0,0,0],"max":[1,1,0]}]}`, bin)
}

func modelEnvelope(glb []byte) string {
	return fmt.Sprintf(`{"data":[{"b64_glb":%q}]}`, base64.StdEncoding.EncodeToString(glb))
}

func newGenerateModelRegistry(t *testing.T, endpoint string, opts Options) (*Registry, string) {
	t.Helper()
	ws, dir := newTestWorkspace(t)
	opts.UserAgent = "aharness/test"
	opts.ModelGenerationURL = endpoint
	opts.ModelGenerationKey = "test-key"
	opts.ModelGenerationModel = "model-3d"
	return NewRegistry(ws, opts), dir
}

func generateModel(t *testing.T, r *Registry, args string) Result {
	t.Helper()
	return r.Execute(t.Context(), NameGenerateModel, json.RawMessage(args))
}

func modelDetailsOf(t *testing.T, res Result) generateModelDetails {
	t.Helper()
	var details generateModelDetails
	if err := jsonv2.Unmarshal(res.Details, &details); err != nil {
		t.Fatalf("decode details: %v (%s)", err, res.Details)
	}
	return details
}

func TestGenerateModelSavesValidatedGLB(t *testing.T) {
	src := minimalGLBBytes()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/3d/generations" {
			t.Errorf("request = %s %s, want POST /v1/3d/generations", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("authorization = %q, want the configured bearer token", got)
		}
		if got := r.Header.Get("User-Agent"); got != "aharness/test" {
			t.Errorf("user agent = %q", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("content type = %q, want application/json", got)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var req modelGenerationRequest
		if err := jsonv2.Unmarshal(body, &req); err != nil {
			t.Fatalf("decode request: %v (%s)", err, body)
		}
		if req.Model != "model-3d" || req.Prompt != "a wooden crate" || req.ResponseFormat != "b64_glb" {
			t.Errorf("request = %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, modelEnvelope(src))
	}))
	t.Cleanup(server.Close)

	r, dir := newGenerateModelRegistry(t, server.URL+"/v1/", Options{})
	if err := os.MkdirAll(filepath.Join(dir, "art"), 0o755); err != nil {
		t.Fatalf("mkdir art: %v", err)
	}
	res := generateModel(t, r, `{"intent":"make a crate","prompt":"a wooden crate","path":"art/crate.glb"}`)
	if !res.OK {
		t.Fatalf("generate_model failed: code=%s error=%s", res.Code, res.Error)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "art", "crate.glb"))
	if err != nil {
		t.Fatalf("read saved model: %v", err)
	}
	if !bytes.Equal(saved, src) {
		t.Errorf("saved GLB bytes changed")
	}
	sum := sha256.Sum256(src)
	wantSum := hex.EncodeToString(sum[:])
	if !strings.Contains(res.Output, "art/crate.glb") || !strings.Contains(res.Output, "GLB") || !strings.Contains(res.Output, "unrigged") {
		t.Errorf("output = %q, want the path, format, and static-mesh scope", res.Output)
	}
	details := modelDetailsOf(t, res)
	if details.Path != "art/crate.glb" || details.Bytes != len(src) || details.SHA256 != wantSum {
		t.Errorf("details = %+v, want path, %d bytes, sha %s", details, len(src), wantSum)
	}
	if requests.Load() != 1 {
		t.Errorf("provider requests = %d, want 1", requests.Load())
	}
}

func TestGenerateModelReferencesMultipart(t *testing.T) {
	ref1 := solidPNG(t, 16, 16)
	ref2 := solidJPEG(t, 16, 16)
	out := minimalGLBBytes()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/3d/generations" {
			t.Errorf("request = %s %s, want POST /3d/generations", r.Method, r.URL.Path)
		}
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/form-data" {
			t.Fatalf("content type = %q (%v), want multipart/form-data", r.Header.Get("Content-Type"), err)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		fields := map[string]string{}
		var images []string
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("read multipart: %v", err)
			}
			data, err := io.ReadAll(part)
			if err != nil {
				t.Fatalf("read part %q: %v", part.FormName(), err)
			}
			if part.FormName() == "image[]" {
				if !strings.HasPrefix(part.Header.Get("Content-Type"), "image/") {
					t.Errorf("image part content type = %q", part.Header.Get("Content-Type"))
				}
				images = append(images, string(data))
				continue
			}
			fields[part.FormName()] = string(data)
		}
		if fields["model"] != "model-3d" || fields["prompt"] != "a crate from two views" || fields["response_format"] != "b64_glb" {
			t.Errorf("multipart fields = %v", fields)
		}
		if len(images) != 2 || images[0] != string(ref1) || images[1] != string(ref2) {
			t.Errorf("multipart image parts = %d, want the two reference files", len(images))
		}
		_, _ = io.WriteString(w, modelEnvelope(out))
	}))
	t.Cleanup(server.Close)

	r, dir := newGenerateModelRegistry(t, server.URL, Options{})
	if err := os.MkdirAll(filepath.Join(dir, "art"), 0o755); err != nil {
		t.Fatalf("mkdir art: %v", err)
	}
	mustWriteFile(t, dir, "ref1.png", ref1)
	mustWriteFile(t, dir, "ref2.png", ref2)
	res := generateModel(t, r, `{"intent":"make a crate","prompt":"a crate from two views","path":"art/crate.glb","references":["ref1.png","ref2.png"]}`)
	if !res.OK {
		t.Fatalf("generate_model failed: code=%s error=%s", res.Code, res.Error)
	}
	if _, err := os.Stat(filepath.Join(dir, "art", "crate.glb")); err != nil {
		t.Fatalf("crate.glb missing: %v", err)
	}
	if requests.Load() != 1 {
		t.Errorf("provider requests = %d, want 1", requests.Load())
	}
}

func TestGenerateModelReferenceOnlyUsesImageField(t *testing.T) {
	ref := solidPNG(t, 16, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/form-data" {
			t.Fatalf("content type = %q", r.Header.Get("Content-Type"))
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		var field string
		var sawPrompt bool
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("read multipart: %v", err)
			}
			if strings.HasPrefix(part.Header.Get("Content-Type"), "image/") {
				field = part.FormName()
			}
			if part.FormName() == "prompt" {
				sawPrompt = true
			}
		}
		if field != "image" {
			t.Errorf("single reference field = %q, want image", field)
		}
		if sawPrompt {
			t.Errorf("reference-only request sent a prompt field")
		}
		_, _ = io.WriteString(w, modelEnvelope(minimalGLBBytes()))
	}))
	t.Cleanup(server.Close)

	r, dir := newGenerateModelRegistry(t, server.URL, Options{})
	mustWriteFile(t, dir, "ref.png", ref)
	res := generateModel(t, r, `{"intent":"mesh it","path":"crate.glb","references":["ref.png"]}`)
	if !res.OK {
		t.Fatalf("generate_model failed: code=%s error=%s", res.Code, res.Error)
	}
	if _, err := os.Stat(filepath.Join(dir, "crate.glb")); err != nil {
		t.Fatalf("crate.glb missing: %v", err)
	}
}

func TestGenerateModelInvalidBadReference(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, modelEnvelope(minimalGLBBytes()))
	}))
	t.Cleanup(server.Close)
	r, dir := newGenerateModelRegistry(t, server.URL, Options{})
	mustWriteFile(t, dir, "ref.txt", []byte("not an image"))
	res := generateModel(t, r, `{"intent":"mesh it","path":"crate.glb","references":["ref.txt"]}`)
	if res.OK || res.Code != CodeInvalidImage {
		t.Fatalf("result = %+v, want invalid_image", res)
	}
	if requests.Load() != 0 {
		t.Errorf("invalid reference made %d provider request(s)", requests.Load())
	}
}

func TestGenerateModelInvalidArgs(t *testing.T) {
	r := NewRegistry(nil, Options{})
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"missing prompt and references", `{"path":"a.glb"}`, "prompt or references"},
		{"blank prompt", `{"prompt":"  ","path":"a.glb"}`, "prompt or references"},
		{"long prompt", fmt.Sprintf(`{"prompt":%q,"path":"a.glb"}`, strings.Repeat("p", maxModelGenPromptBytes+1)), "prompt"},
		{"missing path", `{"prompt":"x"}`, "path"},
		{"non glb path", `{"prompt":"x","path":"a.obj"}`, ".glb"},
		{"too many references", `{"prompt":"x","path":"a.glb","references":["a","b","c","d","e"]}`, "references"},
		{"empty reference", `{"prompt":"x","path":"a.glb","references":[""]}`, "references"},
		{"unknown member", `{"prompt":"x","path":"a.glb","bogus":true}`, "unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := generateModel(t, r, tc.raw)
			if res.OK || res.Code != CodeInvalidArgs {
				t.Fatalf("result = %+v, want invalid_args", res)
			}
			if !strings.Contains(res.Error, tc.want) {
				t.Errorf("error = %q, want %q", res.Error, tc.want)
			}
		})
	}
}

func TestGenerateModelPathContainment(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, modelEnvelope(minimalGLBBytes()))
	}))
	t.Cleanup(server.Close)

	outside := t.TempDir()
	r, dir := newGenerateModelRegistry(t, server.URL, Options{})
	if err := os.MkdirAll(filepath.Join(dir, "art"), 0o755); err != nil {
		t.Fatalf("mkdir art: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "dir.glb"), 0o755); err != nil {
		t.Fatalf("mkdir dir.glb: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linkdir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	outsideFile := filepath.Join(outside, "target.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "linkfile.glb")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}

	tests := []struct {
		name string
		args string
		code Code
	}{
		{"parent escape", `{"prompt":"x","path":"../escape.glb"}`, CodeOutsideWorkspace},
		{"absolute escape", fmt.Sprintf(`{"prompt":"x","path":%q}`, filepath.Join(outside, "escape.glb")), CodeOutsideWorkspace},
		{"git component", `{"prompt":"x","path":".git/model.glb"}`, CodeGitProtected},
		{"symlink parent", `{"prompt":"x","path":"linkdir/model.glb"}`, CodeOutsideWorkspace},
		{"symlink target", `{"prompt":"x","path":"linkfile.glb"}`, CodeOutsideWorkspace},
		{"existing directory", `{"prompt":"x","path":"dir.glb"}`, CodeInvalidArgs},
		{"missing parent", `{"prompt":"x","path":"missing/model.glb"}`, CodeNotFound},
		{"reference escape", `{"prompt":"x","path":"art/ok.glb","references":["../ref.png"]}`, CodeOutsideWorkspace},
		{"reference git component", `{"prompt":"x","path":"art/ok.glb","references":[".git/config"]}`, CodeGitProtected},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := generateModel(t, r, tc.args)
			if res.OK {
				t.Fatalf("result OK = true, want failure")
			}
			if res.Code != tc.code {
				t.Errorf("code = %s (%s), want %s", res.Code, res.Error, tc.code)
			}
		})
	}
	if requests.Load() != 0 {
		t.Errorf("rejected paths made %d provider request(s), want 0", requests.Load())
	}
	if data, err := os.ReadFile(outsideFile); err != nil || string(data) != "keep" {
		t.Errorf("outside file = %q (%v), want it untouched", data, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "linkfile.glb")); err != nil {
		t.Fatalf("symlink target disappeared: %v", err)
	}
}

func TestGenerateModelProviderErrors(t *testing.T) {
	glb := minimalGLBBytes()
	notGLB := base64.StdEncoding.EncodeToString([]byte("plain text"))
	badVersion := base64.StdEncoding.EncodeToString(buildGLB(`{"asset":{"version":"1.0"}}`, nil))
	externalBuffer := base64.StdEncoding.EncodeToString(buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4,"uri":"/etc/passwd"}]}`, nil))
	tests := []struct {
		name         string
		status       int
		body         string
		wantCode     Code
		wantText     string
		wantNoKey    bool
		wantRedacted bool
		timedOut     bool
	}{
		{
			name:         "http json error redacts key",
			status:       http.StatusBadRequest,
			body:         `{"error":{"message":"bad prompt with test-key"}}`,
			wantCode:     CodeHTTPError,
			wantText:     "bad prompt",
			wantNoKey:    true,
			wantRedacted: true,
		},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{}`, wantCode: CodeHTTPError, wantText: "rejected the configured key"},
		{name: "rate limited", status: http.StatusTooManyRequests, body: `{}`, wantCode: CodeHTTPError, wantText: "rate limiting"},
		{name: "gateway timeout", status: http.StatusGatewayTimeout, body: `{}`, wantCode: CodeTimeout, wantText: "HTTP 504", timedOut: true},
		{name: "invalid json", status: http.StatusOK, body: `{`, wantCode: CodeFetchFailed, wantText: "decode provider response"},
		{name: "truncated json redacts key", status: http.StatusOK, body: `{"echo":"test-key`, wantCode: CodeFetchFailed, wantText: "decode provider response", wantNoKey: true},
		{name: "null error with data", status: http.StatusOK,
			body:     fmt.Sprintf(`{"error":null,"data":[{"b64_glb":%q}]}`, base64.StdEncoding.EncodeToString(glb)),
			wantCode: CodeOK, wantText: "Generated 3D model"},
		{name: "empty error with data", status: http.StatusOK,
			body:     fmt.Sprintf(`{"error":"","data":[{"b64_glb":%q}]}`, base64.StdEncoding.EncodeToString(glb)),
			wantCode: CodeOK, wantText: "Generated 3D model"},
		{name: "false error with data", status: http.StatusOK,
			body:     fmt.Sprintf(`{"error":false,"data":[{"b64_glb":%q}]}`, base64.StdEncoding.EncodeToString(glb)),
			wantCode: CodeOK, wantText: "Generated 3D model"},
		{name: "zero error with data", status: http.StatusOK,
			body:     fmt.Sprintf(`{"error":0,"data":[{"b64_glb":%q}]}`, base64.StdEncoding.EncodeToString(glb)),
			wantCode: CodeOK, wantText: "Generated 3D model"},
		{name: "empty object error with data", status: http.StatusOK,
			body:     fmt.Sprintf(`{"error":{},"data":[{"b64_glb":%q}]}`, base64.StdEncoding.EncodeToString(glb)),
			wantCode: CodeOK, wantText: "Generated 3D model"},
		{name: "null error without data", status: http.StatusOK, body: `{"error":null,"data":[]}`, wantCode: CodeFetchFailed, wantText: "returned no model"},
		{name: "object error", status: http.StatusOK, body: `{"error":{"message":"policy blocked"}}`, wantCode: CodeFetchFailed, wantText: "policy blocked"},
		{name: "key split by control", status: http.StatusOK,
			body:     `{"error":{"message":"bad test-\u0000key"}}`,
			wantCode: CodeFetchFailed, wantText: "bad", wantNoKey: true, wantRedacted: true},
		{name: "no data", status: http.StatusOK, body: `{"data":[]}`, wantCode: CodeFetchFailed, wantText: "returned no model"},
		{name: "url only", status: http.StatusOK, body: `{"data":[{"url":"https://example.com/a.glb"}]}`, wantCode: CodeFetchFailed, wantText: "b64_glb"},
		{name: "invalid base64", status: http.StatusOK, body: `{"data":[{"b64_glb":"***"}]}`, wantCode: CodeFetchFailed, wantText: "base64"},
		{name: "not a glb", status: http.StatusOK, body: fmt.Sprintf(`{"data":[{"b64_glb":%q}]}`, notGLB), wantCode: CodeInvalidModel, wantText: "invalid GLB"},
		{name: "bad glb version", status: http.StatusOK, body: fmt.Sprintf(`{"data":[{"b64_glb":%q}]}`, badVersion), wantCode: CodeInvalidModel, wantText: "asset.version"},
		{name: "external buffer uri", status: http.StatusOK, body: fmt.Sprintf(`{"data":[{"b64_glb":%q}]}`, externalBuffer), wantCode: CodeInvalidModel, wantText: "external URI"},
		{name: "provider error object in 200", status: http.StatusOK, body: `{"error":"content policy"}`, wantCode: CodeFetchFailed, wantText: "content policy"},
		{name: "data url accepted", status: http.StatusOK,
			body:     fmt.Sprintf(`{"data":[{"b64_glb":%q}]}`, "data:model/gltf-binary;base64,"+base64.StdEncoding.EncodeToString(glb)),
			wantCode: CodeOK, wantText: "Generated 3D model"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(server.Close)
			r, _ := newGenerateModelRegistry(t, server.URL, Options{})
			res := generateModel(t, r, `{"intent":"mesh","prompt":"a crate","path":"out.glb"}`)
			if res.Code != tc.wantCode {
				t.Fatalf("code = %s (%s), want %s", res.Code, res.Error, tc.wantCode)
			}
			if tc.wantCode == CodeOK {
				if !res.OK {
					t.Fatalf("OK = false on success code")
				}
				if tc.wantText != "" && !strings.Contains(res.Output, tc.wantText) {
					t.Errorf("output = %q, want %q", res.Output, tc.wantText)
				}
				return
			}
			if res.OK {
				t.Fatalf("OK = true with failure code %s", res.Code)
			}
			if !strings.Contains(res.Error, tc.wantText) {
				t.Errorf("error = %q, want %q", res.Error, tc.wantText)
			}
			if tc.wantNoKey && strings.Contains(res.Error, "test-key") {
				t.Errorf("error leaked the provider key: %q", res.Error)
			}
			if tc.wantRedacted && !strings.Contains(res.Error, "[redacted]") {
				t.Errorf("error = %q, want a redaction marker", res.Error)
			}
			if res.TimedOut != tc.timedOut {
				t.Errorf("TimedOut = %v, want %v", res.TimedOut, tc.timedOut)
			}
		})
	}
}

func TestGenerateModelUnconfigured(t *testing.T) {
	res := generateModel(t, NewRegistry(nil, Options{UserAgent: "aharness/test"}),
		`{"intent":"mesh","prompt":"a crate","path":"a.glb"}`)
	if res.OK || res.Code != CodeUnavailable {
		t.Fatalf("unconfigured result = %+v, want unavailable", res)
	}
	if !strings.Contains(res.Error, "no 3D model provider is configured") {
		t.Errorf("error = %q, want the missing-provider guidance", res.Error)
	}

	partial := NewRegistry(nil, Options{UserAgent: "aharness/test", ModelGenerationURL: "https://example.com/v1"})
	res = generateModel(t, partial, `{"intent":"mesh","prompt":"a crate","path":"a.glb"}`)
	if res.OK || res.Code != CodeUnavailable || !strings.Contains(res.Error, "model") {
		t.Fatalf("partial config result = %+v, want unavailable naming the model", res)
	}

	noAgent := NewRegistry(nil, Options{
		ModelGenerationURL:   "https://example.com/v1",
		ModelGenerationKey:   "k",
		ModelGenerationModel: "m",
	})
	res = generateModel(t, noAgent, `{"intent":"mesh","prompt":"a crate","path":"a.glb"}`)
	if res.OK || res.Code != CodeUnavailable || !strings.Contains(res.Error, "User-Agent") {
		t.Fatalf("missing user agent result = %+v, want unavailable naming User-Agent", res)
	}
}

func TestParseModelGenerationEndpointAndConfig(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"https://api.example.com/v1", "https://api.example.com/v1"},
		{"https://api.example.com/v1/", "https://api.example.com/v1"},
		{"http://127.0.0.1:8080/gw/", "http://127.0.0.1:8080/gw"},
	}
	for _, tc := range valid {
		t.Run("valid "+tc.raw, func(t *testing.T) {
			got, err := ParseModelGenerationEndpoint(tc.raw)
			if err != nil || got != tc.want {
				t.Fatalf("ParseModelGenerationEndpoint(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
			}
		})
	}
	invalid := []string{
		"ftp://example.com/v1",
		"https://",
		"https://user:pass@example.com/v1",
		"https://example.com/v1?key=1",
		"https://example.com/v1#frag",
		"https://example.com/" + strings.Repeat("a", MaxModelGenerationEndpointBytes),
	}
	for _, raw := range invalid {
		t.Run("invalid "+raw, func(t *testing.T) {
			if got, err := ParseModelGenerationEndpoint(raw); err == nil {
				t.Fatalf("ParseModelGenerationEndpoint(%q) = %q, want error", raw, got)
			}
		})
	}
	if err := ValidateModelGenerationConfig("https://example.com/v1", "", "model-a"); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for _, tc := range []struct {
		name     string
		endpoint string
		key      string
		model    string
	}{
		{"missing endpoint", "", "", "model"},
		{"missing model", "https://example.com", "", ""},
		{"blank model", "https://example.com", "", "   "},
		{"control model", "https://example.com", "", "mod\nel"},
		{"long model", "https://example.com", "", strings.Repeat("m", MaxModelGenerationModelBytes+1)},
		{"control key", "https://example.com", "bad\nkey", "model"},
		{"long key", "https://example.com", strings.Repeat("k", MaxModelGenerationKeyBytes+1), "model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateModelGenerationConfig(tc.endpoint, tc.key, tc.model); err == nil {
				t.Fatalf("config %+v accepted", tc)
			}
		})
	}
}

func TestGenerateModelTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	r, _ := newGenerateModelRegistry(t, server.URL, Options{ModelGenerationTimeout: 50 * time.Millisecond})
	res := generateModel(t, r, `{"intent":"mesh","prompt":"a crate","path":"out.glb"}`)
	if res.OK || res.Code != CodeTimeout {
		t.Fatalf("result = %+v, want timeout", res)
	}
	if !res.TimedOut {
		t.Errorf("TimedOut = false, want true")
	}
	if !strings.Contains(res.Error, "timed out after") {
		t.Errorf("error = %q, want the timeout bound", res.Error)
	}
}

func TestGenerateModelProviderRedactsSplitKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad space\nkey here"}}`)
	}))
	t.Cleanup(server.Close)
	ws, _ := newTestWorkspace(t)
	r := NewRegistry(ws, Options{
		UserAgent:            "aharness/test",
		ModelGenerationURL:   server.URL,
		ModelGenerationKey:   "space key",
		ModelGenerationModel: "model-3d",
	})
	res := generateModel(t, r, `{"intent":"mesh","prompt":"a crate","path":"out.glb"}`)
	if res.OK || res.Code != CodeHTTPError {
		t.Fatalf("result = %+v, want http_error", res)
	}
	if strings.Contains(res.Error, "space key") {
		t.Errorf("error leaked the split provider key: %q", res.Error)
	}
	if !strings.Contains(res.Error, "[redacted]") {
		t.Errorf("error = %q, want redaction", res.Error)
	}
}

func TestGenerateModelUnauthorizedWithoutKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	ws, _ := newTestWorkspace(t)
	r := NewRegistry(ws, Options{
		UserAgent:            "aharness/test",
		ModelGenerationURL:   server.URL,
		ModelGenerationModel: "model-3d",
	})
	res := generateModel(t, r, `{"intent":"mesh","prompt":"a crate","path":"out.glb"}`)
	if res.OK || res.Code != CodeHTTPError {
		t.Fatalf("result = %+v, want http_error", res)
	}
	if strings.Contains(res.Error, "configured key") || !strings.Contains(res.Error, "rejected the request") {
		t.Errorf("error = %q, want the no-key rejection wording", res.Error)
	}
}

func TestGenerateModelDoesNotFollowRedirect(t *testing.T) {
	var targetHits atomic.Int32
	var leakedKey atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			leakedKey.Store(true)
		}
		_, _ = io.WriteString(w, modelEnvelope(minimalGLBBytes()))
	}))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/3d/generations", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)
	r, _ := newGenerateModelRegistry(t, redirector.URL, Options{})
	res := generateModel(t, r, `{"intent":"mesh","prompt":"a crate","path":"out.glb"}`)
	if res.OK || res.Code != CodeHTTPError {
		t.Fatalf("result = %+v, want http_error", res)
	}
	if targetHits.Load() != 0 {
		t.Errorf("redirect target received %d request(s), want 0", targetHits.Load())
	}
	if leakedKey.Load() {
		t.Errorf("redirect target received the configured key")
	}
	if strings.Contains(res.Error, "test-key") {
		t.Errorf("error leaked the configured key: %q", res.Error)
	}
}

func TestGenerateModelMidFlightCanceled(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	r, _ := newGenerateModelRegistry(t, server.URL, Options{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan Result, 1)
	go func() {
		done <- r.Execute(ctx, NameGenerateModel, json.RawMessage(`{"intent":"mesh","prompt":"a crate","path":"out.glb"}`))
	}()
	<-started
	cancel()
	res := <-done
	if res.OK || res.Code != CodeCanceled {
		t.Fatalf("result = %+v, want canceled", res)
	}
	if res.TimedOut {
		t.Errorf("TimedOut = true for a parent cancellation")
	}
}

func TestGenerateModelOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		buf := make([]byte, 1<<20)
		for written := 0; written <= maxModelGenResponseBytes; written += len(buf) {
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	r, _ := newGenerateModelRegistry(t, server.URL, Options{})
	res := generateModel(t, r, `{"intent":"mesh","prompt":"a crate","path":"out.glb"}`)
	if res.OK || res.Code != CodeTooLarge {
		t.Fatalf("result = %+v, want too_large", res)
	}
}

func TestGenerateModelCanceled(t *testing.T) {
	r, _ := newGenerateModelRegistry(t, "https://example.com", Options{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res := r.Execute(ctx, NameGenerateModel, json.RawMessage(`{"prompt":"a crate","path":"out.glb"}`))
	if res.OK || res.Code != CodeCanceled {
		t.Fatalf("result = %+v, want canceled", res)
	}
}

func TestGenerateModelInvalidConfigurationFailsClosed(t *testing.T) {
	r := NewRegistry(nil, Options{
		UserAgent:            "aharness/test",
		ModelGenerationURL:   "ftp://example.com",
		ModelGenerationModel: "model-3d",
	})
	res := generateModel(t, r, `{"intent":"mesh","prompt":"a crate","path":"out.glb"}`)
	if res.OK || res.Code != CodeUnavailable {
		t.Fatalf("result = %+v, want unavailable", res)
	}
	if !strings.Contains(res.Error, "invalid provider configuration") {
		t.Errorf("error = %q, want the invalid configuration marker", res.Error)
	}
}

func TestGenerateModelDetailsShape(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, modelEnvelope(minimalGLBBytes()))
	}))
	t.Cleanup(server.Close)
	r, _ := newGenerateModelRegistry(t, server.URL, Options{})
	res := generateModel(t, r, `{"intent":"mesh","prompt":"a crate","path":"crate.glb"}`)
	if !res.OK {
		t.Fatalf("generate_model failed: %s", res.Error)
	}
	var raw map[string]any
	if err := jsonv2.Unmarshal(res.Details, &raw); err != nil {
		t.Fatalf("decode details: %v", err)
	}
	for _, key := range []string{"path", "bytes", "sha256"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("details missing %q", key)
		}
	}
	if _, err := json.Marshal(raw); err != nil {
		t.Fatalf("details not JSON-clean: %v", err)
	}
}

func TestValidateGLB(t *testing.T) {
	valid := minimalGLBBytes()
	withChunk := func(chunkType uint32, data []byte) []byte {
		out := append([]byte(nil), valid...)
		binary.LittleEndian.PutUint32(out[8:12], uint32(len(valid)+8+len(data)))
		out = binary.LittleEndian.AppendUint32(out, uint32(len(data)))
		out = binary.LittleEndian.AppendUint32(out, chunkType)
		out = append(out, data...)
		return out
	}
	badMagic := append([]byte(nil), valid...)
	badMagic[0] = 'x'
	badVersion := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(badVersion[4:8], 1)
	badLength := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(badLength[8:12], uint32(len(valid)-4))
	notAligned := append(append([]byte(nil), valid...), 0)
	binary.LittleEndian.PutUint32(notAligned[8:12], uint32(len(notAligned)))
	badChunkLen := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(badChunkLen[12:16], uint32(1))
	duplicateJSON := func() []byte {
		out := append([]byte(nil), valid...)
		jsonStart := 20
		jsonLen := int(binary.LittleEndian.Uint32(out[12:16]))
		chunk := out[jsonStart : jsonStart+jsonLen]
		binary.LittleEndian.PutUint32(out[8:12], uint32(len(out)+8+len(chunk)))
		out = binary.LittleEndian.AppendUint32(out, uint32(len(chunk)))
		out = binary.LittleEndian.AppendUint32(out, glbChunkJSON)
		out = append(out, chunk...)
		return out
	}()

	tests := []struct {
		name string
		data []byte
		ok   bool
	}{
		{"valid", valid, true},
		{"too short", valid[:8], false},
		{"bad magic", badMagic, false},
		{"bad version", badVersion, false},
		{"bad header length", badLength, false},
		{"length not aligned", notAligned, false},
		{"chunk exceeds file", badChunkLen, false},
		{"duplicate json chunk", duplicateJSON, false},
		{"not json first", buildGLBWithFirstChunk(glbChunkBIN, []byte("xxxx")), false},
		{"invalid json", buildGLB(`{`, nil), false},
		{"missing asset version", buildGLB(`{}`, nil), false},
		{"wrong asset version", buildGLB(`{"asset":{"version":"1.0"}}`, nil), false},
		{"missing bin for glb buffer", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4}]}`, nil), false},
		{"bin smaller than buffer", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":8}]}`, make([]byte, 4)), false},
		{"bin larger than buffer padding", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4}]}`, make([]byte, 12)), false},
		{"external buffer uri", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4,"uri":"model.bin"}]}`, nil), false},
		{"external image uri", buildGLB(`{"asset":{"version":"2.0"},"images":[{"uri":"tex.png"}]}`, nil), false},
		{"invalid data uri buffer", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4,"uri":"data:application/octet-stream;base64,!!!"}]}`, nil), false},
		{"short data uri buffer", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":8,"uri":"data:application/octet-stream;base64,AAAAAA=="}]}`, nil), false},
		{"long data uri buffer", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4,"uri":"data:application/octet-stream;base64,`+base64.StdEncoding.EncodeToString(make([]byte, 8))+`"}]}`, nil), false},
		{"data uri buffer", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4,"uri":"data:application/octet-stream;base64,AAAAAA=="}]}`, nil), true},
		{"image bufferView out of range", buildGLB(`{"asset":{"version":"2.0"},"images":[{"bufferView":0}]}`, nil), false},
		{"image with no source", buildGLB(`{"asset":{"version":"2.0"},"images":[{}]}`, nil), false},
		{"primitive accessor out of range", buildGLB(`{"asset":{"version":"2.0"},"meshes":[{"primitives":[{"attributes":{"POSITION":0}}]}]}`, nil), false},
		{"accessor exceeds bufferView", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4}],"bufferViews":[{"buffer":0,"byteLength":4}],"accessors":[{"bufferView":0,"componentType":5126,"count":1,"type":"VEC3"}]}`, make([]byte, 4)), false},
		{"huge accessor count", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":36}],"bufferViews":[{"buffer":0,"byteLength":36}],"accessors":[{"bufferView":0,"componentType":5126,"count":4611686018427387904,"type":"VEC3"}]}`, make([]byte, 36)), false},
		{"sparse bufferView out of range", buildGLB(`{"asset":{"version":"2.0"},"accessors":[{"componentType":5126,"count":1,"type":"SCALAR","sparse":{"count":1,"indices":{"bufferView":0},"values":{"bufferView":1}}}]}`, nil), false},
		{"valid sparse accessor", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4}],"bufferViews":[{"buffer":0,"byteLength":4}],"accessors":[{"componentType":5126,"count":1,"type":"SCALAR","sparse":{"count":1,"indices":{"bufferView":0},"values":{"bufferView":0}}}]}`, make([]byte, 4)), true},
		{"bufferView exceeds buffer", buildGLB(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4}],"bufferViews":[{"buffer":0,"byteLength":8}]}`, make([]byte, 4)), false},
		{"unsupported accessor component", buildGLB(`{"asset":{"version":"2.0"},"accessors":[{"componentType":5124,"count":1,"type":"SCALAR"}]}`, nil), false},
		{"node mesh out of range", buildGLB(`{"asset":{"version":"2.0"},"nodes":[{"mesh":0}]}`, nil), false},
		{"scene node out of range", buildGLB(`{"asset":{"version":"2.0"},"scenes":[{"nodes":[0]}]}`, nil), false},
		{"unknown chunk ignored", withChunk(0x12345678, []byte("abcd")), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateGLB(tc.data)
			if tc.ok && err != nil {
				t.Errorf("validateGLB() = %v, want nil", err)
			}
			if !tc.ok && err == nil {
				t.Errorf("validateGLB() = nil, want error")
			}
		})
	}
}

func buildGLBWithFirstChunk(chunkType uint32, chunk []byte) []byte {
	total := 12 + 8 + len(chunk)
	out := make([]byte, 0, total)
	out = binary.LittleEndian.AppendUint32(out, glbMagic)
	out = binary.LittleEndian.AppendUint32(out, glbVersion)
	out = binary.LittleEndian.AppendUint32(out, uint32(total))
	out = binary.LittleEndian.AppendUint32(out, uint32(len(chunk)))
	out = binary.LittleEndian.AppendUint32(out, chunkType)
	out = append(out, chunk...)
	return out
}
