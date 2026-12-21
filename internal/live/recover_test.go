package live

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
)

func TestRecoverLogsPanic(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	func() {
		defer Recover("unit")
		panic("boom")
	}()
	if !strings.Contains(buf.String(), "unit") || !strings.Contains(buf.String(), "boom") {
		t.Fatalf("log: %s", buf.String())
	}
}
