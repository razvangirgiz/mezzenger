package embed

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestHashEmbedderIsDeterministicAndSeparatesTopics(t *testing.T) {
	h := Hash()
	ctx := context.Background()
	first, err := h.Embed(ctx, []string{"I want to adopt the puppy"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.Embed(ctx, []string{"I want to adopt the puppy", "the invoice for transport is attached"})
	if err != nil {
		t.Fatal(err)
	}
	if h.Name() != "local-hash-v1:64" || h.Dims() != 64 {
		t.Fatalf("name %s dims %d", h.Name(), h.Dims())
	}
	if len(first[0]) != 64 || len(second[0]) != 64 {
		t.Fatalf("dims: %d %d", len(first[0]), len(second[0]))
	}
	for i := range first[0] {
		if first[0][i] != second[0][i] {
			t.Fatalf("same text produced different vectors at %d", i)
		}
	}
	adopt := Normalize(second[0])
	invoice := Normalize(second[1])
	again, err := h.Embed(ctx, []string{"can I adopt that puppy"})
	if err != nil {
		t.Fatal(err)
	}
	query := Normalize(again[0])
	if Dot(query, adopt) <= Dot(query, invoice) {
		t.Fatalf("adopt score %f is not above invoice score %f", Dot(query, adopt), Dot(query, invoice))
	}
	roundTrip := Decode(Encode(adopt))
	if len(roundTrip) != len(adopt) || math.Abs(float64(roundTrip[0]-adopt[0])) > 1e-6 {
		t.Fatalf("round trip: %v vs %v", roundTrip[0], adopt[0])
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("MEZZENGER_EMBED", "")
	t.Setenv("MEZZENGER_EMBED_CMD", "")
	t.Setenv("MEZZENGER_EMBED_URL", "")
	emb, disabled := FromEnv()
	if disabled || emb.Name() != "local-hash-v1:64" {
		t.Fatalf("default: disabled=%v name=%v", disabled, nameOf(emb))
	}

	t.Setenv("MEZZENGER_EMBED_URL", "http://127.0.0.1:9/v1/embeddings")
	t.Setenv("MEZZENGER_EMBED_MODEL", "bge")
	emb, disabled = FromEnv()
	if disabled || emb.Name() != "http:bge@127.0.0.1:9" {
		t.Fatalf("url: disabled=%v name=%s", disabled, nameOf(emb))
	}

	t.Setenv("MEZZENGER_EMBED_CMD", "/usr/bin/embed --local")
	emb, disabled = FromEnv()
	if disabled || emb.Name() != "cmd:/usr/bin/embed --local" {
		t.Fatalf("cmd should win: disabled=%v name=%s", disabled, nameOf(emb))
	}

	t.Setenv("MEZZENGER_EMBED", "off")
	emb, disabled = FromEnv()
	if !disabled || emb != nil {
		t.Fatalf("off: disabled=%v emb=%v", disabled, emb)
	}
}

func TestHTTPEmbedder(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"index":1,"embedding":[0,1]},{"index":0,"embedding":[1,0]}]}`))
	}))
	defer server.Close()
	emb := &HTTPEmbedder{URL: server.URL, Model: "tiny", APIKey: "secret", Client: server.Client()}
	got, err := emb.Embed(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer secret" {
		t.Fatalf("auth: %q", gotAuth)
	}
	if len(got) != 2 || got[0][0] != 1 || got[1][1] != 1 {
		t.Fatalf("vectors: %#v", got)
	}
	if emb.Name() == "" || emb.Dims() != 2 {
		t.Fatalf("name %s dims %d", emb.Name(), emb.Dims())
	}
}

func TestCommandEmbedder(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	script := filepath.Join(t.TempDir(), "embed.py")
	body := `import json,sys
data=json.load(sys.stdin)
out=[]
for text in data["texts"]:
    out.append([1.0, 0.0] if "puppy" in text else [0.0, 1.0])
json.dump({"vectors": out}, sys.stdout)
`
	if err = os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	emb := &CommandEmbedder{Command: python + " " + script}
	got, err := emb.Embed(context.Background(), []string{"adopt the puppy", "invoice"})
	if err != nil {
		t.Fatal(err)
	}
	if got[0][0] != 1 || got[1][1] != 1 {
		t.Fatalf("vectors: %#v", got)
	}
}

func nameOf(e Embedder) string {
	if e == nil {
		return ""
	}
	return e.Name()
}

func TestDotMatchesASimpleSum(t *testing.T) {
	for n := range 11 {
		a, b := make([]float32, n), make([]float32, n+2)
		var want float64
		for i := range a {
			a[i], b[i] = float32(i+1), float32(2*i-3)
			want += float64(a[i]) * float64(b[i])
		}
		if got := Dot(a, b); got != want {
			t.Errorf("n=%d: got %v, want %v", n, got, want)
		}
		if got := Dot(b, a); got != want {
			t.Errorf("n=%d, longer first: got %v, want %v", n, got, want)
		}
	}
}
