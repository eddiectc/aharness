package agent

import (
	"bytes"
	"encoding/base64"
	stdimage "image"
	"image/png"
	"strings"
	"testing"

	"github.com/eddiectc/aharness/model"
	"github.com/eddiectc/aharness/tools"
)

func TestLoggableImagesBoundsWhatTheLogCarries(t *testing.T) {
	var buf bytes.Buffer
	tiny := stdimage.NewRGBA(stdimage.Rect(0, 0, 1, 1))
	if err := png.Encode(&buf, tiny); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	valid := buf.Bytes()
	// A truncated PNG still reports 1x1 from its header, but no full decoder
	// accepts it, so the log must not carry it.
	corrupt := valid[:len(valid)*9/10]
	small := tools.Image{MediaType: model.MediaTypePNG, Data: valid, Width: 1, Height: 1}
	images := []tools.Image{
		{MediaType: "image/webp", Data: []byte("x"), Width: 1, Height: 1},
		{MediaType: model.MediaTypePNG, Data: []byte("x")},
		{MediaType: model.MediaTypePNG, Data: make([]byte, tools.MaxImageBytes+1), Width: 1, Height: 1},
		{},
		{MediaType: model.MediaTypePNG, Data: corrupt, Width: 1, Height: 1},
		{MediaType: model.MediaTypePNG, Data: valid, Width: 2, Height: 1},
		small,
	}

	got, undecodable := loggableImages(images)
	if len(got) != 1 {
		t.Fatalf("recorded %d images, want 1", len(got))
	}
	if got[0].Data != base64.StdEncoding.EncodeToString(small.Data) || got[0].Bytes != len(small.Data) {
		t.Errorf("recorded image = %+v, want the small PNG", got[0])
	}
	if !undecodable {
		t.Error("undecodable = false, want true for the corrupt and mismatched entries")
	}

	// The recorded payload says the picture is gone when its image is dropped
	// as undecodable, so the model cannot answer about bytes it never got.
	payload := toolResultEvent(
		model.ToolCall{ID: "call-1", Name: "screenshot"},
		tools.Result{OK: true, Code: tools.CodeOK, Output: "captured the page", Images: []tools.Image{
			{MediaType: model.MediaTypePNG, Data: corrupt, Width: 1, Height: 1},
		}},
		0,
	)
	if len(payload.Images) != 0 {
		t.Fatalf("recorded payload carries %d image(s), want 0", len(payload.Images))
	}
	if payload.Output != "captured the page\n"+undecodableImageMarker {
		t.Errorf("recorded output = %q, want the caption plus the undecodable marker", payload.Output)
	}

	// Drops for other reasons stay silent: only an undecodable image earns
	// the marker, so an oversize or unsupported entry must not set it.
	for name, img := range map[string]tools.Image{
		"oversize":    {MediaType: model.MediaTypePNG, Data: make([]byte, tools.MaxImageBytes+1), Width: 1, Height: 1},
		"unsupported": {MediaType: "image/webp", Data: valid, Width: 1, Height: 1},
	} {
		if _, undecodable := loggableImages([]tools.Image{img}); undecodable {
			t.Errorf("%s entry set undecodable, want silent drop", name)
		}
	}

	// The marker survives a full-length output: its space is reserved under
	// the cap instead of being truncated away.
	full := toolResultEvent(
		model.ToolCall{ID: "call-1", Name: "screenshot"},
		tools.Result{OK: true, Code: tools.CodeOK, Output: strings.Repeat("x", maxEventTextBytes), Images: []tools.Image{
			{MediaType: model.MediaTypePNG, Data: corrupt, Width: 1, Height: 1},
		}},
		0,
	)
	if !strings.HasSuffix(full.Output, undecodableImageMarker) {
		t.Errorf("recorded output at the cap lost the marker: tail = %q", full.Output[max(0, len(full.Output)-80):])
	}

	// An empty output records the marker alone, with no leading blank line.
	empty := toolResultEvent(
		model.ToolCall{ID: "call-1", Name: "screenshot"},
		tools.Result{OK: true, Code: tools.CodeOK, Images: []tools.Image{
			{MediaType: model.MediaTypePNG, Data: corrupt, Width: 1, Height: 1},
		}},
		0,
	)
	if empty.Output != undecodableImageMarker {
		t.Errorf("recorded empty output = %q, want the marker alone", empty.Output)
	}
}
