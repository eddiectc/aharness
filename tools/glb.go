package tools

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Binary glTF (GLB) container constants from the glTF 2.0 specification.
const (
	glbMagic     = 0x46546C67 // "glTF" little-endian
	glbVersion   = 2
	glbChunkJSON = 0x4E4F534A // "JSON"
	glbChunkBIN  = 0x004E4942 // "BIN\x00"
)

type glbDocument struct {
	Asset       glbAsset          `json:"asset"`
	Scene       *int              `json:"scene"`
	Scenes      []glbScene        `json:"scenes"`
	Nodes       []glbNode         `json:"nodes"`
	Meshes      []glbMesh         `json:"meshes"`
	Materials   []json.RawMessage `json:"materials"`
	Accessors   []glbAccessor     `json:"accessors"`
	BufferViews []glbBufferView   `json:"bufferViews"`
	Buffers     []glbBuffer       `json:"buffers"`
	Images      []glbImage        `json:"images"`
	Skins       []glbSkin         `json:"skins"`
	Cameras     []json.RawMessage `json:"cameras"`
}

type glbAsset struct {
	Version string `json:"version"`
}

type glbScene struct {
	Nodes []int `json:"nodes"`
}

type glbNode struct {
	Mesh     *int  `json:"mesh"`
	Skin     *int  `json:"skin"`
	Camera   *int  `json:"camera"`
	Children []int `json:"children"`
}

type glbMesh struct {
	Primitives []glbPrimitive `json:"primitives"`
}

type glbPrimitive struct {
	Attributes map[string]int   `json:"attributes"`
	Indices    *int             `json:"indices"`
	Material   *int             `json:"material"`
	Targets    []map[string]int `json:"targets"`
}

type glbAccessor struct {
	BufferView    *int               `json:"bufferView"`
	ByteOffset    int                `json:"byteOffset"`
	ComponentType int                `json:"componentType"`
	Count         int                `json:"count"`
	Type          string             `json:"type"`
	Sparse        *glbAccessorSparse `json:"sparse"`
}

type glbAccessorSparse struct {
	Count   int                     `json:"count"`
	Indices *glbSparseBufferViewRef `json:"indices"`
	Values  *glbSparseBufferViewRef `json:"values"`
}

type glbSparseBufferViewRef struct {
	BufferView *int `json:"bufferView"`
}

type glbBufferView struct {
	Buffer     *int `json:"buffer"`
	ByteOffset int  `json:"byteOffset"`
	ByteLength *int `json:"byteLength"`
	ByteStride *int `json:"byteStride"`
}

type glbBuffer struct {
	ByteLength *int   `json:"byteLength"`
	URI        string `json:"uri"`
}

type glbImage struct {
	URI        string `json:"uri"`
	BufferView *int   `json:"bufferView"`
}

type glbSkin struct {
	InverseBindMatrices *int  `json:"inverseBindMatrices"`
	Skeleton            *int  `json:"skeleton"`
	Joints              []int `json:"joints"`
}

// validateGLB checks that data is a structurally sound, self-contained glTF
// 2.0 binary container: a matching header, 4-byte aligned chunks, a first JSON
// chunk with asset.version 2.0, a BIN chunk matching the GLB-stored buffer, no
// external URIs, valid base64 data URIs, and in-range core references between
// buffers, buffer views, accessors, images, meshes, nodes, scenes, and skins.
// It is a structural check, not a full glTF schema validator.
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

	var doc glbDocument
	if err := jsonv2.Unmarshal(jsonChunk, &doc); err != nil {
		return fmt.Errorf("JSON chunk is not a valid glTF document: %w", err)
	}
	if doc.Asset.Version != "2.0" {
		if doc.Asset.Version == "" {
			return errors.New("asset.version is missing")
		}
		return fmt.Errorf("asset.version %q is not 2.0", doc.Asset.Version)
	}

	bufferSizes := make([]int, len(doc.Buffers))
	for i, buffer := range doc.Buffers {
		if buffer.ByteLength == nil || *buffer.ByteLength <= 0 {
			return fmt.Errorf("buffer %d has no positive byteLength", i)
		}
		size := *buffer.ByteLength
		switch {
		case buffer.URI == "":
			if i != 0 {
				return fmt.Errorf("buffer %d has no URI and is not the GLB-stored buffer", i)
			}
			if !hasBIN {
				return errors.New("declares a GLB-stored buffer but has no BIN chunk")
			}
			if binLen < size {
				return fmt.Errorf("BIN chunk is %d bytes, smaller than the %d-byte buffer", binLen, size)
			}
			if binLen-size > 3 {
				return fmt.Errorf("BIN chunk is %d bytes, more than 3 bytes larger than the %d-byte buffer", binLen, size)
			}
		case isDataURI(buffer.URI):
			got, err := validateGLBDataURI(buffer.URI)
			if err != nil {
				return fmt.Errorf("buffer %d: %w", i, err)
			}
			if got != size {
				return fmt.Errorf("buffer %d data URI is %d bytes, want the %d-byte buffer", i, got, size)
			}
		default:
			return fmt.Errorf("buffer %d references an external URI", i)
		}
		bufferSizes[i] = size
	}

	for i, view := range doc.BufferViews {
		if view.Buffer == nil {
			return fmt.Errorf("bufferView %d has no buffer", i)
		}
		if err := checkGLBIndex("buffer", *view.Buffer, len(doc.Buffers)); err != nil {
			return err
		}
		if view.ByteLength == nil || *view.ByteLength <= 0 {
			return fmt.Errorf("bufferView %d has no positive byteLength", i)
		}
		if view.ByteOffset < 0 {
			return fmt.Errorf("bufferView %d has a negative byteOffset", i)
		}
		bufferSize := bufferSizes[*view.Buffer]
		if view.ByteOffset > bufferSize || *view.ByteLength > bufferSize-view.ByteOffset {
			return fmt.Errorf("bufferView %d exceeds the %d-byte buffer", i, bufferSize)
		}
		if view.ByteStride != nil && *view.ByteStride <= 0 {
			return fmt.Errorf("bufferView %d has a non-positive byteStride", i)
		}
	}

	for i, accessor := range doc.Accessors {
		if accessor.Count < 1 {
			return fmt.Errorf("accessor %d has no positive count", i)
		}
		if accessor.ByteOffset < 0 {
			return fmt.Errorf("accessor %d has a negative byteOffset", i)
		}
		componentSize, ok := glbComponentSize(accessor.ComponentType)
		if !ok {
			return fmt.Errorf("accessor %d has unsupported componentType %d", i, accessor.ComponentType)
		}
		components, ok := glbTypeComponents(accessor.Type)
		if !ok {
			return fmt.Errorf("accessor %d has unsupported type %q", i, accessor.Type)
		}
		if accessor.BufferView == nil {
			if err := validateGLBSparse(i, accessor, len(doc.BufferViews)); err != nil {
				return err
			}
			continue
		}
		if err := checkGLBIndex("accessor bufferView", *accessor.BufferView, len(doc.BufferViews)); err != nil {
			return err
		}
		view := doc.BufferViews[*accessor.BufferView]
		stride := componentSize * components
		if view.ByteStride != nil {
			if *view.ByteStride < componentSize*components {
				return fmt.Errorf("bufferView %d byteStride %d is smaller than the accessor element size", *accessor.BufferView, *view.ByteStride)
			}
			stride = *view.ByteStride
		}
		offset := int64(accessor.ByteOffset)
		viewLen := int64(*view.ByteLength)
		element := int64(componentSize * components)
		if offset > viewLen || viewLen-offset < element {
			return fmt.Errorf("accessor %d exceeds bufferView %d", i, *accessor.BufferView)
		}
		maxCount := (viewLen-offset-element)/int64(stride) + 1
		if int64(accessor.Count) > maxCount {
			return fmt.Errorf("accessor %d exceeds bufferView %d", i, *accessor.BufferView)
		}
		if err := validateGLBSparse(i, accessor, len(doc.BufferViews)); err != nil {
			return err
		}
	}

	for i, image := range doc.Images {
		hasURI := image.URI != ""
		hasView := image.BufferView != nil
		if !hasURI && !hasView {
			return fmt.Errorf("image %d has neither uri nor bufferView", i)
		}
		if hasURI {
			if !isDataURI(image.URI) {
				return fmt.Errorf("image %d references an external URI", i)
			}
			n, err := validateGLBDataURI(image.URI)
			if err != nil {
				return fmt.Errorf("image %d: %w", i, err)
			}
			if n == 0 {
				return fmt.Errorf("image %d has an empty data URI", i)
			}
		}
		if hasView {
			if err := checkGLBIndex("image bufferView", *image.BufferView, len(doc.BufferViews)); err != nil {
				return err
			}
		}
	}

	for i, mesh := range doc.Meshes {
		if len(mesh.Primitives) == 0 {
			return fmt.Errorf("mesh %d has no primitives", i)
		}
		for j, primitive := range mesh.Primitives {
			for _, idx := range primitive.Attributes {
				if err := checkGLBIndex("primitive attribute accessor", idx, len(doc.Accessors)); err != nil {
					return fmt.Errorf("mesh %d primitive %d: %w", i, j, err)
				}
			}
			if primitive.Indices != nil {
				if err := checkGLBIndex("primitive indices accessor", *primitive.Indices, len(doc.Accessors)); err != nil {
					return fmt.Errorf("mesh %d primitive %d: %w", i, j, err)
				}
			}
			if primitive.Material != nil {
				if err := checkGLBIndex("primitive material", *primitive.Material, len(doc.Materials)); err != nil {
					return fmt.Errorf("mesh %d primitive %d: %w", i, j, err)
				}
			}
			for _, target := range primitive.Targets {
				for _, idx := range target {
					if err := checkGLBIndex("primitive target accessor", idx, len(doc.Accessors)); err != nil {
						return fmt.Errorf("mesh %d primitive %d: %w", i, j, err)
					}
				}
			}
		}
	}

	for i, node := range doc.Nodes {
		if node.Mesh != nil {
			if err := checkGLBIndex("node mesh", *node.Mesh, len(doc.Meshes)); err != nil {
				return fmt.Errorf("node %d: %w", i, err)
			}
		}
		if node.Skin != nil {
			if err := checkGLBIndex("node skin", *node.Skin, len(doc.Skins)); err != nil {
				return fmt.Errorf("node %d: %w", i, err)
			}
		}
		if node.Camera != nil {
			if err := checkGLBIndex("node camera", *node.Camera, len(doc.Cameras)); err != nil {
				return fmt.Errorf("node %d: %w", i, err)
			}
		}
		for _, child := range node.Children {
			if err := checkGLBIndex("node child", child, len(doc.Nodes)); err != nil {
				return fmt.Errorf("node %d: %w", i, err)
			}
		}
	}

	for i, scene := range doc.Scenes {
		for _, node := range scene.Nodes {
			if err := checkGLBIndex("scene node", node, len(doc.Nodes)); err != nil {
				return fmt.Errorf("scene %d: %w", i, err)
			}
		}
	}
	if doc.Scene != nil && (*doc.Scene < 0 || *doc.Scene >= len(doc.Scenes)) {
		return fmt.Errorf("scene index %d is out of range for %d scenes", *doc.Scene, len(doc.Scenes))
	}

	for i, skin := range doc.Skins {
		if skin.InverseBindMatrices != nil {
			if err := checkGLBIndex("skin inverseBindMatrices", *skin.InverseBindMatrices, len(doc.Accessors)); err != nil {
				return fmt.Errorf("skin %d: %w", i, err)
			}
		}
		if skin.Skeleton != nil {
			if err := checkGLBIndex("skin skeleton", *skin.Skeleton, len(doc.Nodes)); err != nil {
				return fmt.Errorf("skin %d: %w", i, err)
			}
		}
		for _, joint := range skin.Joints {
			if err := checkGLBIndex("skin joint", joint, len(doc.Nodes)); err != nil {
				return fmt.Errorf("skin %d: %w", i, err)
			}
		}
	}
	return nil
}

func validateGLBSparse(accessorIndex int, accessor glbAccessor, viewCount int) error {
	if accessor.Sparse == nil {
		return nil
	}
	for _, ref := range []struct {
		name string
		ref  *glbSparseBufferViewRef
	}{
		{"sparse indices", accessor.Sparse.Indices},
		{"sparse values", accessor.Sparse.Values},
	} {
		if ref.ref == nil || ref.ref.BufferView == nil {
			continue
		}
		if err := checkGLBIndex(ref.name, *ref.ref.BufferView, viewCount); err != nil {
			return fmt.Errorf("accessor %d: %w", accessorIndex, err)
		}
	}
	return nil
}

func checkGLBIndex(name string, idx, count int) error {
	if idx < 0 || idx >= count {
		return fmt.Errorf("%s index %d is out of range for %d entries", name, idx, count)
	}
	return nil
}

func glbComponentSize(componentType int) (int, bool) {
	switch componentType {
	case 5120, 5121:
		return 1, true
	case 5122, 5123:
		return 2, true
	case 5125, 5126:
		return 4, true
	default:
		return 0, false
	}
}

func glbTypeComponents(kind string) (int, bool) {
	switch kind {
	case "SCALAR":
		return 1, true
	case "VEC2":
		return 2, true
	case "VEC3":
		return 3, true
	case "VEC4", "MAT2":
		return 4, true
	case "MAT3":
		return 9, true
	case "MAT4":
		return 16, true
	default:
		return 0, false
	}
}

// validateGLBDataURI checks one embedded data URI and returns its decoded
// length. Base64 payloads use standard padding; other payloads decode as
// percent-encoded bytes. External URIs are never fetched.
func validateGLBDataURI(uri string) (int, error) {
	if !isDataURI(uri) {
		return 0, errors.New("not a data URI")
	}
	comma := strings.IndexByte(uri, ',')
	if comma < 0 {
		return 0, errors.New("malformed data URI")
	}
	meta := strings.ToLower(uri[:comma])
	payload := uri[comma+1:]
	if strings.HasSuffix(meta, ";base64") {
		decoded, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return 0, errors.New("invalid base64 data URI payload")
		}
		return len(decoded), nil
	}
	decoded, err := url.PathUnescape(payload)
	if err != nil {
		return 0, errors.New("invalid percent-encoded data URI payload")
	}
	return len(decoded), nil
}

func isDataURI(uri string) bool {
	return len(uri) >= 5 && strings.EqualFold(uri[:5], "data:")
}
