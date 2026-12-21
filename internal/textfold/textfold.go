// Package textfold removes diacritics. A transform.Chain keeps state while it
// runs, so one shared chain used from several goroutines races and can panic
// (live sync folds new messages while a search folds its query). Each call
// takes its own chain from a pool.
package textfold

import (
	"sync"
	"unicode"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

var pool = sync.Pool{New: func() any {
	return transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
}}

// StripMarks returns s without combining marks ("ș" becomes "s"), or s when
// it cannot be transformed. It does not change case.
func StripMarks(s string) string {
	t := pool.Get().(transform.Transformer)
	t.Reset()
	out, _, err := transform.String(t, s)
	pool.Put(t)
	if err != nil {
		return s
	}
	return out
}
