package store

import "testing"

func TestHybridContextPreservesSemanticOnlyRank(t *testing.T) {
	hits := []HybridHit{
		{Message: Message{ID: "answer", Text: "Aștept lângă fântână."}, Score: topRank, SemanticRank: 1, HasSim: true, Similarity: 0.73},
		{Message: Message{ID: "other", Text: "A fountain pen."}, Score: topRank / 2, LexicalRank: 100},
	}
	RankHybridContext("Where is the fountain meeting point?", hits, nil, nil, true)
	if hits[0].Message.ID != "answer" || hits[0].ContextScore < hits[0].Score {
		t.Errorf("lost semantic score for translated message: %+v", hits)
	}
}

func TestHybridContextReranksTranslatedAnswersAboveIsolatedWords(t *testing.T) {
	hits := []HybridHit{
		{Message: Message{ID: "other", Text: "Late for dinner."}, Score: 2 * topRank, LexicalRank: 1, SemanticRank: 8, HasSim: true, Similarity: .41},
		{Message: Message{ID: "answer", Text: "Ploaia a amânat sosirea feribotului."}, Score: topRank, SemanticRank: 1, HasSim: true, Similarity: .71},
	}
	RankHybridContext("Why was the ferry late?", hits, nil, nil, true)
	if hits[0].Message.ID != "answer" {
		t.Errorf("weak topical match outranks translation: %+v", hits)
	}
}

func TestInflectedMultilingualActions(t *testing.T) {
	for _, tc := range []struct{ q, body string }{
		{"Când recuperez cheile?", "Je peux récupérer les clés demain."},
		{"Où chercher les chiens ?", "Trebuie să ridic câinii înainte de prânz."},
		{"How many packages were delivered?", "Am livrat coletele dimineață."},
	} {
		p := rewriteHybrid(tc.q)
		if !p.evidence(NameWords(tc.body)).pair {
			t.Errorf("missing action/object pair for %q", tc.q)
		}
	}
}

func TestHybridContextIgnoresUncalibratedSimilarity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		neural bool
		rank   int
		want   float64
	}{
		{"hash", false, 1, topRank},
		{"cosine check on a word match", true, 0, topRank},
		{"neural score is capped", true, 1, 4 * topRank},
	} {
		hits := []HybridHit{{Message: Message{ID: "one", Text: "A different topic"}, Score: topRank, SemanticRank: tc.rank, HasSim: true, Similarity: 1}}
		RankHybridContext("When did the parcel arrive?", hits, nil, nil, tc.neural)
		if hits[0].ContextScore != tc.want {
			t.Errorf("%s score %v, want %v", tc.name, hits[0].ContextScore, tc.want)
		}
	}
}

func TestHybridContextCountsDistinctTerms(t *testing.T) {
	hits := []HybridHit{
		{Message: Message{ID: "one", Text: "Note note note note note."}, Score: topRank},
		{Message: Message{ID: "many", Text: "Note style blue pastel desk."}, Score: topRank},
	}
	RankHybridContext("Note style blue pastel desk", hits, nil, nil, false)
	if hits[0].Message.ID != "many" || hits[0].ContextScore != 2*topRank || hits[1].ContextScore != topRank {
		t.Errorf("expected bounded credit for distinct topics: %+v", hits)
	}
}

func TestDistinctWaitingAndGreeting(t *testing.T) {
	plan := rewriteHybrid("Cine ne așteaptă la stație?")
	if !plan.evidence(NameWords("I will wait for you.")).action || plan.evidence(NameWords("Welcome to the concert.")).action {
		t.Error("waiting and greeting should not collapse into one action")
	}
}

func TestQuantityAndEnglishCatAreDistinct(t *testing.T) {
	for _, query := range []string{"Câți invitați vin?", "Cati vin?", "Câte minute durează cursul?", "Cat costa biletul?", "Cu cât întârzie trenul?", "How long is the commute?", "Combien de jours ?"} {
		if !rewriteHybrid(query).quantity {
			t.Errorf("quantity not recognized in %q", query)
		}
	}
	for _, query := range []string{"cat food prices", "Cat at the gate", "the cat", "cat"} {
		if rewriteHybrid(query).quantity {
			t.Errorf("treated an animal as a quantity in %q", query)
		}
	}
	if plan := rewriteHybrid("Cât durează cursul?"); plan.token["pisica"] != "" {
		t.Error("Romanian interrogative expanded as an animal")
	}
	if plan := rewriteHybrid("cat food"); plan.token["pisica"] == "" {
		t.Error("English cat lost its translation")
	}
}

func TestMeasuredValuesNeedTopicAndSemanticEvidence(t *testing.T) {
	text := "Transfer aeroport 40 minute"
	hits := []HybridHit{
		{Message: Message{ID: "reference", Text: "Transfer aeroport 40"}, HasSim: true, SemanticRank: 2, Score: topRank},
		{Message: Message{ID: "value", Text: text}, HasSim: true, SemanticRank: 3, Score: topRank},
		{Message: Message{ID: "unrelated", Text: "Cinematograf 40 minute"}, HasSim: true, SemanticRank: 1, Score: topRank},
		{Message: Message{ID: "words", Text: text}, Score: topRank},
	}
	RankHybridContext("Cât durează transfer aeroport?", hits, nil, nil, true)
	if hits[0].Message.ID != "value" || hits[0].ContextScore <= hits[1].ContextScore {
		t.Errorf("expected a direct measurement, got %+v", hits)
	}
}

func TestMultitermStemsAndSpecificChannels(t *testing.T) {
	p := rewriteHybrid("Când încep festivitățile anuale?")
	if len(p.evidence(NameWords("Festivitatea are loc în mai")).matched) == 0 {
		t.Error("missing inflected term")
	}
	if len(rewriteHybrid("festivitățile").stems) != 0 || len(rewriteHybrid("cod Q123456789").stems) != 0 {
		t.Error("unexpected expansion of one term or a code")
	}
	if rewriteHybrid("trimite email").token["messenger"] != "" {
		t.Error("a specific medium cannot expand to a different medium")
	}
}

func TestCalendarTermsInContext(t *testing.T) {
	for _, query := range []string{"Cine mai vine pe 3 mai?", "Ce mai rămâne din mai?", "Concertul în luna mai"} {
		if rewriteHybrid(query).token["may"] == "" {
			t.Errorf("missing month in %q", query)
		}
	}
	if rewriteHybrid("Cine mai vine la teatru?").token["may"] != "" {
		t.Error("interpreted an adverb as a month")
	}
	for _, tc := range []struct{ query, word string }{
		{"zi liberă", "holiday"},
		{"spectacole miercuri", "wednesday"},
		{"atelier în iulie", "juillet"},
		{"estimation du départ", "estimate"},
		{"Schimbarea orarului", "changes"},
	} {
		if rewriteHybrid(tc.query).token[tc.word] == "" {
			t.Errorf("missing equivalent %q in %q", tc.word, tc.query)
		}
	}
	if rewriteHybrid("loc liber pentru două zile").token["holiday"] != "" {
		t.Error("treated an available seat as time off")
	}
}

func TestExplicitSpeakerPreference(t *testing.T) {
	for _, query := range []string{"Ce am zis despre bilete concert?", "What did I say about concert tickets?", "J’ai dit quoi sur les billets de concert ?"} {
		hits := []HybridHit{
			{Message: Message{ID: "peer", Text: "Bilete concert"}, Score: topRank},
			{Message: Message{ID: "me", FromMe: true, Text: "Bilete concert"}, Score: topRank},
			{Message: Message{ID: "weak", FromMe: true, Text: "Concert"}, Score: topRank},
		}
		RankHybridContext(query, hits, nil, nil, false)
		if hits[0].Message.ID != "me" || hits[1].Message.ID != "peer" || hits[2].ContextScore != topRank {
			t.Errorf("speaker evidence for %q: %+v", query, hits)
		}
	}
	for _, query := range []string{"Ce mi-a zis despre bilete?", "Când am luat bilete?", "What did he tell me?"} {
		if rewriteHybrid(query).ownSpeech {
			t.Errorf("incorrectly inferred author for %q", query)
		}
	}
}

func TestVoiceSourceRequiresExplicitRequestAndUnmixedContent(t *testing.T) {
	for _, query := range []string{"din vocală", "mesaj vocal", "voice note", "la transcription", "transcrierea"} {
		plan := rewriteHybrid(query)
		mt := MediaText{Transcript: "La mer"}
		if plan.voiceBonus(Message{}, mt, .6) == 0 || plan.voiceBonus(Message{Text: "A caption"}, mt, .6) != 0 ||
			plan.voiceBonus(Message{}, MediaText{Transcript: "La mer", Doc: "A document"}, .6) != 0 ||
			plan.voiceBonus(Message{}, MediaText{OCR: "Photograph"}, .6) != 0 {
			t.Errorf("incorrect voice evidence for %q", query)
		}
	}
	for _, query := range []string{"singing voice", "audio equipment", "concert vocal"} {
		if rewriteHybrid(query).voiceRequest {
			t.Errorf("unexpected voice search: %s", query)
		}
	}
}
