package store

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// A reformulation is a bounded set of OR groups, one per concept. Only the
// original query goes to the configured embedder. Unknown vocabulary keeps
// the ordinary word forms and can still match through multilingual vectors.
type termRole uint8

const (
	topic termRole = iota
	action
	object
	place
)

type concept struct {
	role  termRole
	forms []string
}

// Keep different actions on the same object separate. Inflected forms are
// also lookup keys so the expansion works in every direction.
var searchConcepts = func() map[string]*concept {
	index := map[string]*concept{}
	add := func(role termRole, words string) {
		c := &concept{role, strings.Fields(words)}
		for _, word := range c.forms {
			index[word] = c
		}
	}
	add(action, "lasat lasata las lasa depus predat parcat parcata lasare laisser laisse laissee deposer depose deposee garer gare garee stationne stationnee leave left drop dropped park parked")
	add(action, "ridic ridicat ridicam preluat preiau preluare preluarea preluarii preluam preluati recuperat recuperez recuperam iau recuperer recupere recuperes retirer retire chercher collect collection collecting collected pick picked pickup retrieve retrieved")
	add(action, "trimis trimisa trimite trimitem trimit trimiti expediat envoyer envoye envoyee expedie send sent mailed")
	add(action, "primit primita receptionat recevoir recu recue receive received got")
	add(action, "livrat livrata livrare livrari livrarile livrez livrer livre livree livraison livraisons deliver delivering delivered delivery deliveries")
	add(action, "platit platita platesc plata achitat achitata payer paye payee paiement regle reglee pay paid payment paying")
	add(action, "semnat semnata semnez signer signe signee sign signed")
	add(action, "rezervat rezervata rezervare rezervari reserver reserve reservee reservation book booked booking bookings reservations")
	add(action, "confirmat confirmata confirmer confirme confirmee confirm confirmed")
	add(action, "anulat anulata annuler annule annulee cancel cancelled canceled")
	add(action, "cumparat cumpar acheter achete achetee buy bought purchased")
	add(action, "pierdut pierduta perdu perdue perdre lost lose")
	add(action, "gasit gasita gasi gasesc gasesti gasim gaseasca gaseste trouver trouve trouvee find found")
	add(action, "uitat uitata oublier oublie oubliee forgot forgotten")
	add(action, "intampina intampine intampinat primi accueillir accueillera accueille welcome greet greeting")
	add(action, "astepta asteapte asteapta astept asteptam attendre attend attendent wait waiting waits")
	add(action, "intalnim intalnit intalnire rencontrer retrouve rencontre meet meeting met")
	add(action, "ajuns ajung ajungem ajunge ajungi sosit sosire sosirea sosirii sosesc arriver arrive arrivee arrived arriving arrival")
	add(action, "oprit oprire oprirea opriri stop stops stopping stopped arret arrets")
	add(action, "adoptat adoptie adopter adopte adoptee adoption adopt adopted")
	add(action, "vaccinat vaccinata vacciner vaccinee vaccinated")
	add(object, "masina masini autoturism voiture voitures auto car cars")
	add(object, "duba dube dubita autoutilitara fourgon fourgonnette camionnette van vans")
	add(object, "camion camionul truck lorry")
	add(object, "bicicleta biciclete velo velos bike bicycle")
	add(object, "taxi cab")
	add(object, "cheie cheia chei cheile cle cles clef clefs key keys")
	add(object, "telefon telefonul telephone portable phone mobile")
	add(object, "portofel portofelul portefeuille wallet")
	add(object, "geanta sac bag handbag genti bags")
	add(object, "valiza troler valise suitcase valize suitcases")
	add(object, "bagaj bagaje bagajele bagage bagages luggage baggage")
	add(object, "colet coletul colete coletele pachet pachetul pachete pachetele colis paquet paquets parcel parcels package packages")
	add(object, "pasaport pasaportul passeport passport")
	add(object, "bilet biletul bilete billet billets ticket tickets")
	add(object, "factura facturi facturile facture factures invoice invoices bill")
	add(object, "chitanta chitante bonul recu receipt")
	add(object, "contract contractul contrat agreement")
	add(object, "document documente documentele acte actele documents papers paperwork")
	add(object, "mesaj mesajul message text")
	add(object, "poza poze pozele fotografie fotografii fotografia photograph photographs photo photos picture pictures screenshot screenshots captura capturi")
	add(object, "vocal vocala vocale audio voice voicemail transcript transcription transcriere transcrierea")
	add(object, "jucarie jucarii jucariile toy toys jouet jouets")
	add(place, "magazin magazinul magazine shop shops store stores magasin magasins boutique")
	add(object, "bani banii argent money cash")
	add(object, "caine cainele caini cainii cainilor catel catelul catei cateii chien chiens chiot chiots dog dogs puppy puppies pup pups")
	add(object, "pisica pisoi pisici chat chats chaton chatons cat cats kitten kittens")
	add(object, "vaccin vaccinul vaccine")
	add(object, "programare rendezvous appointment")
	add(topic, "numerar cash especes liquide")
	add(topic, "pret pretul costa costul prix coute cost costs price")
	add(topic, "transport transportul transportation transporturi")
	add(topic, "adresa adresse address")
	add(topic, "calatorie calatoria cursa cursei curse drum drumul traseu traseul traseului trasee trip journey voyage trajet ride route itineraire")
	add(topic, "timp timpul durata dureaza durat duree duration time temps")
	add(topic, "minut minute minutele minutes")
	add(topic, "devreme inainte anterior earlier early before advance avant")
	add(topic, "tarziu intarziere intarziat late delay delayed retard")
	add(topic, "ora ore hour hours heure heures")
	add(topic, "zi ziua zile zilele day days jour jours journee")
	add(topic, "saptamana saptamani week weeks semaine semaines")
	add(topic, "luna month months mois")
	add(topic, "luni monday lundi")
	add(topic, "marti tuesday mardi")
	add(topic, "miercuri wednesday mercredi")
	add(topic, "joi thursday jeudi")
	add(topic, "vineri friday vendredi")
	add(topic, "sambata saturday samedi")
	add(topic, "duminica sunday dimanche")
	add(topic, "ianuarie january janvier")
	add(topic, "februarie february fevrier")
	add(topic, "martie march mars")
	add(topic, "aprilie april avril")
	add(topic, "mai may")
	add(topic, "iunie june juin")
	add(topic, "iulie july juillet")
	add(topic, "august aout")
	add(topic, "septembrie september septembre")
	add(topic, "octombrie october octobre")
	add(topic, "noiembrie november novembre")
	add(topic, "decembrie december decembre")
	add(topic, "dimineata diminetii morning matin")
	add(topic, "seara serii evening soir soiree")
	add(topic, "noapte noaptea night nuit")
	add(topic, "azi astazi today aujourd")
	add(topic, "maine tomorrow demain")
	add(topic, "ieri yesterday hier")
	add(object, "cusca custi custile boxa crate crates cage cages kennel kennels")
	add(object, "film filmare video videos videoclip clip clipuri")
	add(topic, "persoana persoane persoanele pasager pasageri person people passenger passengers personne personnes")
	add(object, "organizatie organizatii organizatia asociatie asociatia organization organisation charity association")
	add(object, "formular formulare formularul form forms formulaire")
	add(topic, "email mail courriel")
	add(topic, "serviciu serviciul servicii service services")
	add(topic, "munca lucru lucrez lucreaza lucrezi lucra lucrat angajat angajata job work working emploi travail")
	add(topic, "firma companie compania company entreprise")
	add(topic, "pregatit pregatita pregatesc pregatire pregatiri pregatesti prepare prepared preparing ready prete preparations")
	add(topic, "amanat aman amanata amanare amanarea amana amanam reprogramat reprogramare postpone postponed postponement reschedule rescheduled reporte reporter")
	add(topic, "explicat explica explicatie explain explained explanation expliquer")
	add(topic, "cerut cerere intrebat intrebare request requested ask asked asking demande demander")
	add(topic, "inregistrare inregistrarea inregistrat inregistram inregistra inregistrati inregistrarii inregistrarile inscriere inscris registered registration register inscription")
	add(topic, "accept acceptat accepta acceptau acceptate permis allow allowed accepted accepting accepts accepter accepte acceptent acceptees")
	add(topic, "plec plecare plecat departure departing depart partir")
	add(topic, "nevoie necesar necesare trebuia trebuie need needs needed required besoin necessaire")
	add(place, "loc locatie locul locatia place location spot lieu endroit")
	add(object, "canal canalul channel canale channels")
	add(topic, "raspuns raspunde raspund reply response answer reponse")
	add(topic, "estimare estimarea estimat estimata estimate estimated estimation estime estimee eta")
	add(topic, "schimb schimbat schimbata schimbare schimbarea schimbari schimbarile modificare modificari modificat change changes changed changing changement changements modifie")
	add(topic, "liber libera libere disponibil disponibila available free libre disponible")
	add(topic, "concediu concediul vacanta sarbatoare sarbatori holiday holidays vacation vacances conge feries ferie")
	add(topic, "dorm dormi dormea dormim dormit doarma somn sleep sleeping slept dormir")
	add(topic, "intorc intors intoarcere intoarcerea revenit revenire return returning returned retour rentrer")
	add(place, "apartament apartamentul apartamente apartamentele apartamentului apartment apartments flat appartement appartements")
	add(place, "centru centrul centre center centres centers")
	add(topic, "motiv motivul cauza reason cause raison")
	add(topic, "informatii informatia detalii detaliile details information informations")
	add(topic, "inscrisuri documentatie documentatia documentation")
	add(place, "hotel hotelul hostel auberge")
	add(place, "birou biroul bureau office")
	add(place, "acasa casa domicile maison home house")
	add(place, "adapost adapostul adaposturi adaposturile adaposturilor shelter shelters refuge refuges")
	add(place, "receptie receptia reception")
	add(place, "aeroport aeroportul airport")
	add(place, "parcare parcarea parking")
	add(place, "romania roumanie romanesc romaneasca romanesti romanian roumain roumaine roumains roumaines")
	add(place, "franta france")
	add(place, "anglia angleterre england")
	add(place, "germania allemagne germany")
	add(place, "belgia belgique belgium")
	add(place, "spania espagne spain")
	add(place, "italia italie italy")
	add(place, "olanda paysbas netherlands")
	return index
}()

func searchFiller(word string) bool {
	if IsQueryStopword(word) {
		return true
	}
	switch word {
	case "je", "tu", "il", "nous", "vous", "ils", "elle", "elles", "mon", "ma", "mes", "son", "ses", "nos", "notre", "votre", "vos",
		"le", "les", "une", "des", "du", "dans", "sur", "chez", "pour", "avec", "par", "en", "aux", "est", "etre", "ete", "etait", "sont", "ont", "avez", "avons",
		"ou", "qui", "quoi", "quel", "quelle", "quand", "comment", "combien", "que", "ce", "peux", "dire", "rappelle", "souviens", "moi",
		"iti", "mai", "spui", "spune", "zis", "zicea", "amintesti", "poti", "rog", "stii", "oare", "avut", "catre",
		"please", "tell", "remember", "recall", "said", "know", "remind", "off",
		"zisese", "ceva", "odata", "spusese", "vorba", "discutat", "oarecum", "cineva", "vreau", "putea", "voia", "stiu", "spus":
		return true
	}
	return false
}

type hybridPlan struct {
	trigram, short []string
	forms          map[string][]string
	// Map matched forms back to a single original token for coverage and IDF.
	token                   map[string]string
	roles                   map[string]termRole
	verb, noun              string
	where, who, quantity    bool
	ownSpeech, voiceRequest bool
	stems                   map[string]string
}

// Only explicit speech cues, not recollections of the user's actions,
// indicate that the supporting message was probably sent by the user.
func ownSpeech(words []string) bool {
	for i := 1; i < len(words); i++ {
		switch words[i-1] {
		case "am":
			switch words[i] {
			case "spus", "zis", "scris", "intrebat", "explicat", "anuntat", "raspuns":
				return true
			}
		case "i":
			switch words[i] {
			case "said", "say", "wrote", "write", "told", "tell", "ask", "asked", "reply", "replied":
				return true
			}
		case "ai":
			if i >= 2 && words[i-2] == "j" && (words[i] == "dit" || words[i] == "ecrit" || words[i] == "demande") {
				return true
			}
		}
	}
	return false
}

// A preceding article can turn an action into a place or a noun
// modifier. Folding also conflates French gare (station) with garé.
func nounUse(prev, word string) bool {
	switch word {
	case "gare":
		return prev == "la" || prev == "une" || prev == "en" || prev == "de"
	case "park", "drop", "leave", "book", "sign":
		return prev == "the" || prev == "a" || prev == "this" || prev == "that" || prev == "my"
	}
	return false
}

// Romanian "cât" loses the accent in search. An unaccented "cat" can
// also be an English noun, so require a Romanian cue in that case.
func asksQuantity(query string, words []string) bool {
	if len(words) < 2 {
		return false
	}
	switch words[0] {
	case "cate", "cati", "combien":
		return true
	case "cat":
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(query)), "cât") ||
			slices.Contains([]string{"timp", "costa", "costau", "este", "face", "a", "am", "de", "dureaza", "trebuie"}, words[1])
	case "cu":
		return words[1] == "cat" || words[1] == "cate" || words[1] == "cati"
	case "how":
		return words[1] == "long" || words[1] == "much" || words[1] == "many"
	}
	return false
}

// Do not treat "singing voice", "audio equipment" or a bare voice
// keyword as a request to search recorded messages.
func asksForVoice(words []string) bool {
	for i, w := range words {
		switch w {
		case "voicemail", "transcript", "transcription", "transcriere", "transcrierea":
			return true
		case "vocal", "vocala", "vocale", "audio", "voice":
			if i > 0 {
				switch words[i-1] {
				case "mesaj", "mesajul", "mesaje", "mesajele", "mesajului", "message", "messages", "note", "nota":
					return true
				case "din", "in", "pe", "prin", "o", "la", "despre":
					if w == "vocala" || w == "vocale" {
						return true
					}
				}
			}
			if i+1 < len(words) && (words[i+1] == "message" || words[i+1] == "note" || words[i+1] == "recording") {
				return true
			}
		}
	}
	return false
}

func rewriteHybrid(query string) hybridPlan {
	p := hybridPlan{forms: map[string][]string{}, token: map[string]string{}, roles: map[string]termRole{}}
	words := NameWords(query)
	nouns := map[string]bool{}
	if len(words) > 0 {
		p.who = words[0] == "cine" || words[0] == "who" || words[0] == "qui"
		p.quantity = asksQuantity(query, words)
		p.ownSpeech = ownSpeech(words)
		p.voiceRequest = asksForVoice(words)
	}
	for i, w := range words {
		if i > 0 && nounUse(words[i-1], w) {
			nouns[w] = true
		}
		if w == "unde" || w == "where" || w == "ou" {
			p.where = true
		}
	}
	tri, short := HybridWords(query)
	for _, w := range append(tri, short...) {
		if p.token[w] != "" {
			continue
		}
		forms := SearchWordForms(w)
		for _, f := range forms {
			if c := searchConcepts[f]; c != nil && !(c.role == action && nouns[w]) {
				p.roles[w] = c.role
				forms = c.forms
				if !slices.Contains(forms, w) {
					forms = append([]string{w}, forms...)
				}
				break
			}
		}
		// A day off is a calendar event. A free room or seat is not.
		if slices.Contains(forms, "liber") {
			for i, word := range words {
				if word == w && i > 0 && searchConcepts[words[i-1]] == searchConcepts["zi"] {
					forms = append(slices.Clone(forms), searchConcepts["holiday"].forms...)
					break
				}
			}
		}
		// Treat communication media as possible answers to a generic channel
		// question. An explicit medium still requires its own normal forms.
		if len(tri) > 1 && slices.Contains(forms, "canal") {
			forms = append(slices.Clone(forms), "email", "mail", "courriel", "telefon", "phone", "telephone", "whatsapp", "messenger", "sms", "posta")
		}
		// Long inflected words often share a stable stem. Only expand words
		// in multi-term queries. Numeric codes and exact searches bypass this rule.
		if len(tri) > 1 && len(w) >= 10 && onlyLetters(w) {
			stem := w[:7]
			if p.stems == nil {
				p.stems = map[string]string{}
			}
			p.stems[stem] = w
			forms = append(slices.Clone(forms), stem)
		}
		p.forms[w] = forms
		for _, f := range forms {
			p.token[f] = w
		}
		if utf8.RuneCountInString(w) >= 3 {
			p.trigram = append(p.trigram, w)
		} else {
			p.short = append(p.short, w)
		}
		if p.roles[w] == action && p.verb == "" {
			p.verb = w
		}
		if p.roles[w] == object && p.noun == "" {
			p.noun = w
		}
	}
	return p
}

func onlyLetters(s string) bool {
	for _, r := range s {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return true
}

type evidence struct {
	value                                    bool
	namedAnswer                              bool
	matched                                  map[string]bool
	action, object, location, pair, parkedAt bool
}

// Trigram lookups also find fragments inside unrelated words. Only whole
// words count as concept evidence. Require proximity for an action-object
// pair so a long document cannot join two unrelated passages.
func (p hybridPlan) evidence(words []string) evidence {
	e := evidence{matched: map[string]bool{}}
	lastVerb, lastObject := -100, -100
	for i, w := range words {
		prev := ""
		if i > 0 {
			prev = words[i-1]
		}
		c := searchConcepts[w]
		if c != nil && c.role == place || w == "chez" || w == "near" || w == "langa" {
			e.location = true
		}
		// A bare digit can be part of a reference. Look for an explicit unit.
		if p.quantity && len(prev) > 0 && prev[0] >= '0' && prev[0] <= '9' {
			switch w {
			case "minutes", "minute", "minut", "min", "ore", "ora", "hours", "hour", "heure", "heures", "days", "day", "zile", "jours", "weeks", "saptamani", "months", "mois", "luni", "euro", "eur", "lei", "ron", "gbp", "kg", "km":
				e.value = true
			}
		}
		tok := p.token[w]
		if tok == "" && len(w) >= 7 {
			tok = p.stems[w[:7]]
		}
		if tok == "" {
			continue
		}
		switch p.roles[tok] {
		case action:
			// Folding conflates the French station noun with a participle.
			if nounUse(prev, w) {
				continue
			}
			if prev == "not" || prev == "pas" || prev == "nu" || (i > 1 && words[i-2] == "nu") {
				continue
			}
			// A parking state followed by a location cue is a stronger
			// response to "where" than an infinitive in a request.
			switch w {
			case "parked", "parcat", "parcata", "gare", "garee", "stationne", "stationnee":
				if i+1 < len(words) {
					switch words[i+1] {
					case "at", "in", "behind", "by", "near", "outside", "on", "langa", "la", "pe", "inainte", "dupa", "a", "au", "aux", "dans", "chez", "devant", "derriere", "pres", "sur":
						e.parkedAt = true
					}
				}
			}
			e.action = true
			lastVerb = i
			e.pair = e.pair || i-lastObject <= 10
		case object:
			e.object = true
			lastObject = i
			e.pair = e.pair || i-lastVerb <= 10
		}
		e.matched[tok] = true
	}
	// In a question about a person, the first action is the focus.
	// An unrelated action in a subordinate clause is weaker evidence.
	if p.who && e.matched[p.verb] {
		for i, word := range words {
			if i > 0 && (word == "qui" || word == "will" || word == "va" || word == "who" || word == "care") {
				e.namedAnswer = true
				break
			}
		}
	}
	return e
}

// Bonuses are in units of one top RRF result. Direct evidence can overcome
// agreement between both retrievers on a merely topical result.
const topRank = 1.0 / (RRFK + 1)

func (p hybridPlan) bonus(e evidence) float64 {
	if len(e.matched) == 0 {
		return 0
	}
	score := float64(len(e.matched)) / float64(len(p.forms))
	if e.namedAnswer {
		score += 2
	}
	if e.pair && (!p.who || e.matched[p.verb]) {
		score += 2
	}
	if p.where && e.pair && e.parkedAt {
		score += 1
	}
	if p.where && e.object && e.location {
		score += 0.4
	}
	return topRank * score
}

// Only promote a requested medium when its own extracted content matches
// a second concept. A caption cannot make an unrelated attachment relevant.
func (p hybridPlan) mediaBonus(mt MediaText) float64 {
	if len(p.forms) < 2 || mt.Empty() {
		return 0
	}
	for _, source := range []struct{ kind, text string }{
		{"photo", mt.OCR}, {"voice", mt.Transcript}, {"document", mt.Doc},
	} {
		kind := p.token[source.kind]
		if kind == "" || source.text == "" {
			continue
		}
		for _, word := range NameWords(source.text) {
			if tok := p.token[word]; tok != "" && tok != kind && !searchFiller(tok) {
				return 1.25 * topRank
			}
		}
	}
	return 0
}

// Only credit a semantic match to the transcript if the embedding came
// solely from speech. A caption, OCR or document may be the actual match.
func (p hybridPlan) voiceBonus(m Message, mt MediaText, similarity float64) float64 {
	if !p.voiceRequest || strings.TrimSpace(mt.Transcript) == "" || strings.TrimSpace(m.Text) != "" || mt.OCR != "" || mt.Doc != "" {
		return 0
	}
	// Source and subject are both supported, as for an action/object pair.
	return 2*topRank + neuralScore(similarity)
}

// NeuralMinSimilarity is the lower threshold used by hybrid neural retrieval.
const NeuralMinSimilarity = 0.30

// About two RRF votes at 0.60, capped at four (two retrievers plus an
// action/object pair). Hash overlap and auxiliary lexical checks are excluded.
func neuralScore(similarity float64) float64 {
	return topRank * min(4.0, max(0.0, (similarity-NeuralMinSimilarity)*7))
}

// RankHybridContext uses only caller-filtered messages. A single nearby turn
// may supply missing evidence, but unrelated anchors inherit nothing.
func RankHybridContext(query string, hits []HybridHit, rows map[MessageKey][]Message, media map[MessageKey]MediaText, neural bool) {
	p := rewriteHybrid(query)
	if len(p.forms) < 2 && !p.where {
		return
	}
	cache := map[MessageKey]evidence{}
	read := func(m Message, mt MediaText) evidence {
		k := MessageKey{m.ChatID, m.ID}
		e, ok := cache[k]
		if !ok {
			e = p.evidence(NameWords(EmbeddableText(m.Text, mt)))
			cache[k] = e
		}
		return e
	}
	for i := range hits {
		h := &hits[i]
		m := h.Message
		base := read(m, h.MediaText)
		// Prefer a message that connects distinct terms over one that
		// simply repeats a name. Limit the effect of long pasted text.
		coverage := min(2, max(0, len(base.matched)-1))
		h.ContextScore = h.Score + 0.5*float64(coverage)*topRank
		if h.LexicalRank == 1 && len(base.matched) >= 2 {
			h.ContextScore += 0.35 * topRank
		}
		// A translated answer may share no words. Compare the direct score
		// against the semantic signal without counting the same terms twice.
		if neural && h.HasSim && h.SemanticRank > 0 {
			h.ContextScore = max(h.ContextScore, neuralScore(h.Similarity))
		}
		// Keep replies eligible: the other person may quote the answer.
		if p.ownSpeech && m.FromMe && len(base.matched) >= 2 {
			h.ContextScore += 0.5 * topRank
		}
		// A measured value helps when its subject also matches. A list of
		// quantities in an unrelated document gets no lexical priority.
		if h.HasSim && h.SemanticRank > 0 && base.value && len(base.matched) >= 2 {
			h.ContextScore += topRank
		}
		if len(base.matched) == 0 {
			continue
		}
		best := 0.0
		for _, other := range rows[MessageKey{m.ChatID, m.ID}] {
			dt := other.TS - m.TS
			const gap = int64(30 * time.Minute / time.Millisecond)
			if other.ChatID != m.ChatID || other.ID == m.ID || dt < -gap || dt > gap {
				continue
			}
			e := read(other, media[MessageKey{other.ChatID, other.ID}])
			gain := 0.0
			for tok := range e.matched {
				if !base.matched[tok] {
					gain += 0.5 / float64(len(p.forms))
				}
			}
			if base.object && !base.action && e.action || base.action && !base.object && e.object {
				gain += 0.8
			}
			if p.where && !base.location && e.location && (base.action || base.object) {
				gain += 0.2
			}
			best = max(best, gain)
		}
		h.ContextScore += best * topRank
	}
	slices.SortStableFunc(hits, func(a, b HybridHit) int {
		if a.ContextScore > b.ContextScore {
			return -1
		}
		if a.ContextScore < b.ContextScore {
			return 1
		}
		return 0
	})
}
