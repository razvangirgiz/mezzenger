// Package intent tags a message with a coarse label. The default classifier
// is a keyword list so the result is deterministic and works offline. A model
// classifier can replace it by implementing Classifier.
package intent

import (
	"strings"
	"unicode"

	"github.com/razvangirgiz/mezzenger/internal/textfold"
)

const (
	Adoption   = "adoption_request"
	Price      = "price_question"
	Scheduling = "scheduling"
	Transport  = "transport"
	Spam       = "spam"
	Other      = "other"
)

// All is the label set, in the order the rule classifier checks them.
// The first match wins, so spam beats an adoption phrase in the same message,
// an adoption phrase beats a price, a price beats transport, and transport
// (a van, a pickup, an arrival, a pet passport) beats a plain time.
func All() []string {
	return []string{Spam, Adoption, Price, Transport, Scheduling, Other}
}

// Valid reports whether label is one of the coarse intents.
func Valid(label string) bool {
	switch label {
	case Adoption, Price, Transport, Scheduling, Spam, Other:
		return true
	default:
		return false
	}
}

// Classifier labels one message. Implementations must be safe for concurrent use.
type Classifier interface {
	Classify(text string) string
}

// Rule returns the keyword classifier.
func Rule() Classifier { return ruleClassifier{} }

type ruleClassifier struct{}

func (ruleClassifier) Classify(text string) string {
	folded := fold(text)
	switch {
	case containsAny(folded, spamPhrases) || hasWord(folded, spamWords...):
		return Spam
	case containsAny(folded, adoptionPhrases) || strings.Contains(folded, "adopt") || hasWord(folded, adoptionWords...):
		return Adoption
	case containsAny(folded, pricePhrases) || hasWord(folded, priceWords...):
		return Price
	case containsAny(folded, transportPhrases) || hasWord(folded, transportWords...):
		return Transport
	case containsAny(folded, schedulePhrases) || hasWord(folded, scheduleWords...):
		return Scheduling
	default:
		return Other
	}
}

var spamPhrases = []string{
	"click here",
	"free money",
	"you won",
	"you have won",
	"crypto giveaway",
	"work from home",
	"earn money",
	"wire transfer",
	"limited time offer",
	"act now",
}

var spamWords = []string{"bitcoin", "viagra", "unsubscribe"}

var adoptionPhrases = []string{
	"pui de caine",
	"pui de pisica",
	"vreau un caine",
	"vreau un catel",
	"vreau o pisica",
	"as vrea un caine",
	"as vrea un catel",
	"doresc un caine",
	"doresc un catel",
	"ma intereseaza un caine",
	"ma intereseaza cainele",
	"ma intereseaza un catel",
	"ma intereseaza catelul",
	"ma intereseaza catelusa",
	"ma intereseaza o pisica",
	"caut un caine",
	"caut un catel",
	"caut o pisica",
	"cainele este disponibil",
	"catelul este disponibil",
	"dog still available",
	"looking for a dog",
	"looking for a cat",
	"forever home",
	"home check",
	"homecheck",
	"rehome",
	"rehoming",
	"still available",
	"is she available",
	"is he available",
	"inca disponibil",
	"mai este disponibil",
	"mai e disponibil",
	"vreau sa il iau",
	"vreau sa o iau",
	"ma intereseaza catelusul",
}

// adoptionWords are whole words. "dog" alone is not here: transport and
// health messages name the dog all the time.
var adoptionWords = []string{
	"puppy", "kitten", "adopter", "adopters", "adoptator", "adoptatori",
	"catelus", "catelusa", "catelusul", "pisoi",
}

// transportPhrases and transportWords cover moving a dog: the van, the route,
// pickup and drop off, the ferry or tunnel, arrival, and the travel papers.
var transportPhrases = []string{
	"pick up",
	"pick-up",
	"drop off",
	"drop-off",
	"collection point",
	"pet passport",
	"travel crate",
	"when will he arrive",
	"when will she arrive",
	"when will they arrive",
	"cand ajunge",
	"cand ajung",
	"cand vine duba",
	"punct de colectare",
	"pasaport pentru",
}

var transportWords = []string{
	"transport", "transportul", "transporturi",
	"van", "duba", "dubita", "ferry", "feribot", "eurotunnel", "tunnel",
	"pickup", "dropoff", "arrive", "arrives", "arrival", "arriving",
	"sosire", "sosirea", "ajunge", "ajung",
	"route", "traseu", "traseul", "border", "vama",
	"passport", "pasaport", "pasaportul", "crate", "cusca", "custi",
	"traces", "ched", "dover", "folkestone", "calais",
}

var pricePhrases = []string{
	"how much",
	"cat costa",
	"cat e pretul",
}

var priceWords = []string{
	"price", "prices", "pret", "pretul", "preturi",
	"cost", "costa", "coste", "costs",
	"fee", "fees", "tarif", "tarife",
	"factura", "facturi", "invoice", "invoices",
}

var schedulePhrases = []string{
	"what time",
	"when can",
	"when should i come",
	"when should we meet",
	"la ce ora",
	"ce ora",
	"cand pot veni",
	"cand putem veni",
	"cand sa vin",
	"lets meet",
	"let's meet",
}

var scheduleWords = []string{
	"tomorrow", "maine", "schedule", "calendar", "meeting", "intalnire",
	"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday",
	"luni", "marti", "miercuri", "joi", "vineri", "sambata", "duminica",
}

func containsAny(text string, phrases []string) bool {
	for _, phrase := range phrases {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func hasWord(text string, words ...string) bool {
	seen := make(map[string]bool, 8)
	for _, word := range strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		seen[word] = true
	}
	for _, word := range words {
		if seen[word] {
			return true
		}
	}
	return false
}

func fold(s string) string {
	out := textfold.StripMarks(s)
	return strings.ToLower(out)
}
