package usage

import (
	"cmp"
	"encoding/base64"
	"encoding/binary"
	"math"
	"strconv"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/tidwall/gjson"
)

// ReadResults reads what task made from a complete JSON response, or from the
// status of a finished background job. It returns nil if that says nothing. The
// upstream does not have to be known: servers that answer the same endpoint add
// different fields, and only those found are set.
func ReadResults(task hint.Task, body []byte) store.TaskResults {
	// Query the count and first vector directly. Parsing the full document
	// as a string would copy every vector in a batch a second time.
	switch task {
	case hint.TaskEmbedding:
		return nilIfZero(readEmbeddingResults(body))
	case hint.TaskImageGeneration, hint.TaskImageEdit:
		return nilIfZero(readImageResults(gjson.ParseBytes(body)))
	case hint.TaskVideoGeneration:
		return nilIfZero(readVideoResults(gjson.ParseBytes(body)))
	}
	return nil
}

func nilIfZero[T interface {
	comparable
	store.TaskResults
}](r T) store.TaskResults {
	var zero T
	if r == zero {
		return nil
	}
	return r
}

func readEmbeddingResults(body []byte) store.EmbeddingResults {
	r := store.EmbeddingResults{Count: positiveInt(gjson.GetBytes(body, "data.#"))}
	switch first := gjson.GetBytes(body, "data.0.embedding"); {
	case first.IsArray():
		r.Dimensions = positiveInt(first.Get("#"))
	case first.Type == gjson.String: // base64 of 32 bit floats
		r.Dimensions = base64.RawStdEncoding.DecodedLen(len(strings.TrimRight(first.Str, "="))) / 4
	}
	return r
}

func readImageResults(doc gjson.Result) store.ImageResults {
	var images gjson.Result
	steps := 0
	switch {
	case doc.Get("data").IsArray(): // /v1/images
		images = doc.Get("data")
	case doc.Get("images").IsArray(): // /sdapi/v1
		images = doc.Get("images")
		steps = positiveInt(gjson.Get(doc.Get("info").String(), "steps"))
	default: // a job of /sdcpp/v1
		images = doc.Get("result.images")
	}

	first := images.Get("0")
	encoded := first.String()
	if first.IsObject() {
		encoded = first.Get("b64_json").String()
	}
	info := readGenerationInfo(first.Get("generation_info").String())
	// The image itself is the most certain.
	size := cmp.Or(pngSize(encoded), info.size, readSize(doc.Get("size").String()))
	return store.ImageResults{
		Count:  positiveInt(images.Get("#")),
		Width:  size.width,
		Height: size.height,
		Steps:  cmp.Or(info.steps, steps),
	}
}

func readVideoResults(doc gjson.Result) store.VideoResults {
	result := doc.Get("result") // a job of /sdcpp/v1, the rest is /v1/videos
	info := readGenerationInfo(result.Get("generation_info").String())
	size := cmp.Or(info.size, readSize(doc.Get("size").String()))
	r := store.VideoResults{
		Width:   size.width,
		Height:  size.height,
		Steps:   cmp.Or(info.steps, positiveInt(doc.Get("steps_total"))),
		Frames:  positiveInt(result.Get("frame_count")),
		FPS:     positive(result.Get("fps")),
		Seconds: positive(doc.Get("seconds")),
	}
	if r.Frames > 0 && r.FPS > 0 {
		r.Seconds = math.Round(100*float64(r.Frames)/r.FPS) / 100
	}
	return r
}

// positive returns 0 for a value that says nothing.
func positive(value gjson.Result) float64 {
	if v := value.Float(); v > 0 && !math.IsInf(v, 0) {
		return v
	}
	return 0
}

func positiveInt(value gjson.Result) int {
	return int(min(positive(value), math.MaxInt32))
}

type pixelSize struct{ width, height int }

// readSize reads a size like "512x320".
func readSize(size string) pixelSize {
	w, h, _ := strings.Cut(size, "x")
	width, errW := strconv.Atoi(w)
	height, errH := strconv.Atoi(h)
	if errW != nil || errH != nil || width <= 0 || height <= 0 {
		return pixelSize{}
	}
	return pixelSize{width, height}
}

type generationInfo struct {
	size  pixelSize
	steps int
}

// readGenerationInfo reads the "var" block at the start of
// stable-diffusion.cpp's generation_info.
func readGenerationInfo(info string) generationInfo {
	_, info, found := strings.Cut(info, "var {")
	if !found {
		return generationInfo{}
	}
	info, _, _ = strings.Cut(info, "\n}")
	// The newlines are part of the match because the text can be cut off in the
	// middle of a number. A prompt cannot match: its newlines are escaped.
	number := func(name string) int {
		_, value, _ := strings.Cut(info, "\n    "+name+" = ")
		value, _, complete := strings.Cut(value, "\n")
		v, err := strconv.Atoi(value)
		if !complete || err != nil {
			return 0
		}
		return max(v, 0)
	}
	r := generationInfo{steps: number("steps")}
	if width, height := number("width"), number("height"); width > 0 && height > 0 {
		r.size = pixelSize{width, height}
	}
	return r
}

// pngSize reads the size from the start of a base64 encoded PNG.
func pngSize(encoded string) pixelSize {
	if strings.HasPrefix(encoded, "data:") {
		_, encoded, _ = strings.Cut(encoded, ",")
	}
	const headerLen = 24 // signature, then the length, type and size of IHDR
	n := base64.StdEncoding.EncodedLen(headerLen)
	if len(encoded) < n {
		return pixelSize{}
	}
	header, err := base64.StdEncoding.DecodeString(encoded[:n])
	if err != nil || len(header) < headerLen || string(header[:8]) != "\x89PNG\r\n\x1a\n" || string(header[12:16]) != "IHDR" {
		return pixelSize{}
	}
	return pixelSize{int(binary.BigEndian.Uint32(header[16:])), int(binary.BigEndian.Uint32(header[20:]))}
}
