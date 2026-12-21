package store

import (
	"context"
	"errors"
	"math"
	"math/bits"
	"sort"
	"unicode"
	"unicode/utf8"
)

// An alternative spelling can satisfy one concept at most. Keep only the
// first assignment of overlapping forms so repetitions cannot inflate scores.
type archiveVocabulary map[string]uint32

func archiveForms(groups [][]string) (archiveVocabulary, error) {
	if len(groups) == 0 || len(groups) > 18 {
		return nil, errors.New("expected 1 to 18 concepts")
	}
	words := archiveVocabulary{}
	for i, forms := range groups {
		if len(forms) == 0 || len(forms) > 16 {
			return nil, errors.New("expected 1 to 16 forms per concept")
		}
		for _, form := range forms {
			if form == "" || len(form) > 40*utf8.UTFMax || utf8.RuneCountInString(form) > 40 {
				return nil, errors.New("expected 1 to 40 characters per form")
			}
			for _, r := range form {
				if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
					return nil, errors.New("use one alphanumeric word per form")
				}
			}
			word := Fold(form)
			if words[word] == 0 {
				words[word] = 1 << i
			}
		}
	}
	return words, nil
}

func (words archiveVocabulary) mask(text string) uint32 {
	var matched uint32
	for _, token := range NameWords(text) {
		matched |= words[token]
	}
	return matched
}

type archiveCandidate struct {
	chat, id string
	matched  uint32
	score    float64
}

// ArchiveConcepts is only for the isolated reader. Read visibility, rank
// candidates and fetch their original text within one SQLite snapshot.
func (s *Store) ArchiveConcepts(ctx context.Context, groups [][]string, since, until int64, limit int) (HybridResult, bool, error) {
	var out HybridResult
	if s.db.snapshot == nil || limit < 1 || limit > 50 {
		return out, false, errors.New("expected a bounded archive snapshot search")
	}
	words, err := archiveForms(groups)
	if err != nil {
		return out, false, err
	}
	rules, err := s.ArchiveVisibility(ctx)
	if err != nil {
		return out, false, err
	}
	where := []string{"c.kind='individual'", "m.kind='text'", "m.ts >= ?"}
	args := []any{since}
	if until > 0 {
		where = append(where, "m.ts < ?")
		args = append(args, until)
	}
	where, args = excludeSearchRows(where, args, rules.PrivateChats, rules.PrivateContacts)
	const maxRows, maxBytes, maxText = 50000, 32 << 20, 64 << 10
	// Cap each message before copying it into Go. Ignore oversize rows entirely
	// so a prefix of a cut word cannot turn into a token match.
	rows, err := s.db.QueryContext(ctx, `SELECT m.chat_id,m.id,substr(CAST(m.text AS BLOB),1,?),c.name
   FROM messages m JOIN chats c ON c.id=m.chat_id`+searchWhere(where)+
		" ORDER BY m.ts DESC, m.chat_id DESC, m.id DESC LIMIT ?", append(append([]any{maxText + 1}, args...), maxRows+1)...)
	if err != nil {
		return out, false, err
	}
	defer rows.Close()
	var candidates []archiveCandidate
	counts := make([]int, len(groups))
	names := map[string]uint32{}
	var scanned, size int
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return out, false, err
		}
		var hit archiveCandidate
		var text, name string
		if err := rows.Scan(&hit.chat, &hit.id, &text, &name); err != nil {
			return out, false, err
		}
		size += len(text)
		if scanned >= maxRows || size > maxBytes {
			out.LexicalCapped = true
			break
		}
		scanned++
		if len(text) > maxText {
			out.LexicalCapped = true
			continue
		}
		hit.matched = words.mask(text)
		if hit.matched == 0 {
			continue
		}
		if _, ok := names[hit.chat]; !ok {
			names[hit.chat] = words.mask(name)
		}
		for m := hit.matched; m != 0; m &= m - 1 {
			counts[bits.TrailingZeros32(m)]++
		}
		candidates = append(candidates, hit)
	}
	if err := rows.Err(); err != nil {
		return out, false, err
	}
	if err := rows.Close(); err != nil {
		return out, false, err
	}
	weights := make([]float64, len(groups))
	for j, n := range counts {
		weights[j] = 5 + min(6.0, math.Log2(float64(scanned+1)/float64(n+1)))
	}
	for i := range candidates {
		c := &candidates[i]
		for m := c.matched; m != 0; m &= m - 1 {
			c.score += weights[bits.TrailingZeros32(m)]
		}
		// A chat name can only corroborate a message that already matches.
		if names[c.chat]&^c.matched != 0 {
			c.score++
		}
	}
	// Equal scores retain the deterministic newest-first database order.
	higher := func(i, j int) bool { return candidates[i].score > candidates[j].score }
	sort.SliceStable(candidates, higher)
	// Give the strongest representative of each concept and chat a small
	// advantage. Keep the combined bonus below the value of one more term,
	// so breadth alone cannot displace an otherwise stronger match.
	var covered uint32
	seen := map[string]bool{}
	for i := range candidates {
		c := &candidates[i]
		if c.matched&^covered != 0 {
			c.score += 2
			covered |= c.matched
		}
		if !seen[c.chat] {
			c.score++
			seen[c.chat] = true
		}
	}
	sort.SliceStable(candidates, higher)
	for _, c := range candidates[:min(len(candidates), limit)] {
		msg, err := s.Message(ctx, c.chat, c.id)
		if err != nil {
			return HybridResult{}, false, err
		}
		out.Hits = append(out.Hits, HybridHit{Message: *msg, LexicalRank: len(out.Hits) + 1, Score: c.score})
	}
	return out, len(candidates) > limit, ctx.Err()
}
