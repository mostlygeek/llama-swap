package modelmanager

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
)

// ggufHeader is what the memory estimate needs from a GGUF file: scalar
// metadata, per-layer KV head counts and each tensor's byte size. Tensor sizes
// come from the distance between consecutive data offsets, so quantization
// types newer than this code are still measured correctly.
type ggufHeader struct {
	Arch       string
	Meta       map[string]any // scalars, plus the per-layer arrays in layerArrays
	Tensors    []ggufTensor
	DataOffset int64
}

type ggufTensor struct {
	Name string
	Size int64
	Type uint32 // ggml_type
	Ne0  int64  // row length
}

const (
	maxGGUFString = 1 << 20
	maxGGUFArray  = 1 << 26
	maxGGUFItems  = 1 << 17
	maxLayers     = 4096
)

var errNotGGUF = errors.New("not a GGUF file")

type countingReader struct {
	r *bufio.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// parseGGUFHeader reads metadata and tensor infos. fileSize is the full size
// of the file, needed to size the last tensor.
func parseGGUFHeader(r io.Reader, fileSize int64) (*ggufHeader, error) {
	cr := &countingReader{r: bufio.NewReaderSize(io.LimitReader(r, 128<<20), 1<<16)}
	le := binary.LittleEndian
	var fixed struct {
		Magic   [4]byte
		Version uint32
		Tensors uint64
		KVs     uint64
	}
	if err := binary.Read(cr, le, &fixed); err != nil {
		return nil, err
	}
	if string(fixed.Magic[:]) != "GGUF" {
		return nil, errNotGGUF
	}
	if fixed.Version < 2 {
		return nil, fmt.Errorf("unsupported GGUF version %d", fixed.Version)
	}
	if fixed.Tensors > maxGGUFItems || fixed.KVs > maxGGUFItems {
		return nil, errors.New("GGUF header too large")
	}

	h := &ggufHeader{Meta: map[string]any{}}
	retained := 0
	for i := uint64(0); i < fixed.KVs; i++ {
		key, err := readGGUFString(cr)
		if err != nil {
			return nil, err
		}
		var typ uint32
		if err := binary.Read(cr, le, &typ); err != nil {
			return nil, err
		}
		val, err := readGGUFValue(cr, typ, key)
		if err != nil {
			return nil, fmt.Errorf("metadata %s: %w", key, err)
		}
		if a, ok := val.([]int64); ok {
			retained += len(a)
			if retained > maxLayers*8 {
				return nil, errors.New("too many layer array entries")
			}
		}
		if len(key) > 1024 {
			return nil, errors.New("GGUF metadata key too long")
		}
		if val != nil {
			h.Meta[key] = val
		}
	}
	h.Arch, _ = h.Meta["general.architecture"].(string)

	type info struct {
		name   string
		offset uint64
		typ    uint32
		ne0    int64
	}
	infos := make([]info, 0, fixed.Tensors)
	for i := uint64(0); i < fixed.Tensors; i++ {
		name, err := readGGUFString(cr)
		if err != nil {
			return nil, err
		}
		if len(name) > 1024 {
			return nil, errors.New("GGUF tensor name too long")
		}
		var nDims uint32
		if err := binary.Read(cr, le, &nDims); err != nil {
			return nil, err
		}
		if nDims > 8 {
			return nil, fmt.Errorf("tensor %s: %d dims", name, nDims)
		}
		dims := make([]uint64, nDims)
		var typ uint32
		if err := binary.Read(cr, le, dims); err != nil {
			return nil, err
		}
		if err := binary.Read(cr, le, &typ); err != nil {
			return nil, err
		}
		var ne0 int64
		if nDims > 0 {
			ne0 = int64(dims[0])
		}
		var off uint64
		if err := binary.Read(cr, le, &off); err != nil {
			return nil, err
		}
		infos = append(infos, info{name, off, typ, ne0})
	}

	align := int64(32)
	if a, ok := h.Meta["general.alignment"].(uint64); ok && a > 0 {
		if a > 1<<20 || a&(a-1) != 0 {
			return nil, errors.New("invalid GGUF alignment")
		}
		align = int64(a)
	}
	h.DataOffset = (cr.n + align - 1) / align * align

	if fileSize < h.DataOffset {
		return nil, errors.New("truncated GGUF data")
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].offset < infos[j].offset })
	for i, t := range infos {
		end := uint64(fileSize - h.DataOffset)
		if i+1 < len(infos) {
			end = infos[i+1].offset
		}
		if end <= t.offset || end > uint64(fileSize-h.DataOffset) {
			return nil, fmt.Errorf("tensor %s: offset beyond file", t.name)
		}
		h.Tensors = append(h.Tensors, ggufTensor{Name: t.name, Size: int64(end - t.offset), Type: t.typ, Ne0: t.ne0})
	}
	return h, nil
}

func readGGUFString(r io.Reader) (string, error) {
	var n uint64
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return "", err
	}
	if n > maxGGUFString {
		return "", errors.New("GGUF string too long")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

var ggufScalarSize = map[uint32]int64{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

// layerArrays are the per-layer metadata arrays the estimate reads.
var layerArrays = []string{".attention.head_count_kv", ".attention.sliding_window_pattern", ".attention.recurrent_layers"}

// readGGUFValue returns scalars as uint64/int64/float64/bool/string. Integer
// or bool arrays of a key in layerArrays are returned as []int64; other
// arrays are skipped (nil).
func readGGUFValue(r io.Reader, typ uint32, key string) (any, error) {
	le := binary.LittleEndian
	switch typ {
	case 8:
		return readGGUFString(r)
	case 9:
		var et uint32
		var n uint64
		if err := binary.Read(r, le, &et); err != nil {
			return nil, err
		}
		if err := binary.Read(r, le, &n); err != nil {
			return nil, err
		}
		if n > maxGGUFArray {
			return nil, errors.New("GGUF array too long")
		}
		keep := et != 8 && et != 9 && slices.ContainsFunc(layerArrays, func(s string) bool { return strings.HasSuffix(key, s) })
		if keep && n > maxLayers {
			return nil, errors.New("too many GGUF layers")
		}
		if size, ok := ggufScalarSize[et]; ok && !keep {
			_, err := io.CopyN(io.Discard, r, size*int64(n))
			return nil, err
		}
		if et == 8 && n > 1<<21 {
			return nil, errors.New("too many strings")
		}
		var vals []int64
		for i := uint64(0); i < n; i++ {
			if et == 8 {
				var sl uint64
				if err := binary.Read(r, le, &sl); err != nil {
					return nil, err
				}
				if sl > maxGGUFString {
					return nil, errors.New("GGUF string too long")
				}
				if _, err := io.CopyN(io.Discard, r, int64(sl)); err != nil {
					return nil, err
				}
				continue
			}
			if et == 9 {
				return nil, errors.New("nested GGUF arrays are not supported")
			}
			v, err := readGGUFValue(r, et, "")
			if err != nil {
				return nil, err
			}
			if keep {
				vals = append(vals, toInt64(v))
			}
		}
		if keep {
			return vals, nil
		}
		return nil, nil
	}
	size, ok := ggufScalarSize[typ]
	if !ok {
		return nil, fmt.Errorf("unknown GGUF value type %d", typ)
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	switch typ {
	case 0:
		return uint64(b[0]), nil
	case 1:
		return int64(int8(b[0])), nil
	case 2:
		return uint64(le.Uint16(b)), nil
	case 3:
		return int64(int16(le.Uint16(b))), nil
	case 4:
		return uint64(le.Uint32(b)), nil
	case 5:
		return int64(int32(le.Uint32(b))), nil
	case 6:
		return float64(math.Float32frombits(le.Uint32(b))), nil
	case 7:
		return b[0] != 0, nil
	case 10:
		return le.Uint64(b), nil
	case 11:
		return int64(le.Uint64(b)), nil
	default:
		return math.Float64frombits(le.Uint64(b)), nil
	}
}

func toInt64(v any) int64 {
	switch x := v.(type) {
	case uint64:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	case bool:
		if x {
			return 1
		}
	}
	return 0
}
