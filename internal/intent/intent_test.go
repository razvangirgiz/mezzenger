package intent

import "testing"

func TestRuleClassifier(t *testing.T) {
	c := Rule()
	cases := []struct {
		text string
		want string
	}{
		{"Bună, ai trimis factura?", Price},
		{"How much is the fee?", Price},
		{"Cât costă transportul?", Price},
		{"I want to adopt the puppy", Adoption},
		{"Aș vrea să adopt un cățel", Adoption},
		{"vreau un câine de la voi", Adoption},
		{"Bună, mă interesează un câine", Adoption},
		{"caut un cățel", Adoption},
		{"is the dog still available?", Adoption},
		{"când pot veni să o văd", Scheduling},
		{"Can we meet tomorrow at 8?", Scheduling},
		{"La ce oră plecăm?", Scheduling},
		{"vineri seara e bine", Scheduling},
		{"You won a bitcoin giveaway, click here", Spam},
		{"Mulțumesc!", Other},
		{"", Other},
		{"how much to adopt the puppy tomorrow", Adoption},
		{"adopt this puppy and click here for free money", Spam},
		{"When will the van arrive in Dover?", Transport},
		{"Când ajunge duba la Calais?", Transport},
		{"Does she have her pet passport?", Transport},
		{"Is Bella still available?", Adoption},
		{"We passed the home check today", Adoption},
		{"Aș vrea să o iau, mai e disponibil cățelușul?", Adoption},
		{"Where is the pickup point?", Transport},
	}
	for _, tc := range cases {
		if got := c.Classify(tc.text); got != tc.want {
			t.Errorf("%q: got %s, want %s", tc.text, got, tc.want)
		}
	}
	if !Valid(Other) || !Valid(Transport) || Valid("nope") {
		t.Fatal("valid set")
	}
}
