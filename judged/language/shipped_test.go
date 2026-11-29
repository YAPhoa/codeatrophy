package language

import "testing"

// The languages shipped in judged/languages/ pass the checks judged makes at
// start, so a broken manifest fails here rather than in the image.
func TestShippedLanguagesLoad(t *testing.T) {
	langs, problems, err := LoadAll("../languages")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("%s: %v", p.Dir, p.Err)
	}
	for _, id := range []string{"c", "python", "go"} {
		if _, ok := langs[id]; !ok {
			t.Errorf("language %s did not load", id)
		}
	}
}
