package main

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type DefinitionItem struct {
	Definition string   `json:"definition"`
	Example    string   `json:"example,omitempty"`
	Synonyms   []string `json:"synonyms,omitempty"`
}

type MeaningItem struct {
	PartOfSpeech string           `json:"partOfSpeech"`
	Definitions  []DefinitionItem `json:"definitions"`
	Synonyms     []string         `json:"synonyms,omitempty"`
}

type PhoneticItem struct {
	Text  string `json:"text,omitempty"`
	Audio string `json:"audio,omitempty"`
}

type DictionaryEntry struct {
	Word      string         `json:"word"`
	Phonetic  string         `json:"phonetic,omitempty"`
	Phonetics []PhoneticItem `json:"phonetics,omitempty"`
	Meanings  []MeaningItem  `json:"meanings"`
	Cached    bool           `json:"cached"`
	// Note explains when the entry is not for the exact text selected, e.g.
	// "Possessive of Abraham".
	Note string `json:"note,omitempty"`
}

// maxDictionaryResponse bounds what is read from third-party dictionary APIs.
const maxDictionaryResponse = 2 << 20

var (
	dictHTMLTagRegex    = regexp.MustCompile(`<[^>]+>`)
	dictHTMLStyleRegex  = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
	dictHTMLScriptRegex = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
)

func cleanDictionaryHTML(text string) string {
	if text == "" {
		return ""
	}
	text = dictHTMLStyleRegex.ReplaceAllString(text, "")
	text = dictHTMLScriptRegex.ReplaceAllString(text, "")
	text = dictHTMLTagRegex.ReplaceAllString(text, "")
	text = html.UnescapeString(text)
	return strings.TrimSpace(strings.Join(strings.Fields(text), " "))
}

// ---- Turning a selection into things worth looking up ----

// cleanLookupTerm strips quotes and punctuation from a selected word while keeping
// its capitalisation (dictionaries are case-sensitive: "Moses" is not "moses").
func cleanLookupTerm(raw string) string {
	t := strings.NewReplacer("’", "'", "‘", "'", "“", `"`, "”", `"`, " ", " ").Replace(raw)
	t = strings.Trim(strings.TrimSpace(t), "\"'.,;:!?()[]{}<>-—–_`*~/\\ ")
	return strings.Join(strings.Fields(t), " ")
}

func titleCase(s string) string {
	out := []rune(s)
	start := true
	for i, r := range out {
		if start && unicode.IsLetter(r) {
			out[i] = unicode.ToUpper(r)
			start = false
		} else if r == ' ' || r == '-' {
			start = true
		} else {
			start = false
		}
	}
	return string(out)
}

// caseVariants returns the term as typed, lowercase and Title Case, without repeats.
func caseVariants(t string) []string {
	lower := strings.ToLower(t)
	var out []string
	seen := map[string]bool{}
	for _, v := range []string{t, lower, titleCase(lower)} {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// possessiveBase returns the word without a possessive ending ("Abraham's" -> "Abraham").
func possessiveBase(t string) (string, bool) {
	if len(t) > 2 && (strings.HasSuffix(t, "'s") || strings.HasSuffix(t, "'S")) {
		return t[:len(t)-2], true
	}
	return "", false
}

// lemmaCandidates guesses base forms of an inflected word (plural, past tense,
// -ing, comparatives). Only used when the exact form is not in the dictionary.
func lemmaCandidates(w string) []string {
	w = strings.ToLower(w)
	var out []string
	seen := map[string]bool{w: true}
	add := func(s string) {
		if utf8.RuneCountInString(s) >= 3 && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	undouble := func(s string) {
		if n := len(s); n >= 3 && s[n-1] == s[n-2] {
			add(s[:n-1])
		}
	}
	switch {
	case strings.HasSuffix(w, "ies") && len(w) > 4:
		add(w[:len(w)-3] + "y")
	case strings.HasSuffix(w, "ied") && len(w) > 4:
		add(w[:len(w)-3] + "y")
	}
	if strings.HasSuffix(w, "ing") && len(w) > 5 {
		base := w[:len(w)-3]
		add(base)
		add(base + "e")
		undouble(base)
	}
	if strings.HasSuffix(w, "ed") && len(w) > 4 {
		base := w[:len(w)-2]
		add(base)
		add(w[:len(w)-1])
		undouble(base)
	}
	if strings.HasSuffix(w, "es") && len(w) > 4 {
		add(w[:len(w)-1])
		add(w[:len(w)-2])
	} else if strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && len(w) > 3 {
		add(w[:len(w)-1])
	}
	for _, suf := range []string{"est", "er", "ly"} {
		if strings.HasSuffix(w, suf) && len(w) > len(suf)+2 {
			base := w[:len(w)-len(suf)]
			add(base)
			add(base + "e")
			undouble(base)
		}
	}
	return out
}

type lookupCandidate struct {
	term string
	note string
}

// candidateStages lists what to try, in priority order, in stages: first the term
// as typed in its likely casings, then its possessive and inflected base forms.
func candidateStages(term string) (primary, secondary []lookupCandidate) {
	seen := map[string]bool{}
	add := func(dst *[]lookupCandidate, t, note string) {
		for _, v := range caseVariants(t) {
			if !seen[v] {
				seen[v] = true
				*dst = append(*dst, lookupCandidate{v, note})
			}
		}
	}
	add(&primary, term, "")
	if base, ok := possessiveBase(term); ok {
		add(&secondary, base, "Possessive of "+base)
	}
	if !strings.Contains(term, " ") {
		for _, lemma := range lemmaCandidates(term) {
			add(&secondary, lemma, "Showing “"+lemma+"”")
		}
	}
	return primary, secondary
}

// lookupFirst tries every candidate concurrently and returns the highest-priority
// success, as soon as no higher-priority candidate can still win.
func lookupFirst(cands []lookupCandidate, fetch func(term string) (*DictionaryEntry, error)) (*DictionaryEntry, lookupCandidate) {
	if len(cands) == 0 {
		return nil, lookupCandidate{}
	}
	type result struct {
		i int
		e *DictionaryEntry
	}
	ch := make(chan result, len(cands)) // buffered: stragglers never block
	var sem = make(chan struct{}, 6)
	for i, c := range cands {
		go func(i int, c lookupCandidate) {
			sem <- struct{}{}
			defer func() { <-sem }()
			e, err := fetch(c.term)
			if err != nil || e == nil {
				e = nil
			}
			ch <- result{i, e}
		}(i, c)
	}

	done := make([]bool, len(cands))
	found := make([]*DictionaryEntry, len(cands))
	for received := 0; received < len(cands); received++ {
		r := <-ch
		done[r.i], found[r.i] = true, r.e
		for j := 0; j < len(cands) && done[j]; j++ {
			if found[j] != nil {
				return found[j], cands[j]
			}
		}
	}
	return nil, lookupCandidate{}
}

// ---- Sources ----

var dictClient = &http.Client{Timeout: 6 * time.Second}

// fetchWiktionary looks a term up in Wiktionary (exact, case-sensitive page).
func fetchWiktionary(word string) (*DictionaryEntry, error) {
	apiWord := strings.ReplaceAll(word, " ", "_")
	apiURL := fmt.Sprintf("https://en.wiktionary.org/api/rest_v1/page/definition/%s", url.PathEscape(apiWord))

	var resp *http.Response
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		req, rerr := http.NewRequest("GET", apiURL, nil)
		if rerr != nil {
			return nil, rerr
		}
		req.Header.Set("User-Agent", "Read-e/1.0 (https://github.com/samuel025/read-e; desktop epub reader)")
		resp, err = dictClient.Do(req)
		if err == nil && resp.StatusCode < 500 {
			break
		}
		if resp != nil {
			resp.Body.Close()
		}
		time.Sleep(250 * time.Millisecond) // one retry for a transient network or server error
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("no definition found for '%s'", word)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wiktionary returned status %d", resp.StatusCode)
	}

	var data map[string][]struct {
		PartOfSpeech string `json:"partOfSpeech"`
		Definitions  []struct {
			Definition string   `json:"definition"`
			Examples   []string `json:"examples"`
		} `json:"definitions"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDictionaryResponse)).Decode(&data); err != nil {
		return nil, err
	}

	enItems, ok := data["en"]
	if !ok || len(enItems) == 0 {
		return nil, fmt.Errorf("no english definitions for '%s'", word)
	}

	entry := &DictionaryEntry{Word: word}
	for _, item := range enItems {
		meaning := MeaningItem{PartOfSpeech: item.PartOfSpeech}
		for _, d := range item.Definitions {
			defText := cleanDictionaryHTML(d.Definition)
			if defText == "" {
				continue
			}
			var exampleText string
			for _, ex := range d.Examples {
				if cleaned := cleanDictionaryHTML(ex); cleaned != "" {
					exampleText = cleaned
					break
				}
			}
			meaning.Definitions = append(meaning.Definitions, DefinitionItem{Definition: defText, Example: exampleText})
		}
		if len(meaning.Definitions) > 0 {
			entry.Meanings = append(entry.Meanings, meaning)
		}
	}
	if len(entry.Meanings) == 0 {
		return nil, fmt.Errorf("no valid definitions found for '%s'", word)
	}
	return entry, nil
}

var datamusePOS = map[string]string{"n": "noun", "v": "verb", "adj": "adjective", "adv": "adverb", "u": "other"}

// parseDatamuseDefs builds an entry from a Datamuse response ("pos\tdefinition" strings)
// if it contains the requested word.
func parseDatamuseDefs(body []byte, word string) *DictionaryEntry {
	var items []struct {
		Word        string   `json:"word"`
		Defs        []string `json:"defs"`
		DefHeadword string   `json:"defHeadword"`
	}
	if json.Unmarshal(body, &items) != nil {
		return nil
	}
	for _, it := range items {
		if !strings.EqualFold(it.Word, word) || len(it.Defs) == 0 {
			continue
		}
		entry := &DictionaryEntry{Word: word}
		if it.DefHeadword != "" {
			entry.Word = it.DefHeadword
		}
		var order []string
		byPOS := map[string][]DefinitionItem{}
		for _, d := range it.Defs {
			pos, text, _ := strings.Cut(d, "\t")
			text = cleanDictionaryHTML(text)
			if text == "" {
				continue
			}
			name := datamusePOS[pos]
			if name == "" {
				name = pos
			}
			if _, seen := byPOS[name]; !seen {
				order = append(order, name)
			}
			byPOS[name] = append(byPOS[name], DefinitionItem{Definition: text})
		}
		for _, name := range order {
			entry.Meanings = append(entry.Meanings, MeaningItem{PartOfSpeech: name, Definitions: byPOS[name]})
		}
		if len(entry.Meanings) > 0 {
			return entry
		}
	}
	return nil
}

// lookupDatamuseDefs uses Datamuse's definitions, which cover many names and
// terms the other sources miss.
func lookupDatamuseDefs(word string) (*DictionaryEntry, error) {
	resp, err := dictClient.Get("https://api.datamuse.com/words?md=d&max=5&sp=" + url.QueryEscape(word))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("datamuse returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDictionaryResponse))
	if err != nil {
		return nil, err
	}
	if e := parseDatamuseDefs(body, word); e != nil {
		return e, nil
	}
	return nil, fmt.Errorf("no definition found for '%s'", word)
}

// fetchDatamuseInfo queries Datamuse for IPA phonetics and synonyms with a short timeout
func fetchDatamuseInfo(word string) (string, []string) {
	ipaURL := fmt.Sprintf("https://api.datamuse.com/words?sp=%s&qe=sp&md=r&ipa=1", url.QueryEscape(word))
	synURL := fmt.Sprintf("https://api.datamuse.com/words?rel_syn=%s&max=6", url.QueryEscape(word))

	client := &http.Client{Timeout: 2 * time.Second}
	var ipa string
	var synonyms []string

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		resp, err := client.Get(ipaURL)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return
		}
		var items []struct {
			Word string   `json:"word"`
			Tags []string `json:"tags"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&items); err == nil {
			for _, item := range items {
				if strings.EqualFold(item.Word, word) {
					for _, tag := range item.Tags {
						if strings.HasPrefix(tag, "ipa_pron:") {
							if val := strings.TrimPrefix(tag, "ipa_pron:"); val != "" {
								ipa = "/" + val + "/"
								return
							}
						}
					}
				}
			}
		}
	}()

	go func() {
		defer wg.Done()
		resp, err := client.Get(synURL)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return
		}
		var items []struct {
			Word string `json:"word"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&items); err == nil {
			for _, item := range items {
				if item.Word != "" && !strings.EqualFold(item.Word, word) {
					synonyms = append(synonyms, item.Word)
				}
			}
		}
	}()

	wg.Wait()
	return ipa, synonyms
}

// lookupFreeDictionaryAPI queries api.dictionaryapi.dev as a secondary source
func lookupFreeDictionaryAPI(word string) (*DictionaryEntry, error) {
	apiURL := fmt.Sprintf("https://api.dictionaryapi.dev/api/v2/entries/en/%s", url.PathEscape(word))
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get(apiURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxDictionaryResponse))
	if err != nil {
		return nil, err
	}

	var rawEntries []struct {
		Word      string `json:"word"`
		Phonetic  string `json:"phonetic"`
		Phonetics []struct {
			Text  string `json:"text"`
			Audio string `json:"audio"`
		} `json:"phonetics"`
		Meanings []struct {
			PartOfSpeech string `json:"partOfSpeech"`
			Definitions  []struct {
				Definition string   `json:"definition"`
				Example    string   `json:"example"`
				Synonyms   []string `json:"synonyms"`
			} `json:"definitions"`
			Synonyms []string `json:"synonyms"`
		} `json:"meanings"`
	}

	if err := json.Unmarshal(bodyBytes, &rawEntries); err != nil || len(rawEntries) == 0 {
		return nil, fmt.Errorf("empty response")
	}

	first := rawEntries[0]
	entry := &DictionaryEntry{Word: first.Word, Phonetic: first.Phonetic}

	for _, p := range first.Phonetics {
		if p.Audio != "" || p.Text != "" {
			entry.Phonetics = append(entry.Phonetics, PhoneticItem{Text: p.Text, Audio: p.Audio})
		}
	}
	if entry.Phonetic == "" {
		for _, p := range entry.Phonetics {
			if p.Text != "" {
				entry.Phonetic = p.Text
				break
			}
		}
	}

	for _, m := range first.Meanings {
		meaning := MeaningItem{PartOfSpeech: m.PartOfSpeech, Synonyms: m.Synonyms}
		for _, d := range m.Definitions {
			meaning.Definitions = append(meaning.Definitions, DefinitionItem{Definition: d.Definition, Example: d.Example, Synonyms: d.Synonyms})
		}
		entry.Meanings = append(entry.Meanings, meaning)
	}
	if len(entry.Meanings) == 0 {
		return nil, fmt.Errorf("no definitions for '%s'", word)
	}
	return entry, nil
}

// fetchFallback tries the secondary sources for one term.
func fetchFallback(term string) (*DictionaryEntry, error) {
	if e, err := lookupFreeDictionaryAPI(term); err == nil && e != nil {
		return e, nil
	}
	return lookupDatamuseDefs(term)
}

// LookupWord finds a definition: the local cache first, then Wiktionary (trying the
// word as typed, other capitalisations, then possessive and inflected base forms),
// then the Free Dictionary and Datamuse.
func (a *App) LookupWord(rawWord string) (*DictionaryEntry, error) {
	term := cleanLookupTerm(rawWord)
	if term == "" || utf8.RuneCountInString(term) > 60 {
		return nil, fmt.Errorf("invalid word")
	}

	// 1. Local cache (instant & offline); keyed by the exact (case-sensitive) text
	if cachedJSON, err := a.store.GetCachedDefinition(term); err == nil && cachedJSON != "" {
		var entry DictionaryEntry
		if json.Unmarshal([]byte(cachedJSON), &entry) == nil {
			entry.Cached = true
			return &entry, nil
		}
	}

	// Pronunciation and synonyms are fetched while the definition is being found
	// (for the most likely spelling) so they do not add to the wait.
	guess := strings.ToLower(term)
	type extras struct {
		ipa  string
		syns []string
	}
	extrasCh := make(chan extras, 1)
	go func() {
		ipa, syns := fetchDatamuseInfo(guess)
		extrasCh <- extras{ipa, syns}
	}()

	// 2. Wiktionary for the word as typed, then its base forms, then other sources
	primary, secondary := candidateStages(term)
	entry, cand := lookupFirst(primary, fetchWiktionary)
	if entry == nil {
		entry, cand = lookupFirst(secondary, fetchWiktionary)
	}
	if entry == nil {
		entry, cand = lookupFirst(append(append([]lookupCandidate{}, primary...), secondary...), fetchFallback)
	}
	if entry == nil {
		return nil, fmt.Errorf("no definition found for '%s'", term)
	}
	if cand.note != "" {
		entry.Note = cand.note
	}

	// 3. Attach pronunciation and synonyms to entries that lack them
	if entry.Phonetic == "" {
		var ex extras
		if strings.EqualFold(cand.term, guess) {
			ex = <-extrasCh // already in flight
		} else {
			ex.ipa, ex.syns = fetchDatamuseInfo(cand.term) // a base form was used instead
		}
		if ex.ipa != "" {
			entry.Phonetic = ex.ipa
			entry.Phonetics = append(entry.Phonetics, PhoneticItem{Text: ex.ipa})
		}
		if len(ex.syns) > 0 && len(entry.Meanings) > 0 && len(entry.Meanings[0].Synonyms) == 0 {
			entry.Meanings[0].Synonyms = ex.syns
		}
	}

	// 4. Cache for offline use
	if encoded, err := json.Marshal(entry); err == nil {
		_ = a.store.SaveCachedDefinition(term, string(encoded))
	}
	return entry, nil
}

// SuggestWords returns similarly spelled words for a term that was not found.
func (a *App) SuggestWords(rawWord string) []string {
	term := cleanLookupTerm(rawWord)
	if term == "" || utf8.RuneCountInString(term) > 60 {
		return nil
	}
	resp, err := dictClient.Get("https://api.datamuse.com/words?max=12&sp=" + url.QueryEscape(strings.ToLower(term)))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var items []struct {
		Word string `json:"word"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, maxDictionaryResponse)).Decode(&items) != nil {
		return nil
	}
	var out []string
	for _, it := range items {
		if it.Word != "" && !strings.EqualFold(it.Word, term) {
			out = append(out, it.Word)
			if len(out) == 6 {
				break
			}
		}
	}
	return out
}
