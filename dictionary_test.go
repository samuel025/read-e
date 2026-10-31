package main

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestCleanLookupTerm(t *testing.T) {
	cases := map[string]string{
		"Moses":        "Moses",
		"  “Selah,” ":  "Selah",
		"God’s":        "God's",
		"(Abraham's)":  "Abraham's",
		"sons'":        "sons",
		"new  york ":   "new york",
		"don’t":        "don't",
		"—well-known.": "well-known",
		"":             "",
	}
	for in, want := range cases {
		if got := cleanLookupTerm(in); got != want {
			t.Errorf("cleanLookupTerm(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCaseVariants(t *testing.T) {
	cases := map[string][]string{
		"Moses":      {"Moses", "moses"},
		"moses":      {"moses", "Moses"},
		"new york":   {"new york", "New York"},
		"DNA":        {"DNA", "dna", "Dna"},
		"well-known": {"well-known", "Well-Known"},
	}
	for in, want := range cases {
		if got := caseVariants(in); !reflect.DeepEqual(got, want) {
			t.Errorf("caseVariants(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestPossessiveBase(t *testing.T) {
	if b, ok := possessiveBase("Abraham's"); !ok || b != "Abraham" {
		t.Errorf("got %q %v", b, ok)
	}
	for _, w := range []string{"don't", "its", "'s", "sons"} {
		if _, ok := possessiveBase(w); ok {
			t.Errorf("%q is not possessive", w)
		}
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestLemmaCandidates(t *testing.T) {
	cases := map[string]string{
		"cities": "city", "studies": "study", "walked": "walk", "loved": "love",
		"running": "run", "making": "make", "boxes": "box", "houses": "house",
		"stopped": "stop", "tried": "try", "pharisees": "pharisee", "fastest": "fast",
	}
	for in, want := range cases {
		if got := lemmaCandidates(in); !contains(got, want) {
			t.Errorf("lemmaCandidates(%q) = %v, want it to include %q", in, got, want)
		}
	}
	if got := lemmaCandidates("grass"); contains(got, "gras") {
		t.Errorf("'ss' words are not plurals: %v", got)
	}
}

func TestCandidateStages(t *testing.T) {
	primary, secondary := candidateStages("Abraham's")
	var p, s []string
	for _, c := range primary {
		p = append(p, c.term)
	}
	for _, c := range secondary {
		s = append(s, c.term)
	}
	if !reflect.DeepEqual(p, []string{"Abraham's", "abraham's"}) {
		t.Errorf("primary = %v", p)
	}
	if len(secondary) == 0 || secondary[0].term != "Abraham" || secondary[0].note != "Possessive of Abraham" {
		t.Errorf("secondary = %+v", secondary)
	}
	if !contains(s, "abraham") {
		t.Errorf("base form should also be tried in lowercase: %v", s)
	}
}

func entryFor(w string) *DictionaryEntry { return &DictionaryEntry{Word: w} }

func TestLookupFirstPriorityAndEarlyReturn(t *testing.T) {
	cands := []lookupCandidate{{term: "a"}, {term: "b"}, {term: "c"}}

	// A slow higher-priority success beats a faster lower-priority one
	got, c := lookupFirst(cands, func(term string) (*DictionaryEntry, error) {
		if term == "a" {
			time.Sleep(150 * time.Millisecond)
		}
		return entryFor(term), nil
	})
	if got == nil || c.term != "a" {
		t.Errorf("want candidate a, got %v %v", got, c)
	}

	// Failures fall through to the next candidate
	got, c = lookupFirst(cands, func(term string) (*DictionaryEntry, error) {
		if term == "c" {
			return entryFor(term), nil
		}
		return nil, errors.New("nope")
	})
	if got == nil || c.term != "c" {
		t.Errorf("want candidate c, got %v %v", got, c)
	}

	// A winner is returned without waiting for slower, lower-priority lookups
	start := time.Now()
	got, _ = lookupFirst(cands, func(term string) (*DictionaryEntry, error) {
		if term == "a" {
			return entryFor(term), nil
		}
		time.Sleep(2 * time.Second)
		return entryFor(term), nil
	})
	if got == nil || time.Since(start) > time.Second {
		t.Errorf("should return early, took %v", time.Since(start))
	}

	if got, _ := lookupFirst(cands, func(string) (*DictionaryEntry, error) { return nil, errors.New("x") }); got != nil {
		t.Error("no success must give nil")
	}
	if got, _ := lookupFirst(nil, nil); got != nil {
		t.Error("no candidates must give nil")
	}
}

func TestParseDatamuseDefs(t *testing.T) {
	body := []byte(`[{"word":"moses","score":1,"defs":["n\t(biblical) The patriarch who led the Hebrews out of Egypt.","n\tA male given name.","v\tTo lead."],"defHeadword":"Moses"},{"word":"mose","defs":["n\tnot it"]}]`)
	e := parseDatamuseDefs(body, "Moses")
	if e == nil || e.Word != "Moses" || len(e.Meanings) != 2 {
		t.Fatalf("unexpected entry: %+v", e)
	}
	if e.Meanings[0].PartOfSpeech != "noun" || len(e.Meanings[0].Definitions) != 2 || e.Meanings[1].PartOfSpeech != "verb" {
		t.Errorf("meanings = %+v", e.Meanings)
	}
	if parseDatamuseDefs(body, "Aaron") != nil {
		t.Error("a different word must not match")
	}
	if parseDatamuseDefs([]byte(`not json`), "x") != nil {
		t.Error("bad JSON must give nil")
	}
}
