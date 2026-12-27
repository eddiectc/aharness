package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	stdimage "image"
	"image/color"
	"image/gif"
	"io"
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

	"github.com/eddiectc/aharness/model"
)

func imageGenDetailsOf(t *testing.T, res Result) generateImageDetails {
	t.Helper()
	var details generateImageDetails
	if err := jsonv2.Unmarshal(res.Details, &details); err != nil {
		t.Fatalf("decode details: %v (%s)", err, res.Details)
	}
	return details
}

func imageEnvelope(images ...[]byte) string {
	items := make([]string, 0, len(images))
	for _, img := range images {
		items = append(items, fmt.Sprintf(`{"b64_json":%q}`, base64.StdEncoding.EncodeToString(img)))
	}
	return `{"data":[` + strings.Join(items, ",") + `]}`
}

func newGenerateImageRegistry(t *testing.T, endpoint string, opts Options) (*Registry, string) {
	t.Helper()
	ws, dir := newTestWorkspace(t)
	opts.UserAgent = "aharness/test"
	opts.ImageGenerationURL = endpoint
	opts.ImageGenerationKey = "test-key"
	opts.ImageGenerationModel = "image-model"
	return NewRegistry(ws, opts), dir
}

func generateImage(t *testing.T, r *Registry, args string) Result {
	t.Helper()
	return r.Execute(t.Context(), NameGenerateImage, json.RawMessage(args))
}

func TestGenerateImageSavesAndReadsBack(t *testing.T) {
	src := solidPNG(t, 64, 48)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/images/generations" {
			t.Errorf("request = %s %s, want POST /v1/images/generations", r.Method, r.URL.Path)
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
		var req imageGenerationRequest
		if err := jsonv2.Unmarshal(body, &req); err != nil {
			t.Fatalf("decode request: %v (%s)", err, body)
		}
		if req.Model != "image-model" || req.Prompt != "a red square" || req.N != 1 || req.Size != "1024x1024" || req.ResponseFormat != "b64_json" {
			t.Errorf("request = %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, imageEnvelope(src))
	}))
	t.Cleanup(server.Close)

	r, dir := newGenerateImageRegistry(t, server.URL+"/v1/", Options{})
	if err := os.MkdirAll(filepath.Join(dir, "art"), 0o755); err != nil {
		t.Fatalf("mkdir art: %v", err)
	}
	res := generateImage(t, r, `{"intent":"draw a hero","prompt":"a red square","path":"art/hero.png","size":"1024x1024"}`)
	if !res.OK {
		t.Fatalf("generate_image failed: code=%s error=%s", res.Code, res.Error)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "art", "hero.png"))
	if err != nil {
		t.Fatalf("read saved image: %v", err)
	}
	if !bytes.Equal(saved, src) {
		t.Errorf("saved bytes changed for a source within the read_image caps")
	}
	if _, format, err := stdimage.Decode(bytes.NewReader(saved)); err != nil || format != "png" {
		t.Errorf("saved image decode = %q, %v; want png", format, err)
	}
	if !strings.Contains(res.Output, "art/hero.png") || !strings.Contains(res.Output, "image/png 64x48") || !strings.Contains(res.Output, "read_image") {
		t.Errorf("output = %q, want the saved path, dimensions, and read_image hint", res.Output)
	}
	details := imageGenDetailsOf(t, res)
	if details.Requested != 1 || details.Returned != 1 || len(details.Images) != 1 {
		t.Fatalf("details = %+v", details)
	}
	got := details.Images[0]
	if got.Path != "art/hero.png" || got.MediaType != "image/png" || got.Width != 64 || got.Height != 48 ||
		got.SourceMediaType != "image/png" || got.SourceBytes != len(src) || got.Bytes != len(src) ||
		got.Transform != transformPassthrough || len(got.SHA256) != 64 {
		t.Errorf("details image = %+v", got)
	}

	// The same registry must serve read_image over the generated file.
	read := executeArgs(t, r, NameReadImage, map[string]any{"intent": "view the hero", "path": "art/hero.png"})
	if !read.OK {
		t.Fatalf("read_image on generated file failed: code=%s error=%s", read.Code, read.Error)
	}
	if len(read.Images) != 1 || read.Images[0].MediaType != model.MediaTypePNG || read.Images[0].Width != 64 || read.Images[0].Height != 48 {
		t.Errorf("read_image result images = %+v", read.Images)
	}
	if requests.Load() != 1 {
		t.Errorf("provider requests = %d, want 1", requests.Load())
	}
}

func TestGenerateImageCountAndReferencesMultipart(t *testing.T) {
	ref1 := solidPNG(t, 16, 16)
	ref2 := solidJPEG(t, 16, 16)
	out1 := solidPNG(t, 32, 32)
	out2 := solidPNG(t, 40, 30)
	var sawRequest atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRequest.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/images/edits" {
			t.Errorf("request = %s %s, want POST /images/edits", r.Method, r.URL.Path)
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
		if fields["model"] != "image-model" || fields["prompt"] != "two sprites" || fields["n"] != "2" ||
			fields["size"] != "1024x1024" || fields["response_format"] != "b64_json" {
			t.Errorf("multipart fields = %v", fields)
		}
		if len(images) != 2 || images[0] != string(ref1) || images[1] != string(ref2) {
			t.Errorf("multipart image parts = %d, want the two reference files", len(images))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, imageEnvelope(out1, out2))
	}))
	t.Cleanup(server.Close)

	r, dir := newGenerateImageRegistry(t, server.URL, Options{})
	if err := os.MkdirAll(filepath.Join(dir, "art"), 0o755); err != nil {
		t.Fatalf("mkdir art: %v", err)
	}
	mustWriteFile(t, dir, "ref1.png", ref1)
	mustWriteFile(t, dir, "ref2.png", ref2)
	res := generateImage(t, r, `{"intent":"make sprites","prompt":"two sprites","path":"art/sprite.png","references":["ref1.png","ref2.png"],"size":"1024x1024","count":2}`)
	if !res.OK {
		t.Fatalf("generate_image failed: code=%s error=%s", res.Code, res.Error)
	}
	for _, rel := range []string{"art/sprite.png", "art/sprite-2.png"} {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if _, _, err := stdimage.Decode(bytes.NewReader(data)); err != nil {
			t.Errorf("%s does not decode: %v", rel, err)
		}
	}
	details := imageGenDetailsOf(t, res)
	if details.Requested != 2 || details.Returned != 2 || len(details.Images) != 2 ||
		details.Images[0].Path != "art/sprite.png" || details.Images[1].Path != "art/sprite-2.png" {
		t.Errorf("details = %+v", details)
	}
	if sawRequest.Load() != 1 {
		t.Errorf("provider requests = %d, want 1", sawRequest.Load())
	}
}

func TestGenerateImageSingleReferenceUsesImageField(t *testing.T) {
	ref := solidPNG(t, 16, 16)
	envelope := imageEnvelope(solidPNG(t, 8, 8))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/form-data" {
			t.Fatalf("content type = %q", r.Header.Get("Content-Type"))
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		var field string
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
		}
		if field != "image" {
			t.Errorf("single reference field = %q, want image", field)
		}
		_, _ = io.WriteString(w, envelope)
	}))
	t.Cleanup(server.Close)

	r, dir := newGenerateImageRegistry(t, server.URL, Options{})
	mustWriteFile(t, dir, "ref.png", ref)
	res := generateImage(t, r, `{"intent":"edit","prompt":"edit it","path":"edited.png","references":["ref.png"]}`)
	if !res.OK {
		t.Fatalf("generate_image failed: code=%s error=%s", res.Code, res.Error)
	}
	if _, err := os.Stat(filepath.Join(dir, "edited.png")); err != nil {
		t.Fatalf("edited.png missing: %v", err)
	}
}

func TestGenerateImageNormalizesGIFToReadableJPEG(t *testing.T) {
	palette := color.Palette{color.RGBA{R: 255, A: 255}, color.RGBA{B: 255, A: 255}}
	img := stdimage.NewPaletted(stdimage.Rect(0, 0, 12, 10), palette)
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, imageEnvelope(buf.Bytes()))
	}))
	t.Cleanup(server.Close)

	r, dir := newGenerateImageRegistry(t, server.URL, Options{})
	res := generateImage(t, r, `{"intent":"make an icon","prompt":"an icon","path":"icon.png"}`)
	if !res.OK {
		t.Fatalf("generate_image failed: code=%s error=%s", res.Code, res.Error)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "icon.png"))
	if err != nil {
		t.Fatalf("read saved image: %v", err)
	}
	if _, format, err := stdimage.Decode(bytes.NewReader(saved)); err != nil || format != "jpeg" {
		t.Fatalf("saved image format = %q (%v), want jpeg", format, err)
	}
	details := imageGenDetailsOf(t, res)
	if len(details.Images) != 1 || details.Images[0].SourceMediaType != "image/gif" ||
		details.Images[0].MediaType != "image/jpeg" || details.Images[0].Transform != transformRecompressed {
		t.Errorf("details = %+v", details)
	}
	if read := executeArgs(t, r, NameReadImage, map[string]any{"path": "icon.png"}); !read.OK {
		t.Fatalf("read_image failed on normalized output: code=%s error=%s", read.Code, read.Error)
	}
}

func TestGenerateImageFewerReturnedThanRequested(t *testing.T) {
	envelope := imageEnvelope(solidPNG(t, 8, 8))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, envelope)
	}))
	t.Cleanup(server.Close)

	r, _ := newGenerateImageRegistry(t, server.URL, Options{})
	res := generateImage(t, r, `{"intent":"two","prompt":"two images","path":"one.png","count":2}`)
	if !res.OK {
		t.Fatalf("generate_image failed: code=%s error=%s", res.Code, res.Error)
	}
	if !strings.Contains(res.Output, "1 of 2") {
		t.Errorf("output = %q, want the returned/requested count", res.Output)
	}
	details := imageGenDetailsOf(t, res)
	if details.Requested != 2 || details.Returned != 1 || len(details.Images) != 1 {
		t.Errorf("details = %+v", details)
	}
}

func TestGenerateImageUnconfigured(t *testing.T) {
	res := generateImage(t, NewRegistry(nil, Options{UserAgent: "aharness/test"}),
		`{"intent":"draw","prompt":"a dot","path":"a.png"}`)
	if res.OK || res.Code != CodeUnavailable {
		t.Fatalf("unconfigured result = %+v, want unavailable", res)
	}
	if !strings.Contains(res.Error, "no image provider is configured") {
		t.Errorf("error = %q, want the missing-provider guidance", res.Error)
	}

	partial := NewRegistry(nil, Options{UserAgent: "aharness/test", ImageGenerationURL: "https://example.com/v1"})
	res = generateImage(t, partial, `{"intent":"draw","prompt":"a dot","path":"a.png"}`)
	if res.OK || res.Code != CodeUnavailable || !strings.Contains(res.Error, "model") {
		t.Fatalf("partial config result = %+v, want unavailable naming the model", res)
	}

	noAgent := NewRegistry(nil, Options{
		ImageGenerationURL:   "https://example.com/v1",
		ImageGenerationKey:   "k",
		ImageGenerationModel: "m",
	})
	res = generateImage(t, noAgent, `{"intent":"draw","prompt":"a dot","path":"a.png"}`)
	if res.OK || res.Code != CodeUnavailable || !strings.Contains(res.Error, "User-Agent") {
		t.Fatalf("missing user agent result = %+v, want unavailable naming User-Agent", res)
	}
}

func TestParseImageGenerationEndpointAndConfig(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"https://api.openai.com/v1", "https://api.openai.com/v1"},
		{"https://api.openai.com/v1/", "https://api.openai.com/v1"},
		{"http://127.0.0.1:8080/gw/", "http://127.0.0.1:8080/gw"},
	}
	for _, tc := range valid {
		t.Run("valid "+tc.raw, func(t *testing.T) {
			got, err := ParseImageGenerationEndpoint(tc.raw)
			if err != nil || got != tc.want {
				t.Fatalf("ParseImageGenerationEndpoint(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
			}
		})
	}
	invalid := []string{
		"ftp://example.com/v1",
		"https://",
		"https://user:pass@example.com/v1",
		"https://example.com/v1?key=1",
		"https://example.com/v1#frag",
		"https://example.com/" + strings.Repeat("a", MaxImageEndpointBytes),
	}
	for _, raw := range invalid {
		t.Run("invalid "+raw, func(t *testing.T) {
			if got, err := ParseImageGenerationEndpoint(raw); err == nil {
				t.Fatalf("ParseImageGenerationEndpoint(%q) = %q, want error", raw, got)
			}
		})
	}
	if err := ValidateImageGenerationConfig("https://example.com/v1", "", "model-a"); err != nil {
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
		{"long model", "https://example.com", "", strings.Repeat("m", MaxImageModelBytes+1)},
		{"control key", "https://example.com", "bad\nkey", "model"},
		{"long key", "https://example.com", strings.Repeat("k", MaxImageKeyBytes+1), "model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateImageGenerationConfig(tc.endpoint, tc.key, tc.model); err == nil {
				t.Fatalf("config %+v accepted", tc)
			}
		})
	}
}

func TestGenerateImageInvalidArgs(t *testing.T) {
	r := NewRegistry(nil, Options{})
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"missing prompt", `{"path":"a.png"}`, "prompt"},
		{"blank prompt", `{"prompt":"  ","path":"a.png"}`, "prompt"},
		{"long prompt", fmt.Sprintf(`{"prompt":%q,"path":"a.png"}`, strings.Repeat("p", maxImageGenPromptBytes+1)), "prompt"},
		{"missing path", `{"prompt":"x"}`, "path"},
		{"too many references", `{"prompt":"x","path":"a.png","references":["a","b","c","d","e"]}`, "references"},
		{"empty reference", `{"prompt":"x","path":"a.png","references":[""]}`, "references"},
		{"long size", fmt.Sprintf(`{"prompt":"x","path":"a.png","size":%q}`, strings.Repeat("s", maxImageGenSizeBytes+1)), "size"},
		{"control size", `{"prompt":"x","path":"a.png","size":"1\n2"}`, "size"},
		{"zero count", `{"prompt":"x","path":"a.png","count":0}`, "count"},
		{"over count", `{"prompt":"x","path":"a.png","count":5}`, "count"},
		{"unknown member", `{"prompt":"x","path":"a.png","bogus":true}`, "unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := generateImage(t, r, tc.raw)
			if res.OK || res.Code != CodeInvalidArgs {
				t.Fatalf("result = %+v, want invalid_args", res)
			}
			if !strings.Contains(res.Error, tc.want) {
				t.Errorf("error = %q, want %q", res.Error, tc.want)
			}
		})
	}
}

func TestGenerateImagePathContainment(t *testing.T) {
	envelope := imageEnvelope(solidPNG(t, 8, 8))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, envelope)
	}))
	t.Cleanup(server.Close)

	outside := t.TempDir()
	r, dir := newGenerateImageRegistry(t, server.URL, Options{})
	if err := os.MkdirAll(filepath.Join(dir, "art"), 0o755); err != nil {
		t.Fatalf("mkdir art: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linkdir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	outsideFile := filepath.Join(outside, "target.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "linkfile.png")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "art", "taken-2.png")); err != nil {
		t.Fatalf("symlink count target: %v", err)
	}

	tests := []struct {
		name string
		args string
		code Code
	}{
		{"parent escape", `{"prompt":"x","path":"../escape.png"}`, CodeOutsideWorkspace},
		{"absolute escape", fmt.Sprintf(`{"prompt":"x","path":%q}`, filepath.Join(outside, "escape.png")), CodeOutsideWorkspace},
		{"git component", `{"prompt":"x","path":".git/logo.png"}`, CodeGitProtected},
		{"symlink parent", `{"prompt":"x","path":"linkdir/logo.png"}`, CodeOutsideWorkspace},
		{"symlink target", `{"prompt":"x","path":"linkfile.png"}`, CodeOutsideWorkspace},
		{"existing directory", `{"prompt":"x","path":"art"}`, CodeInvalidArgs},
		{"missing parent", `{"prompt":"x","path":"missing/logo.png"}`, CodeNotFound},
		{"second count target symlink", `{"prompt":"x","path":"art/taken.png","count":2}`, CodeOutsideWorkspace},
		{"reference escape", `{"prompt":"x","path":"art/ok.png","references":["../ref.png"]}`, CodeOutsideWorkspace},
		{"reference git component", `{"prompt":"x","path":"art/ok.png","references":[".git/config"]}`, CodeGitProtected},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := generateImage(t, r, tc.args)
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
	if _, err := os.Stat(filepath.Join(dir, "art", "taken-2.png")); err != nil {
		t.Fatalf("symlink target disappeared: %v", err)
	}
}

func TestGenerateImageProviderErrors(t *testing.T) {
	png := solidPNG(t, 8, 8)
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
			body:     fmt.Sprintf(`{"error":null,"data":[{"b64_json":%q}]}`, base64.StdEncoding.EncodeToString(png)),
			wantCode: CodeOK, wantText: "Generated 1 image"},
		{name: "empty error with data", status: http.StatusOK,
			body:     fmt.Sprintf(`{"error":"","data":[{"b64_json":%q}]}`, base64.StdEncoding.EncodeToString(png)),
			wantCode: CodeOK, wantText: "Generated 1 image"},
		{name: "false error with data", status: http.StatusOK,
			body:     fmt.Sprintf(`{"error":false,"data":[{"b64_json":%q}]}`, base64.StdEncoding.EncodeToString(png)),
			wantCode: CodeOK, wantText: "Generated 1 image"},
		{name: "zero error with data", status: http.StatusOK,
			body:     fmt.Sprintf(`{"error":0,"data":[{"b64_json":%q}]}`, base64.StdEncoding.EncodeToString(png)),
			wantCode: CodeOK, wantText: "Generated 1 image"},
		{name: "empty object error with data", status: http.StatusOK,
			body:     fmt.Sprintf(`{"error":{},"data":[{"b64_json":%q}]}`, base64.StdEncoding.EncodeToString(png)),
			wantCode: CodeOK, wantText: "Generated 1 image"},
		{name: "null error without data", status: http.StatusOK, body: `{"error":null,"data":[]}`, wantCode: CodeFetchFailed, wantText: "returned no images"},
		{name: "object error", status: http.StatusOK, body: `{"error":{"message":"policy blocked"}}`, wantCode: CodeFetchFailed, wantText: "policy blocked"},
		{name: "key split by control", status: http.StatusOK,
			body:     `{"error":{"message":"bad test-\u0000key"}}`,
			wantCode: CodeFetchFailed, wantText: "bad", wantNoKey: true, wantRedacted: true},
		{name: "no images", status: http.StatusOK, body: `{"data":[]}`, wantCode: CodeFetchFailed, wantText: "returned no images"},
		{name: "url only", status: http.StatusOK, body: `{"data":[{"url":"https://example.com/a.png"}]}`, wantCode: CodeFetchFailed, wantText: "b64_json"},
		{name: "invalid base64", status: http.StatusOK, body: `{"data":[{"b64_json":"***"}]}`, wantCode: CodeFetchFailed, wantText: "base64"},
		{
			name:     "not an image",
			status:   http.StatusOK,
			body:     fmt.Sprintf(`{"data":[{"b64_json":%q}]}`, base64.StdEncoding.EncodeToString([]byte("plain text"))),
			wantCode: CodeInvalidImage,
			wantText: "image",
		},
		{
			name:     "provider error object in 200",
			status:   http.StatusOK,
			body:     `{"error":"content policy"}`,
			wantCode: CodeFetchFailed,
			wantText: "content policy",
		},
		{
			name:     "data url accepted",
			status:   http.StatusOK,
			body:     fmt.Sprintf(`{"data":[{"b64_json":%q}]}`, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(png)),
			wantCode: CodeOK,
			wantText: "Generated 1 image",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(server.Close)
			r, _ := newGenerateImageRegistry(t, server.URL, Options{})
			res := generateImage(t, r, `{"intent":"draw","prompt":"a dot","path":"out.png"}`)
			if res.Code != tc.wantCode {
				t.Fatalf("code = %s (%s), want %s", res.Code, res.Error, tc.wantCode)
			}
			if tc.wantCode == CodeOK {
				if !res.OK {
					t.Fatalf("OK = false on success code")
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

func TestGenerateImageTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	r, _ := newGenerateImageRegistry(t, server.URL, Options{ImageGenerationTimeout: 50 * time.Millisecond})
	res := generateImage(t, r, `{"intent":"draw","prompt":"a dot","path":"out.png"}`)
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

func TestGenerateImageProviderRedactsSplitKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad space\nkey here"}}`)
	}))
	t.Cleanup(server.Close)
	ws, _ := newTestWorkspace(t)
	r := NewRegistry(ws, Options{
		UserAgent:            "aharness/test",
		ImageGenerationURL:   server.URL,
		ImageGenerationKey:   "space key",
		ImageGenerationModel: "image-model",
	})
	res := generateImage(t, r, `{"intent":"draw","prompt":"a dot","path":"out.png"}`)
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

func TestGenerateImageUnauthorizedWithoutKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	ws, _ := newTestWorkspace(t)
	r := NewRegistry(ws, Options{
		UserAgent:            "aharness/test",
		ImageGenerationURL:   server.URL,
		ImageGenerationModel: "image-model",
	})
	res := generateImage(t, r, `{"intent":"draw","prompt":"a dot","path":"out.png"}`)
	if res.OK || res.Code != CodeHTTPError {
		t.Fatalf("result = %+v, want http_error", res)
	}
	if strings.Contains(res.Error, "configured key") || !strings.Contains(res.Error, "rejected the request") {
		t.Errorf("error = %q, want the no-key rejection wording", res.Error)
	}
}

func TestGenerateImageDoesNotFollowRedirect(t *testing.T) {
	envelope := imageEnvelope(solidPNG(t, 8, 8))
	var targetHits atomic.Int32
	var leakedKey atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			leakedKey.Store(true)
		}
		_, _ = io.WriteString(w, envelope)
	}))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/images/generations", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)
	r, _ := newGenerateImageRegistry(t, redirector.URL, Options{})
	res := generateImage(t, r, `{"intent":"draw","prompt":"a dot","path":"out.png"}`)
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

func TestGenerateImageMidFlightCanceled(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	r, _ := newGenerateImageRegistry(t, server.URL, Options{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan Result, 1)
	go func() {
		done <- r.Execute(ctx, NameGenerateImage, json.RawMessage(`{"intent":"draw","prompt":"a dot","path":"out.png"}`))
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

func TestGenerateImageOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		buf := make([]byte, 1<<20)
		for written := 0; written <= maxImageGenResponseBytes; written += len(buf) {
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	r, _ := newGenerateImageRegistry(t, server.URL, Options{})
	res := generateImage(t, r, `{"intent":"draw","prompt":"a dot","path":"out.png"}`)
	if res.OK || res.Code != CodeTooLarge {
		t.Fatalf("result = %+v, want too_large", res)
	}
}

func TestGenerateImageCanceled(t *testing.T) {
	r, _ := newGenerateImageRegistry(t, "https://example.com", Options{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res := r.Execute(ctx, NameGenerateImage, json.RawMessage(`{"prompt":"a dot","path":"out.png"}`))
	if res.OK || res.Code != CodeCanceled {
		t.Fatalf("result = %+v, want canceled", res)
	}
}

func TestGenerateImageInvalidConfigurationFailsClosed(t *testing.T) {
	// An invalid provider configuration is unavailable before any workspace or
	// network work.
	r := NewRegistry(nil, Options{
		UserAgent:            "aharness/test",
		ImageGenerationURL:   "ftp://example.com",
		ImageGenerationModel: "image-model",
	})
	res := generateImage(t, r, `{"prompt":"a dot","path":"out.png"}`)
	if res.OK || res.Code != CodeUnavailable {
		t.Fatalf("result = %+v, want unavailable", res)
	}
	if !strings.Contains(res.Error, "invalid provider configuration") {
		t.Errorf("error = %q, want the invalid configuration marker", res.Error)
	}
}

func TestGenerateImageDetailsShape(t *testing.T) {
	envelope := imageEnvelope(solidJPEG(t, 24, 20))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, envelope)
	}))
	t.Cleanup(server.Close)
	r, _ := newGenerateImageRegistry(t, server.URL, Options{})
	res := generateImage(t, r, `{"prompt":"a photo","path":"photo.jpg"}`)
	if !res.OK {
		t.Fatalf("generate_image failed: %s", res.Error)
	}
	var raw map[string]any
	if err := jsonv2.Unmarshal(res.Details, &raw); err != nil {
		t.Fatalf("decode details: %v", err)
	}
	for _, key := range []string{"requested", "returned", "images"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("details missing %q", key)
		}
	}
	images, ok := raw["images"].([]any)
	if !ok || len(images) != 1 {
		t.Fatalf("details images = %v", raw["images"])
	}
	entry, ok := images[0].(map[string]any)
	if !ok {
		t.Fatalf("details image entry = %v", images[0])
	}
	for _, key := range []string{"path", "source_media_type", "source_width", "source_height", "source_bytes", "media_type", "width", "height", "bytes", "sha256", "transform"} {
		if _, ok := entry[key]; !ok {
			t.Errorf("details image missing %q", key)
		}
	}
	if _, err := json.Marshal(raw); err != nil {
		t.Fatalf("details not JSON-clean: %v", err)
	}
}
