package tools

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	jsonv2 "encoding/json/v2"
)

// Binary glTF (GLB) container constants from the glTF 2.0 specification.
const (
	glbMagic     = 0x46546C67 // "glTF" little-endian
	glbVersion   = 2
	glbChunkJSON = 0x4E4F534A // "JSON"
	glbChunkBIN  = 0x004E4942 // "BIN\x00"
)

// validateGLB checks that data is a self-contained glTF 2.0 binary container
// that a glTF loader can parse: a matching header, 4-byte aligned chunks, a
// first JSON chunk with asset.version 2.0, and an optional BIN chunk that
// matches the GLB-stored buffer. It does not validate the full glTF schema.
func validateGLB(data []byte) error {
	if len(data) < 12 {
		return errors.New("file is too short for a GLB header")
	}
	if magic := binary.LittleEndian.Uint32(data[0:4]); magic != glbMagic {
		return errors.New("bad magic; not a GLB file")
	}
	if version := binary.LittleEndian.Uint32(data[4:8]); version != glbVersion {
		return fmt.Errorf("unsupported GLB container version %d; want 2", version)
	}
	if length := binary.LittleEndian.Uint32(data[8:12]); int64(length) != int64(len(data)) {
		return fmt.Errorf("header length %d does not match the %d-byte payload", length, len(data))
	}
	if len(data)%4 != 0 {
		return fmt.Errorf("length %d is not 4-byte aligned", len(data))
	}

	offset := 12
	chunkIndex := 0
	var (
		jsonChunk []byte
		hasBIN    bool
		binLen    int
	)
	for offset < len(data) {
		if len(data)-offset < 8 {
			return errors.New("truncated chunk header")
		}
		chunkLen := int(binary.LittleEndian.Uint32(data[offset : offset+4]))
		chunkType := binary.LittleEndian.Uint32(data[offset+4 : offset+8])
		offset += 8
		if chunkLen < 0 || chunkLen > len(data)-offset {
			return errors.New("chunk exceeds the file length")
		}
		if chunkLen%4 != 0 {
			return fmt.Errorf("chunk length %d is not 4-byte aligned", chunkLen)
		}
		chunk := data[offset : offset+chunkLen]
		offset += chunkLen
		if chunkIndex == 0 && chunkType != glbChunkJSON {
			return errors.New("first chunk is not JSON")
		}
		switch chunkType {
		case glbChunkJSON:
			if chunkIndex != 0 {
				return errors.New("more than one JSON chunk")
			}
			jsonChunk = chunk
		case glbChunkBIN:
			if hasBIN {
				return errors.New("more than one BIN chunk")
			}
			hasBIN = true
			binLen = chunkLen
		}
		chunkIndex++
	}
	if chunkIndex == 0 || jsonChunk == nil {
		return errors.New("missing JSON chunk")
	}
	if !utf8.Valid(jsonChunk) {
		return errors.New("JSON chunk is not valid UTF-8")
	}

	var doc struct {
		Asset struct {
			Version string `json:"version"`
		} `json:"asset"`
		Buffers []struct {
			ByteLength *int   `json:"byteLength"`
			URI        string `json:"uri"`
		} `json:"buffers"`
		Images []struct {
			URI string `json:"uri"`
		} `json:"images"`
	}
	if err := jsonv2.Unmarshal(jsonChunk, &doc); err != nil {
		return fmt.Errorf("JSON chunk is not a valid glTF document: %w", err)
	}
	if doc.Asset.Version != "2.0" {
		if doc.Asset.Version == "" {
			return errors.New("asset.version is missing")
		}
		return fmt.Errorf("asset.version %q is not 2.0", doc.Asset.Version)
	}
	for i, image := range doc.Images {
		if image.URI != "" && !isDataURI(image.URI) {
			return fmt.Errorf("image %d references an external URI", i)
		}
	}
	for i, buffer := range doc.Buffers {
		if buffer.ByteLength == nil || *buffer.ByteLength <= 0 {
			return fmt.Errorf("buffer %d has no positive byteLength", i)
		}
		if isDataURI(buffer.URI) {
			continue
		}
		if buffer.URI != "" {
			return fmt.Errorf("buffer %d references an external URI", i)
		}
		if i != 0 {
			return fmt.Errorf("buffer %d has no URI and is not the GLB-stored buffer", i)
		}
		if !hasBIN {
			return errors.New("declares a GLB-stored buffer but has no BIN chunk")
		}
		byteLength := *buffer.ByteLength
		if binLen < byteLength {
			return fmt.Errorf("BIN chunk is %d bytes, smaller than the %d-byte buffer", binLen, byteLength)
		}
		if binLen-byteLength > 3 {
			return fmt.Errorf("BIN chunk is %d bytes, more than 3 bytes larger than the %d-byte buffer", binLen, byteLength)
		}
	}
	return nil
}

func isDataURI(uri string) bool {
	return len(uri) >= 5 && strings.EqualFold(uri[:5], "data:")
}
