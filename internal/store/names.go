package store

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// NameWords splits text into folded alphanumeric words (case and diacritics stripped).
func NameWords(text string) []string {
	if text == "" {
		return nil
	}
	folded := Fold(text)
	var out []string
	start := -1
	for i, r := range folded {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			out = append(out, folded[start:i])
			start = -1
		}
	}
	if start >= 0 {
		out = append(out, folded[start:])
	}
	return out
}

// IsRealName reports whether value looks like a human name rather than blank,
// digits, or punctuation standing in for a phone/id.
func IsRealName(value string) bool {
	s := strings.TrimSpace(value)
	if s == "" {
		return false
	}
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

type inflectionGroup struct {
	every   bool
	endings [][2]string
}

// Romanian genitive-dative and article endings (folded) and their base form.
// Mirrors wazap's inflection rules: "angelei" -> "angela", "andreei" -> "andreea",
// "inspectorului" -> "inspector", "contractul" -> "contract".
var inflections = []inflectionGroup{
	{
		every: true,
		endings: [][2]string{
			{"ului", ""},
			{"lui", ""},
		},
	},
	{
		every: false,
		endings: [][2]string{
			{"eei", "eea"},
			{"iei", "ia"},
			{"ei", "a"},
		},
	},
	{
		every: false,
		endings: [][2]string{
			{"ul", ""},
			{"le", ""},
		},
	},
}

const (
	minInflectedChars   = 4
	minStemChars        = 2
	minArticleStemChars = 4
)

// InflectionForms returns a folded word and the base forms its ending may stand
// for, the word itself first. Known first names are never reduced ("andrei" stays
// "andrei", not "andra").
func InflectionForms(word string) []string {
	word = Fold(word)
	forms := []string{word}
	if utf8.RuneCountInString(word) < minInflectedChars || IsFirstName(word) {
		return forms
	}
	add := func(f string) {
		for _, existing := range forms {
			if existing == f {
				return
			}
		}
		forms = append(forms, f)
	}
	for _, grp := range inflections {
		for _, pair := range grp.endings {
			ending, base := pair[0], pair[1]
			if !strings.HasSuffix(word, ending) {
				continue
			}
			stem := strings.TrimSuffix(word, ending)
			if utf8.RuneCountInString(stem) < minStemChars {
				continue
			}
			form := stem + base
			if (ending == "ul" || ending == "le") && (utf8.RuneCountInString(form) < minArticleStemChars || IsFirstName(form)) {
				break
			}
			add(form)
			if !grp.every {
				break
			}
		}
	}
	return forms
}

// SearchWordForms returns lookup forms for a folded hybrid search token:
// the token itself plus safe Romanian base forms, guarding English "-le" words
// ("handle" -> not "hand") by applying "-le" only to Romanian "-ele"/"-ile".
func SearchWordForms(token string) []string {
	out := []string{token}
	forms := InflectionForms(token)
	for _, form := range forms[1:] {
		if strings.HasSuffix(token, "le") && form == strings.TrimSuffix(token, "le") &&
			!strings.HasSuffix(token, "ele") && !strings.HasSuffix(token, "ile") {
			continue
		}
		if utf8.RuneCountInString(form) < 4 && !IsKnownBase(form) {
			continue
		}
		exists := false
		for _, prev := range out {
			if prev == form {
				exists = true
				break
			}
		}
		if !exists {
			out = append(out, form)
		}
	}
	return out
}

// IsKnownBase reports whether a folded base form is a known first name or relationship word.
func IsKnownBase(word string) bool {
	return IsFirstName(word) || relationOfWord[word] != ""
}

// IsFirstName reports whether a folded word is a known Romanian or English first name.
func IsFirstName(word string) bool {
	return firstNames[word]
}

// DiminutivesOf returns the short forms of a full name or full forms of a short name.
func DiminutivesOf(word string) []string {
	return relatedNames[word]
}

// RelationOf returns the relationship key a folded word names (e.g. "mamei" -> "mother"), or "".
func RelationOf(word string) string {
	for _, form := range InflectionForms(word) {
		if rel := relationOfWord[form]; rel != "" {
			return rel
		}
	}
	return ""
}

// IsQueryStopword reports whether a folded word is an English or Romanian function word.
func IsQueryStopword(word string) bool {
	return queryStopwords[word]
}

// IsChatFiller reports whether a folded word is high-frequency conversational filler.
func IsChatFiller(word string) bool {
	return chatFiller[word]
}

// IsTemporalName reports whether a folded word is a month or weekday name (EN/RO).
func IsTemporalName(word string) bool {
	return temporalNames[word]
}

// IsNamePreposition reports whether a folded word often introduces a proper name.
func IsNamePreposition(word string) bool {
	return namePrepositions[word]
}

var diminutivesTable = map[string][]string{
	// Romanian
	"alexandru":  {"alex", "sandu", "sandi", "alecu", "andu"},
	"alexandra":  {"alex", "sandra", "alexa"},
	"andrei":     {"andi", "andy"},
	"andreea":    {"deea", "andi"},
	"ana":        {"anuta"},
	"maria":      {"mari", "mia", "maricica", "mariuca"},
	"mihai":      {"misu", "mihaita", "mihu", "mike"},
	"mihaela":    {"miha", "mihaelica", "ela"},
	"ion":        {"nelu", "ionut", "ionel", "ionica"},
	"ioan":       {"nelu", "ionut", "ionel"},
	"ioana":      {"ioanica"},
	"gheorghe":   {"ghita", "gigi", "gica", "george"},
	"george":     {"gigi", "ghita"},
	"constantin": {"costi", "costel", "costica", "titi", "dinu"},
	"cristian":   {"cristi", "cris"},
	"cristina":   {"cristi", "cris", "tina"},
	"gabriel":    {"gabi"},
	"gabriela":   {"gabi"},
	"daniel":     {"dani", "danut", "dan", "danny"},
	"daniela":    {"dani"},
	"florin":     {"flo", "florinel"},
	"florentina": {"flori", "flo", "tina"},
	"vasile":     {"vasi", "vasilica", "sile"},
	"nicolae":    {"nicu", "nicusor", "nae", "nick"},
	"nicoleta":   {"nico"},
	"stefan":     {"fane", "stefanel", "stefi"},
	"stefania":   {"stefi"},
	"dumitru":    {"mitica", "mitu", "dumi"},
	"elena":      {"lena", "leni", "ela", "elenuta"},
	"ecaterina":  {"cati", "rina"},
	"catalin":    {"cata"},
	"catalina":   {"cata"},
	"valentin":   {"vali"},
	"valentina":  {"vali", "tina"},
	"adrian":     {"adi"},
	"adriana":    {"adi"},
	"bogdan":     {"bogdi", "bodi"},
	"iulian":     {"iuli", "iulica"},
	"iuliana":    {"iuli"},
	"sebastian":  {"sebi", "seba"},
	"teodor":     {"teo", "doru"},
	"teodora":    {"teo", "dora"},
	"tudor":      {"tudi", "doru"},
	"octavian":   {"tavi"},
	"ovidiu":     {"ovi"},
	"lucian":     {"luci"},
	"laurentiu":  {"lau", "lauri"},
	"claudiu":    {"clau"},
	"claudia":    {"clau"},
	"emanuel":    {"manu", "emi"},
	"petru":      {"petrica", "petrisor", "pit"},
	"aurel":      {"relu"},
	"cornel":     {"nelu", "cornelut"},
	"georgiana":  {"georgi", "gia"},
	"roxana":     {"roxi"},
	"simona":     {"simo", "moni"},
	"monica":     {"moni"},
	"veronica":   {"vero"},
	"razvan":     {"razvi"},
	// English
	"alexander":   {"alex", "al", "xander", "sasha"},
	"william":     {"will", "bill", "billy", "liam"},
	"robert":      {"rob", "bob", "bobby", "robbie"},
	"richard":     {"rick", "rich", "richie", "dick"},
	"james":       {"jim", "jimmy", "jamie"},
	"john":        {"johnny", "jack"},
	"michael":     {"mike", "mick", "mikey"},
	"christopher": {"chris", "topher"},
	"christina":   {"chris", "tina"},
	"elizabeth":   {"liz", "lizzy", "beth", "betty", "eliza"},
	"katherine":   {"kate", "katie", "kathy", "kat"},
	"margaret":    {"maggie", "meg", "peggy"},
	"jennifer":    {"jen", "jenny"},
	"nicholas":    {"nick", "nicky"},
	"matthew":     {"matt"},
	"anthony":     {"tony"},
	"joseph":      {"joe", "joey"},
	"thomas":      {"tom", "tommy"},
	"benjamin":    {"ben", "benny"},
	"samuel":      {"sam", "sammy"},
	"samantha":    {"sam", "sammy"},
	"edward":      {"ed", "eddie", "ted"},
	"david":       {"dave", "davey"},
	"steven":      {"steve"},
	"stephen":     {"steve"},
	"andrew":      {"andy", "drew"},
	"charles":     {"charlie", "chuck"},
	"victoria":    {"vicky", "tori"},
	"rebecca":     {"becky", "becca"},
	"susan":       {"sue", "suzy"},
}

var moreFirstNames = strings.Fields(
	// Romanian women
	"ana andra anca angela angelica alina adina aurelia bianca camelia carmen catalina corina cosmina codruta dana daria delia denisa diana " +
		"doina ecaterina elisabeta emilia florentina florina georgiana ileana ina irina iulia larisa laura lavinia liliana loredana " +
		"lucia luminita madalina magdalena mara marcela marina maria medeea mirela miruna monica natalia nicoleta oana otilia paula " +
		"petra raluca ramona rebeca roberta rodica roxana sabina sanda silvia simona sofia sorina stefania tatiana teodora valentina " +
		"vasilica veronica violeta viorica zoe " +
		// Romanian men
		"adi adrian alex alexandru alexei alin andi andrei aurel bogdan calin catalin ciprian claudiu constantin cornel cosmin " +
		"costel costin cristian dan daniel dinu dorin dragos dumitru eduard emanuel emil eugen felix flavius florin gabriel " +
		"george gheorghe grigore horia ilie ioan ion ionel ionut iosif iulian laurentiu liviu lucian marcel marian marius matei " +
		"mihai mihail mircea nelu nicolae nicu octavian ovidiu paul petre petru radu raul razvan remus robert sandu sebastian " +
		"sergei sergiu silviu sorin stefan teodor tiberiu timotei toma traian tudor valentin valeriu vasile victor viorel virgil vlad " +
		// English
		"amy anna charlotte chloe claire danielle elizabeth emily emma estelle gabrielle grace hannah isabelle jessica julie kate " +
		"lucy mary michelle natalie nicole olivia rachel rebecca sarah sophia sophie andrew anthony brian charles david edward " +
		"george harry jack james john kevin mark matthew michael oliver paul peter richard robert steven thomas william",
)

var relationshipsTable = map[string][]string{
	"mother":        {"mama", "mami", "mamica", "maica", "mamuca", "mom", "mum", "mommy", "mummy", "mother"},
	"father":        {"tata", "tati", "taticu", "tatal", "dad", "daddy", "father"},
	"wife":          {"sotia", "sotie", "nevasta", "wife", "wifey"},
	"husband":       {"sotul", "sot", "barbatul", "husband", "hubby"},
	"brother":       {"frate", "fratele", "fratior", "fratiorul", "brother", "bro"},
	"sister":        {"sora", "sorei", "surorii", "sorela", "surioara", "sister", "sis"},
	"grandmother":   {"bunica", "bunicii", "buni", "mamaie", "mamaia", "granny", "grandma", "grandmother"},
	"grandfather":   {"bunicul", "bunic", "tataie", "tataia", "grandpa", "grandfather", "gramps"},
	"son":           {"fiul", "fiu", "baiatul", "son"},
	"daughter":      {"fiica", "fetita", "daughter"},
	"aunt":          {"matusa", "matusii", "tanti", "aunt", "auntie"},
	"uncle":         {"unchiul", "unchi", "nenea", "uncle"},
	"mother_in_law": {"soacra", "soacrei"},
	"father_in_law": {"socrul", "socru"},
	"cousin":        {"verisoara", "verisorul", "varul", "cousin"},
	"girlfriend":    {"iubita", "girlfriend", "gf"},
	"boyfriend":     {"iubitul", "boyfriend", "bf"},
	"partner":       {"partenera", "partenerul", "partner"},
	"godmother":     {"nasa", "nasei"},
	"godfather":     {"nasul", "nasu"},
}

var (
	firstNames       = map[string]bool{}
	relatedNames     = map[string][]string{}
	relationOfWord   = map[string]string{}
	queryStopwords   = map[string]bool{}
	chatFiller       = map[string]bool{}
	temporalNames    = map[string]bool{}
	namePrepositions = map[string]bool{}
)

func init() {
	for _, n := range moreFirstNames {
		firstNames[n] = true
	}
	relSets := map[string]map[string]bool{}
	link := func(a, b string) {
		if a == b {
			return
		}
		if relSets[a] == nil {
			relSets[a] = map[string]bool{}
		}
		relSets[a][b] = true
	}
	for full, shorts := range diminutivesTable {
		firstNames[full] = true
		for _, short := range shorts {
			firstNames[short] = true
			link(full, short)
			link(short, full)
		}
	}
	for k, set := range relSets {
		list := make([]string, 0, len(set))
		for v := range set {
			list = append(list, v)
		}
		relatedNames[k] = list
	}
	for rel, words := range relationshipsTable {
		for _, w := range words {
			relationOfWord[w] = rel
		}
	}
	for _, w := range strings.Fields(
		// English
		"a an the this that these those some any " +
			"i me my we us our you your he him his she her it its they them their " +
			"am is are was were be been do does did have has had " +
			"will would can could should " +
			"what when where which who whom whose why how " +
			"to of in on at for with from by about as " +
			"and or but if so than then there not " +
			// Romanian (folded)
			"o un unui unei cel cea cei cele al lui lor " +
			"eu tu el ea noi voi ei ele ma mi te ti il ii ne va le se isi " +
			"meu mea tau ta sau asta acest aceasta acesta " +
			"e este esti sunt fost fi ai au ati as ar va vor sa " +
			"la de pe in cu din pentru despre dupa prin spre catre fara pana " +
			"si sau dar ca daca nu " +
			"ce cand unde cine cum care",
	) {
		queryStopwords[w] = true
	}
	for _, w := range strings.Fields(
		"buna ziua seara dimineata salut hello multumesc mersi maine astazi acum bine poate foarte doar mult inca deja atunci toate totul vreau trebuie putem thanks thank okay today tomorrow just like will",
	) {
		chatFiller[w] = true
	}
	for _, w := range strings.Fields(
		"january february march april may june july august september october november december monday tuesday wednesday thursday friday saturday sunday " +
			"ianuarie februarie martie aprilie mai iunie iulie august septembrie octombrie noiembrie decembrie luni marti miercuri joi vineri sambata duminica",
	) {
		temporalNames[w] = true
	}
	for _, w := range []string{"pentru", "lui", "pe", "cu", "despre", "for", "about"} {
		namePrepositions[w] = true
	}
}
