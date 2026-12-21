package textfold

import (
	"sync"
	"testing"
)

func TestStripMarks(t *testing.T) {
	if got := StripMarks("Zsófia ștefan Țară"); got != "Zsofia stefan Tara" {
		t.Fatalf("got %q", got)
	}
}

// A shared transform.Chain panicked under concurrent use ("slice bounds out
// of range" in transform.String) when live sync and a search folded text at
// the same time.
func TestStripMarksConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				if StripMarks("mesaj de test pentru scriere concurentă ăîâșț") != "mesaj de test pentru scriere concurenta aiast" {
					t.Error("wrong fold")
					return
				}
			}
		}()
	}
	wg.Wait()
}
