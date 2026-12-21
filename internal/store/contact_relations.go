package store

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Keep the general name and ranking vocabulary unchanged: some French
// relationship words can also be names or ordinary words in other languages.
var frenchRelations = map[string][]string{
	"mother": {"mere", "maman"}, "father": {"pere", "papa"},
	"wife": {"femme", "epouse"}, "husband": {"mari", "epoux"},
	"sister": {"sœur", "soeur"}, "brother": {"frere"},
	"daughter": {"fille"}, "son": {"fils"}, "aunt": {"tante"}, "uncle": {"oncle"},
	"cousin": {"cousine"}, "partner": {"partenaire", "conjoint", "conjointe"},
}

func relationWords(role string) []string {
	return slices.Concat(relationshipsTable[role], frenchRelations[role])
}

func contactRole(word string) string {
	if r := RelationOf(word); r != "" {
		return r
	}
	for role, words := range frenchRelations {
		if slices.Contains(words, word) {
			return role
		}
	}
	return ""
}

type contactQuery struct {
	role    string
	terms   nameQuery
	anchors map[string]bool
}

func (d *contactDirectory) parseContactQuery(text string) contactQuery {
	var q contactQuery
	var terms []string
	for _, w := range NameWords(text) {
		if role := contactRole(w); role != "" && q.role == "" {
			q.role = role
			continue
		}
		switch w {
		case "s", "le", "la", "du", "des", "persoana", "person", "cheama", "numeste":
			continue
		}
		if !IsQueryStopword(w) {
			terms = append(terms, w)
		}
	}
	q.terms = newNameQuery(strings.Join(terms, " "))
	if q.role == "" || len(terms) == 0 {
		return q
	}
	q.anchors = map[string]bool{}
	for id, c := range d.people {
		if c.Kind != "contact" {
			continue
		}
		if q.terms.matchesWords(c.Name) || slices.ContainsFunc(d.aliases[id], func(a ContactEvidence) bool {
			return q.terms.matchesWords(strings.TrimPrefix(a.Text, "p:"))
		}) {
			q.anchors[id] = true
		}
	}
	return q
}

// A saved note may contain the genitive even when the query uses a base name.
func (q contactQuery) matchesDescription(words []string) bool {
	for _, w := range words {
		words = append(words, InflectionForms(w)[1:]...)
	}
	return q.terms.containsTerms(words)
}

func (q contactQuery) describes(text string) bool {
	if q.role == "" {
		return q.matchesDescription(NameWords(text))
	}
	words := NameWords(text)
	for i, w := range words {
		if contactRole(w) != q.role {
			continue
		}
		// Treat only a profile label or affirmative declaration as a
		// relationship. "Not her husband" and "ask her husband" give
		// no grounds for offering this profile as a match.
		n := len(q.terms.forms)
		if i >= n+1 && words[i-1] == "s" && relationshipLead(words[:i-1-n]) &&
			q.matchesDescription(words[i-1-n:i-1:i-1]) {
			return true
		}
		if !relationshipLead(words[:i]) {
			continue
		}
		if n == 0 {
			return true
		}
		start := i + 1
		if start < len(words) && slices.Contains([]string{"lui", "of", "de"}, words[start]) {
			start++
		}
		if start+n <= len(words) && q.matchesDescription(words[start:start+n:start+n]) {
			return true
		}
	}
	return false
}

func relationshipLead(prefix []string) bool {
	if n := len(prefix); n > 0 && slices.Contains([]string{"le", "la", "the"}, prefix[n-1]) {
		prefix = prefix[:n-1]
	}
	switch strings.Join(prefix, " ") {
	case "", "is", "est", "este", "e", "c est", "he is", "she is", "il est", "elle est", "el este", "ea este":
		return true
	}
	return false
}

var assertionWord = regexp.MustCompile(`[\p{L}\p{M}]+(?:-[\p{L}\p{M}]+)*`)

// A self-reference binds the role to the actual speaker. If the phrasing
// doesn't supply a clear name, keep the quote without inventing one.
func (q contactQuery) mention(anchor Contact, e ContactEvidence) (ContactMention, bool) {
	pos := assertionWord.FindAllStringIndex(e.Text, -1)
	raw := func(i int) string {
		if i < 0 || i >= len(pos) {
			return ""
		}
		return e.Text[pos[i][0]:pos[i][1]]
	}
	word := func(i int) string { return Fold(raw(i)) }
	roles := relationWords(q.role)
	for i := range pos {
		if !slices.Contains(roles, word(i)) {
			continue
		}
		first, last := i, i
		switch {
		case slices.Contains([]string{"my", "mon", "ma"}, word(i-1)):
			first--
		case word(i+1) == "meu" || word(i+1) == "mea":
			last++
		case e.Kind != "message" && (i == 0 || slices.Contains([]string{"her", "his", "sa", "son"}, word(i-1))):
		default:
			continue
		}
		start, end := pos[first][0], pos[last][1]
		if strings.ContainsAny(e.Text[start:end], ".?!;\n") {
			continue
		}
		prev := first - 1
		next := last + 1
		// A capitalized word before a possessive can be a verb ("Ask
		// my husband"). Require a copula or explicit apposition.
		boundBefore := false
		if word(prev) == "is" || word(prev) == "est" || word(prev) == "este" || word(prev) == "e" {
			prev--
			boundBefore = true
		} else if prev >= 0 {
			boundBefore = strings.TrimSpace(e.Text[pos[prev][1]:start]) == "," &&
				(next == len(pos) || strings.Contains(e.Text[end:pos[next][0]], ","))
		}
		switch word(next) {
		case "is", "est", "este", "e", "named", "called":
			next++
		case "s":
			if word(next+1) == "appelle" {
				next += 2
			} else if word(next+1) == "name" && word(next+2) == "is" {
				next += 3
			}
		case "se":
			if word(next+1) == "numeste" || word(next+1) == "cheama" {
				next += 2
			}
		}
		var name string
		if looksLikeGivenName(raw(next)) && !strings.ContainsAny(e.Text[end:pos[next][0]], ".?!;\n") {
			name = raw(next)
		} else if boundBefore && looksLikeGivenName(raw(prev)) && !strings.ContainsAny(e.Text[pos[prev][1]:start], ".?!;\n") {
			name = raw(prev)
		}
		e.Text = mentionExcerpt(e.Text, start)
		return ContactMention{Name: name, Relation: q.role, AnchorID: anchor.ID, AnchorName: anchor.Name, Evidence: e}, true
	}
	return ContactMention{}, false
}

func looksLikeGivenName(text string) bool {
	r, n := utf8.DecodeRuneInString(text)
	if !unicode.IsUpper(r) || n == len(text) {
		return false
	}
	w := Fold(text)
	return !IsQueryStopword(w) && !IsChatFiller(w) && !IsTemporalName(w) && contactRole(w) == "" &&
		!slices.Contains([]string{"bonjour", "oui", "non", "elle", "il", "je", "merci", "avec", "et", "demain", "coucou", "salut", "hello", "hi"}, w)
}

func mentionExcerpt(text string, start int) string {
	before := []rune(text[:start])
	after := []rune(text[start:])
	if len(before) > 100 {
		before = append([]rune{'…'}, before[len(before)-100:]...)
	}
	if len(after) > 260 {
		after = append(after[:260], '…')
	}
	return string(before) + string(after)
}
