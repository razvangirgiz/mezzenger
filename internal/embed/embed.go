// Package embed turns message text into vectors for semantic search.
//
// The default embedder hashes tokens into a fixed vector. It needs no model
// and no network, and it is deterministic. It is a lexical sketch, not a
// neural embedding. Set MEZZENGER_EMBED_CMD or MEZZENGER_EMBED_URL to use a
// local model instead. Set MEZZENGER_EMBED=off to skip vectors and let search
// fall back to the FTS index.
package embed

import (
	"context"
	"encoding/binary"
	"hash/fnv"
	"math"
	"strconv"
	"strings"

	"github.com/razvangirgiz/mezzenger/internal/textfold"
)

// Embedder maps texts to equal-length vectors. Name identifies the vector
// space, so a change of embedder does not mix with vectors already stored.
type Embedder interface {
	Name() string
	Dims() int
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Local is implemented by embedders that run in process and cost little, so
// a caller may embed a whole archive in one go.
type Local interface {
	IsLocal() bool
}

// IsLocal reports that hashing runs in process.
func (HashEmbedder) IsLocal() bool { return true }

// Hash returns the offline embedder used when no external embedder is configured.
func Hash() Embedder { return HashEmbedder{dims: 64} }

// HashEmbedder is a signed feature hash of folded words, word bigrams and
// character trigrams. Equal text produces equal vectors.
type HashEmbedder struct {
	dims int
}

func (h HashEmbedder) dimsOrDefault() int {
	if h.dims <= 0 {
		return 64
	}
	return h.dims
}

func (h HashEmbedder) Name() string {
	return "local-hash-v1:" + strconv.Itoa(h.dimsOrDefault())
}

func (h HashEmbedder) Dims() int { return h.dimsOrDefault() }

func (h HashEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dims := h.dimsOrDefault()
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = hashVector(text, dims)
	}
	return out, nil
}

func hashVector(text string, dims int) []float32 {
	v := make([]float32, dims)
	for _, tok := range tokens(text) {
		sum := fnv32(tok)
		bucket := int(sum % uint32(dims))
		sign := float32(1)
		if (sum/uint32(dims))%2 == 1 {
			sign = -1
		}
		v[bucket] += sign
	}
	return v
}

func fnv32(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// stopwords are dropped so function words do not make unrelated messages look
// close. The list is small on purpose. The hash is a sketch, not a stemmer.
var stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "that": true, "this": true, "with": true,
	"you": true, "are": true, "was": true, "were": true, "have": true, "has": true,
	"not": true, "but": true, "from": true, "your": true, "its": true, "can": true,
	"just": true, "about": true, "into": true, "what": true, "when": true, "how": true,
	"din": true, "pentru": true, "este": true, "sunt": true, "sau": true, "dar": true,
	"care": true, "mai": true, "fost": true, "acest": true, "aceasta": true,
}

func tokens(text string) []string {
	words := strings.Fields(fold(text))
	var kept []string
	var out []string
	for _, w := range words {
		if len([]rune(w)) < 3 || stopwords[w] {
			continue
		}
		kept = append(kept, w)
		out = append(out, "w:"+w)
		r := []rune(w)
		for i := 0; i+3 <= len(r); i++ {
			out = append(out, "t:"+string(r[i:i+3]))
		}
	}
	for i := 0; i+1 < len(kept); i++ {
		out = append(out, "b:"+kept[i]+"_"+kept[i+1])
	}
	return out
}

func fold(s string) string {
	out := textfold.StripMarks(s)
	return strings.ToLower(out)
}

// Normalize returns a unit-length copy of v. A zero vector is copied unchanged.
func Normalize(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return append([]float32(nil), v...)
	}
	inv := float32(1 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

// Dot is the dot product of two vectors. It is cosine similarity when both
// were produced by Normalize.
func Dot(a, b []float32) float64 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	a, b = a[:n], b[:n]
	// Four running sums let the CPU overlap the additions. They stay float64,
	// so scores and their ties do not depend on the order of the values.
	var s0, s1, s2, s3 float64
	for len(a) >= 4 && len(b) >= 4 {
		s0 += float64(a[0]) * float64(b[0])
		s1 += float64(a[1]) * float64(b[1])
		s2 += float64(a[2]) * float64(b[2])
		s3 += float64(a[3]) * float64(b[3])
		a, b = a[4:], b[4:]
	}
	for i := range a {
		s0 += float64(a[i]) * float64(b[i])
	}
	return s0 + s1 + s2 + s3
}

// Encode stores a vector as little-endian float32 bytes.
func Encode(v []float32) []byte {
	buf := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(x))
	}
	return buf
}

// Decode reads a vector written by Encode. A truncated buffer returns nil.
func Decode(b []byte) []float32 {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}
