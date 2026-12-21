package live

import "log"

// Recover logs a panic from a live goroutine and lets the goroutine exit.
// Call it with defer. The process stays up; the caller decides what restarts.
func Recover(where string) {
	r := recover()
	if r == nil {
		return
	}
	log.Printf("live: %s panicked: %v", where, r)
}
