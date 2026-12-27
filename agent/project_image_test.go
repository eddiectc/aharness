package agent

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	stdimage "image"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"github.com/eddiectc/aharness/model"
	"github.com/eddiectc/aharness/session"
	"github.com/eddiectc/aharness/tools"
)

// imageToolTurn appends one assistant read_image call and its recorded result.
func imageToolTurn(t *testing.T, events []session.Event, turn int, id string, images []toolImageData) []session.Event {
	t.Helper()
	events = append(events, newTestEvent(t, session.TypeModelResponse, turn, string(model.RoleAssistant), modelResponseData{
		ToolCalls:    []loggedToolCall{{ID: id, Name: "read_image", Arguments: []byte(`{"path":"a.png"}`)}},
		FinishReason: model.FinishToolCalls,
		Usage:        model.Usage{InputTokens: 1, OutputTokens: 1},
	}))
	events = append(events, newTestEvent(t, session.TypeToolResult, turn, string(model.RoleTool), toolResultData{
		CallID: id,
		Name:   "read_image",
		OK:     true,
		Code:   tools.CodeOK,
		Output: "a.png: image/png 4x2 (1 KiB, passthrough)",
		Images: images,
	}))
	return events
}

func recordedImage(t *testing.T, media string, data []byte, w, h int) toolImageData {
	t.Helper()
	return toolImageData{
		MediaType: media,
		Data:      base64.StdEncoding.EncodeToString(data),
		Width:     w,
		Height:    h,
		Bytes:     len(data),
	}
}

func encodedPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := stdimage.NewRGBA(stdimage.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := img.PixOffset(x, y)
			img.Pix[i+0] = uint8(x % 251)
			img.Pix[i+1] = uint8(y % 241)
			img.Pix[i+2] = 128
			img.Pix[i+3] = 255
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// undecodablePNG rewrites a valid PNG's IHDR color type between truecolor (2)
// and truecolor-with-alpha (6) and fixes the CRC. The header still decodes,
// but the scanlines no longer match the declared layout.
func undecodablePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	out := append([]byte(nil), encodedPNG(t, w, h)...)
	out[25] ^= 4 // color type 2 <-> 6
	binary.BigEndian.PutUint32(out[29:33], crc32.ChecksumIEEE(out[12:29]))
	return out
}

// flatPNG encodes a valid solid w x h PNG.
func flatPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := stdimage.NewRGBA(stdimage.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 0x80
	}
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 0xFF
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// oversizedPNG writes a valid 1-bit grayscale w x h PNG directly. A solid
// over-bound image built with image/png would still allocate and filter every
// pixel; streaming one repeated row keeps the fixture cheap while a full
// decoder would accept it, so the pixel bound is what rejects it.
func oversizedPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	if w%8 != 0 {
		t.Fatalf("oversizedPNG width %d is not byte-aligned", w)
	}
	row := make([]byte, 1+w/8) // filter byte 0 plus packed pixels
	var idat bytes.Buffer
	zw := zlib.NewWriter(&idat)
	for range h {
		if _, err := zw.Write(row); err != nil {
			t.Fatalf("compress png row: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close png stream: %v", err)
	}
	var out bytes.Buffer
	out.WriteString("\x89PNG\r\n\x1a\n")
	chunk := func(typ string, data []byte) {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(data)))
		out.Write(n[:])
		out.WriteString(typ)
		out.Write(data)
		var sum [4]byte
		binary.BigEndian.PutUint32(sum[:], crc32.ChecksumIEEE(append([]byte(typ), data...)))
		out.Write(sum[:])
	}
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(h))
	ihdr[8] = 1 // bit depth
	ihdr[9] = 0 // grayscale
	chunk("IHDR", ihdr[:])
	chunk("IDAT", idat.Bytes())
	chunk("IEND", nil)
	return out.Bytes()
}

func encodedJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := stdimage.NewRGBA(stdimage.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := img.PixOffset(x, y)
			img.Pix[i+0] = uint8(x % 251)
			img.Pix[i+1] = uint8(y % 241)
			img.Pix[i+2] = 128
			img.Pix[i+3] = 255
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

// requireUndecodableFixture proves a recorded payload is structurally sound
// (its header decodes) yet a full decoder rejects it.
func requireUndecodableFixture(t *testing.T, src []byte) {
	t.Helper()
	if _, _, err := stdimage.DecodeConfig(bytes.NewReader(src)); err != nil {
		t.Fatalf("fixture header does not decode: %v", err)
	}
	if _, _, err := stdimage.Decode(bytes.NewReader(src)); err == nil {
		t.Fatal("fixture unexpectedly decodes fully")
	}
}

func TestProjectToolImages(t *testing.T) {
	raw := encodedPNG(t, 4, 2)
	events := []session.Event{
		startEvent(t, "/workspace/project"),
		newTestEvent(t, session.TypeUserMessage, 0, string(model.RoleUser), userMessageData{Text: "task", Source: "-task"}),
	}
	events = imageToolTurn(t, events, 1, "call_img", []toolImageData{recordedImage(t, model.MediaTypePNG, raw, 4, 2)})

	proj, err := Project(events, Limits{MaxInputTokens: 1_000_000, CompactionTarget: 1_000_000})
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	var toolMsg *model.Message
	for i := range proj.Messages {
		if proj.Messages[i].Role == model.RoleTool {
			toolMsg = &proj.Messages[i]
		}
	}
	if toolMsg == nil {
		t.Fatal("projection has no tool message")
	}
	if len(toolMsg.Images) != 1 {
		t.Fatalf("images = %d, want 1", len(toolMsg.Images))
	}
	img := toolMsg.Images[0]
	if img.MediaType != model.MediaTypePNG || img.Width != 4 || img.Height != 2 {
		t.Errorf("image = %s %dx%d, want image/png 4x2", img.MediaType, img.Width, img.Height)
	}
	if string(img.Data) != string(raw) {
		t.Errorf("image bytes did not round-trip")
	}
	if !strings.Contains(toolMsg.Content, "passthrough") {
		t.Errorf("tool content = %q, want the caption preserved", toolMsg.Content)
	}
}

func TestProjectRejectsCorruptImagePayload(t *testing.T) {
	tests := []struct {
		name  string
		image toolImageData
	}{
		{"bad base64", toolImageData{MediaType: model.MediaTypePNG, Data: "not base64!!", Width: 1, Height: 1}},
		{"empty data", toolImageData{MediaType: model.MediaTypePNG, Data: "", Width: 1, Height: 1}},
		{"bad media type", toolImageData{MediaType: "image/webp", Data: base64.StdEncoding.EncodeToString([]byte("x")), Width: 1, Height: 1}},
		{"zero width", toolImageData{MediaType: model.MediaTypePNG, Data: base64.StdEncoding.EncodeToString([]byte("x")), Width: 0, Height: 1}},
		{"byte mismatch", toolImageData{MediaType: model.MediaTypePNG, Data: base64.StdEncoding.EncodeToString([]byte("xy")), Width: 1, Height: 1, Bytes: 99}},
		{"absurd dimensions", toolImageData{MediaType: model.MediaTypePNG, Data: base64.StdEncoding.EncodeToString([]byte("x")), Width: 1 << 20, Height: 1 << 20}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			events := []session.Event{
				startEvent(t, "/workspace/project"),
				newTestEvent(t, session.TypeUserMessage, 0, string(model.RoleUser), userMessageData{Text: "task", Source: "-task"}),
			}
			events = imageToolTurn(t, events, 1, "call_img", []toolImageData{tc.image})
			if _, err := Project(events, Limits{MaxInputTokens: 1_000_000, CompactionTarget: 1_000_000}); err == nil {
				t.Fatal("Project accepted a corrupt image payload")
			}
		})
	}
}

// TestProjectElidesUndecodableRecordedImage is the replay half of the fix
// for logs recorded before producers validated a full decode: a structurally
// sound entry whose bytes no decoder accepts must not wedge every later
// turn at the provider. It projects without the image and says so.
func TestProjectElidesUndecodableRecordedImage(t *testing.T) {
	jpegSrc := encodedJPEG(t, 64, 48)
	pngSrc := encodedPNG(t, 4, 2)
	tests := []struct {
		name              string
		image             toolImageData
		assertUndecodable bool
	}{
		{"png color type mismatch", recordedImage(t, model.MediaTypePNG, undecodablePNG(t, 4, 2), 4, 2), true},
		{"truncated jpeg", recordedImage(t, model.MediaTypeJPEG, jpegSrc[:len(jpegSrc)*9/10], 64, 48), true},
		{"png bytes recorded as jpeg", recordedImage(t, model.MediaTypeJPEG, pngSrc, 4, 2), false},
		{"png recorded at wrong dimensions", recordedImage(t, model.MediaTypePNG, pngSrc, 3, 2), false},
		{"png over the decode pixel bound", recordedImage(t, model.MediaTypePNG, oversizedPNG(t, 4096, 3907), 4096, 3907), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.assertUndecodable {
				raw, err := base64.StdEncoding.DecodeString(tc.image.Data)
				if err != nil {
					t.Fatalf("decode fixture: %v", err)
				}
				requireUndecodableFixture(t, raw)
			}
			events := []session.Event{
				startEvent(t, "/workspace/project"),
				newTestEvent(t, session.TypeUserMessage, 0, string(model.RoleUser), userMessageData{Text: "task", Source: "-task"}),
			}
			events = imageToolTurn(t, events, 1, "call_img", []toolImageData{tc.image})

			proj, err := Project(events, Limits{MaxInputTokens: 1_000_000, CompactionTarget: 1_000_000})
			if err != nil {
				t.Fatalf("Project: %v", err)
			}
			if proj.ElidedResults != 0 {
				t.Fatalf("ElidedResults = %d, want 0 compaction elisions", proj.ElidedResults)
			}
			var toolMsg *model.Message
			for i := range proj.Messages {
				if proj.Messages[i].Role == model.RoleTool {
					toolMsg = &proj.Messages[i]
				}
			}
			if toolMsg == nil {
				t.Fatal("projection has no tool message")
			}
			if len(toolMsg.Images) != 0 {
				t.Fatalf("undecodable recorded image projected %d image(s), want 0", len(toolMsg.Images))
			}
			if !strings.Contains(toolMsg.Content, "did not decode at its recorded type and dimensions") {
				t.Errorf("tool content = %q, want an undecodable-image marker", toolMsg.Content)
			}
			if !strings.Contains(toolMsg.Content, "passthrough") {
				t.Errorf("tool content = %q, want the recorded caption preserved", toolMsg.Content)
			}
		})
	}
}

func TestProjectElidesOldImages(t *testing.T) {
	raw := flatPNG(t, 320, 320)
	events := []session.Event{
		startEvent(t, "/workspace/project"),
		newTestEvent(t, session.TypeUserMessage, 0, string(model.RoleUser), userMessageData{Text: "task", Source: "-task"}),
	}
	events = imageToolTurn(t, events, 1, "call_img", []toolImageData{recordedImage(t, model.MediaTypePNG, raw, 320, 320)})
	// Five more turns push the image outside the retained window.
	for turn := 2; turn <= 6; turn++ {
		events = append(events, newTestEvent(t, session.TypeModelResponse, turn, string(model.RoleAssistant), modelResponseData{
			Text: "done", FinishReason: model.FinishStop, Usage: model.Usage{InputTokens: 1, OutputTokens: 1},
		}))
	}
	// A 320x320 image costs 144 estimated tokens; the 800-token target forces it
	// out while the 714-token text remainder still fits.
	proj, err := Project(events, Limits{MaxInputTokens: 1000, CompactionTarget: 800})
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	if proj.ElidedResults == 0 {
		t.Fatal("nothing was elided")
	}
	for _, msg := range proj.Messages {
		if len(msg.Images) != 0 {
			t.Fatalf("an elided tool result kept %d image(s)", len(msg.Images))
		}
		if strings.Contains(msg.Content, "image") && !strings.Contains(msg.Content, "elided") {
			t.Errorf("tool content = %q, want an elided-image marker", msg.Content)
		}
	}
}

func TestEstimateTokensCountsImages(t *testing.T) {
	text := []model.Message{{Role: model.RoleTool, Content: "ok"}}
	withImage := []model.Message{{Role: model.RoleTool, Content: "ok", Images: []model.ImagePart{
		{MediaType: model.MediaTypePNG, Data: []byte("x"), Width: 2048, Height: 976},
	}}}
	textOnly := estimateTokens(text, 0)
	imageAware := estimateTokens(withImage, 0)
	// ceil(2048/28) * ceil(976/28) = 74 * 35 = 2590.
	if got := imageAware - textOnly; got != 2590 {
		t.Errorf("image token delta = %d, want 2590", got)
	}
}

func TestLoggableMessagesDropImages(t *testing.T) {
	msgs := []model.Message{{
		Role:    model.RoleTool,
		Content: "caption",
		Images:  []model.ImagePart{{MediaType: model.MediaTypePNG, Data: []byte("secret-pixels"), Width: 1, Height: 1}},
	}}
	out := loggableMessages(msgs)
	if len(out) != 1 {
		t.Fatalf("loggable messages = %d, want 1", len(out))
	}
	if len(out[0].Images) != 0 {
		t.Errorf("logged message kept %d image(s)", len(out[0].Images))
	}
}
