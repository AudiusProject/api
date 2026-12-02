package searchv1

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/aquasecurity/esquery"
	"github.com/elastic/go-elasticsearch/v8"
	"github.com/elastic/go-elasticsearch/v8/esapi"
	"github.com/tidwall/gjson"
	"github.com/tidwall/pretty"
)

func toAnySlice[T any](slice []T) []any {
	result := make([]any, len(slice))
	for i, v := range slice {
		result[i] = v
	}
	return result
}

type dsl = map[string]any

// sortWithField orders by a field instead of by score. minScore keeps the
// loosest text matches out, which would otherwise sort to the top by date.
func sortWithField(innerQuery map[string]any, sortField, direction string, minScore float64) string {
	body := dsl{
		"query": innerQuery,
		"sort":  []dsl{{sortField: dsl{"order": direction}}},
	}
	if minScore > 0 {
		body["min_score"] = minScore
	}
	out, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(out)
}

// recentMinScore is the weakest tier a result can have when sorting by date:
// below it are scattered typo and fragment matches.
func recentMinScore(query string) float64 {
	if !hasQuery(query) {
		return 0
	}
	return 8
}

// normalizeQuery collapses whitespace and also returns the query with no
// spaces, so 'Stereo Steve' can match the handle 'StereoSteve'.
func normalizeQuery(query string) (string, string) {
	words := strings.Fields(query)
	return strings.Join(words, " "), strings.Join(words, "")
}

// squash keeps only letters and digits, lowercased, the same way the squashed
// index fields are built. 'Kato On The Track' and 'katoonthetrack' squash alike.
func squash(query string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(query) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// A pasted link searches for what it points at.
// https://audius.co/skrillex/kliptown-empyrean becomes 'skrillex kliptown empyrean'.
func cleanQuery(query string) string {
	query = strings.TrimSpace(query)
	lower := strings.ToLower(query)
	for _, prefix := range []string{"https://", "http://"} {
		lower = strings.TrimPrefix(lower, prefix)
	}
	lower = strings.TrimPrefix(lower, "www.")
	if path, ok := strings.CutPrefix(lower, "audius.co/"); ok && !strings.Contains(query, " ") {
		path, _, _ = strings.Cut(path, "?")
		path = strings.NewReplacer("/", " ", "-", " ").Replace(path)
		return strings.Join(strings.Fields(path), " ")
	}
	// '@handle' the way it is written in a mention
	if rest, ok := strings.CutPrefix(query, "@"); ok {
		return rest
	}
	return query
}

// linking words people type between a title and an artist: 'stay by justin bieber'
var fillerWords = map[string]bool{"by": true, "ft": true, "ft.": true, "feat": true, "feat.": true, "featuring": true, "-": true, "x": true, "&": true, "and": true}

// withoutFillerWords returns "" when there is nothing to drop.
func withoutFillerWords(query string) string {
	words := strings.Fields(query)
	kept := make([]string, 0, len(words))
	for _, word := range words {
		if !fillerWords[strings.ToLower(word)] {
			kept = append(kept, word)
		}
	}
	if len(kept) == len(words) || len(kept) < 2 {
		return ""
	}
	return strings.Join(kept, " ")
}

// tier gives every doc matching filter the same score. Text relevance is the
// best tier a doc reaches, so BM25 quirks can't outrank a closer match.
func tier(boost float64, filter dsl) dsl {
	return dsl{"constant_score": dsl{"filter": filter, "boost": boost}}
}

func bestTier(tiers ...dsl) esquery.Mappable {
	return esquery.CustomQuery(dsl{"dis_max": dsl{"queries": tiers}})
}

func anyOf(queries ...dsl) dsl {
	return dsl{"bool": dsl{"should": queries, "minimum_should_match": 1}}
}

func allOf(queries ...dsl) dsl {
	return dsl{"bool": dsl{"must": queries}}
}

func ciTerm(field, value string) dsl {
	return dsl{"term": dsl{field: dsl{"value": value, "case_insensitive": true}}}
}

func ciPrefix(field, value string) dsl {
	return dsl{"prefix": dsl{field: dsl{"value": value, "case_insensitive": true}}}
}

// An empty value would match every doc as a prefix, so it matches none.
var matchNone = dsl{"match_none": dsl{}}

func term(field, value string) dsl {
	if value == "" {
		return matchNone
	}
	return dsl{"term": dsl{field: value}}
}

func prefix(field, value string) dsl {
	if value == "" {
		return matchNone
	}
	return dsl{"prefix": dsl{field: value}}
}

// fuzzyTerm tolerates typos across the whole value, so it also catches
// two letters swapped across a word break.
func fuzzyTerm(field, value string) dsl {
	if value == "" {
		return matchNone
	}
	return dsl{"fuzzy": dsl{field: dsl{
		"value":          value,
		"fuzziness":      "AUTO",
		"prefix_length":  1,
		"max_expansions": fuzzyExpansions,
	}}}
}

func matchPhrase(field, query string) dsl {
	return dsl{"match_phrase": dsl{field: query}}
}

// allWordsPrefix matches docs where every word is in one of the fields.
// The last word is treated as a prefix, for search as you type.
func allWordsPrefix(query string, fields ...string) dsl {
	return dsl{"multi_match": dsl{
		"query":    query,
		"fields":   fields,
		"type":     "bool_prefix",
		"operator": "and",
	}}
}

// fuzzyWords tolerates typos. Each word has to match in at least one field.
func fuzzyWords(query string, fields ...string) dsl {
	words := strings.Fields(query)
	if len(words) > maxFuzzyWords {
		words = words[:maxFuzzyWords]
	}
	must := make([]dsl, len(words))
	for i, word := range words {
		must[i] = dsl{"multi_match": dsl{
			"query":          word,
			"fields":         fields,
			"fuzziness":      "AUTO",
			"prefix_length":  1,
			"max_expansions": fuzzyExpansions,
		}}
	}
	return allOf(must...)
}

const maxFuzzyWords = 6

// A short word has many neighbours one edit away: 'tan' is near tap, ten, than.
// The default of 50 often stops before reaching the one the typo was meant to be.
const fuzzyExpansions = 500

// wordsPrefix needs each word in at least one field, with the last word as a prefix.
func wordsPrefix(query string, fields ...string) dsl {
	words := strings.Fields(query)
	must := make([]dsl, len(words))
	for i, word := range words {
		clause := dsl{"query": word, "fields": fields}
		if i == len(words)-1 {
			clause["type"] = "phrase_prefix"
			clause["max_expansions"] = 200
		}
		must[i] = dsl{"multi_match": clause}
	}
	return allOf(must...)
}

// ngrams matches on the 3 and 4 letter chunks in the suggest field, which is
// how a query finds text in the middle of a word.
func ngrams(query, minimumShouldMatch string) dsl {
	return dsl{"match": dsl{"suggest": dsl{
		"query":                query,
		"minimum_should_match": minimumShouldMatch,
	}}}
}

// ngramsCoverQuery is false when a word is too short to have an ngram.
// The suggest field would ignore that word and match on the rest.
func ngramsCoverQuery(query string) bool {
	for _, word := range strings.Fields(query) {
		if len([]rune(word)) < 3 {
			return false
		}
	}
	return true
}

// titleTiers ranks tracks and playlists, which share title and user fields.
// tagFields are searched too: a match counts, but for less than the title.
func titleTiers(rawQuery string, tagsBoost float64, tagFields ...string) esquery.Mappable {
	query, noSpaces := normalizeQuery(cleanQuery(rawQuery))
	squashed := squash(query)
	everything := []string{"title", "user.name", "user.handle"}

	tiers := []dsl{
		tier(100, anyOf(
			ciTerm("title.keyword", query),
			term("title.squashed", squashed),
		)),
		tier(60, anyOf(
			ciPrefix("title.keyword", query),
			prefix("title.squashed", squashed),
		)),
		tier(50, matchPhrase("title", query)),
		// every word is in the title or the artist: 'skrillex bangarang'
		tier(40, crossFields(query, everything...)),
		tier(40, anyOf(
			ciTerm("user.handle.keyword", noSpaces),
			ciTerm("user.name.keyword", query),
			term("user.handle.squashed", squashed),
			term("user.name.squashed", squashed),
		)),
		// same, while the last word is still being typed: 'skrillex bang'
		tier(30, anyOf(
			wordsPrefix(query, everything...),
			ciPrefix("user.handle.keyword", noSpaces),
			ciPrefix("user.name.keyword", query),
			prefix("user.handle.squashed", squashed),
			prefix("user.name.squashed", squashed),
		)),
		// typos, with every word in the title
		tier(12, anyOf(
			dsl{"match": dsl{"title": dsl{
				"query":          query,
				"operator":       "and",
				"fuzziness":      "AUTO",
				"prefix_length":  1,
				"max_expansions": fuzzyExpansions,
			}}},
			fuzzyTerm("title.squashed", squashed),
		)),
		tier(tagsBoost, crossFields(query, tagFields...)),
		tier(5, fuzzyWords(query, everything...)),
	}
	if trimmed := withoutFillerWords(query); trimmed != "" {
		tiers = append(tiers,
			tier(35, crossFields(trimmed, everything...)),
			tier(4, fuzzyWords(trimmed, everything...)),
		)
	}
	if ngramsCoverQuery(query) {
		tiers = append(tiers, tier(10, ngrams(query, "100%")))
	} else {
		tiers = append(tiers, tier(1, ngrams(query, "100%")))
	}
	return bestTier(tiers...)
}

func crossFields(query string, fields ...string) dsl {
	return dsl{"multi_match": dsl{
		"query":    query,
		"fields":   fields,
		"type":     "cross_fields",
		"operator": "and",
	}}
}

func hasQuery(query string) bool {
	return strings.TrimSpace(cleanQuery(query)) != ""
}

func socialsLookup(myID int32, path string) dsl {
	return dsl{"terms": dsl{"_id": dsl{
		"index": "socials",
		"id":    fmt.Sprintf("%d", myID),
		"path":  path,
	}}}
}

// popularityFunction scales a score by log(count)^2. The log keeps a huge
// account with a loose match from burying a small account with a close one.
func popularityFunction(field string) dsl {
	source := fmt.Sprintf("double c = doc['%s'].size() == 0 ? 0 : doc['%s'].value; double l = Math.log(3 + Math.max(c, 0)); return l * l;", field, field)
	return dsl{"script_score": dsl{"script": dsl{"source": source}}}
}

// countFunction scales a score by count+1. A plain field_value_factor
// multiplies by the raw count, which zeroes out anything with a count of 0.
func countFunction(field string) dsl {
	source := fmt.Sprintf("(doc['%s'].size() == 0 ? 0 : doc['%s'].value) + 1", field, field)
	return dsl{"script_score": dsl{"script": dsl{"source": source}}}
}

func weightFunction(weight float64, filter dsl) dsl {
	return dsl{"filter": filter, "weight": weight}
}

func functionScoreDSL(innerQuery map[string]any, functions ...dsl) string {
	body, err := json.Marshal(dsl{
		"query": dsl{
			"function_score": dsl{
				"query":      innerQuery,
				"functions":  functions,
				"boost_mode": "multiply",
				"score_mode": "multiply",
			},
		},
	})
	if err != nil {
		panic(err)
	}
	return string(body)
}

func SearchAndPluck(esClient *elasticsearch.Client, index, dsl string, limit, offset int) ([]int32, error) {

	// set to true to debug scoring (locally)
	// don't leave in in prod tho
	explain := false

	req := esapi.SearchRequest{
		Index:   []string{index},
		Body:    strings.NewReader(dsl),
		Source:  []string{"false"},
		Size:    &limit,
		From:    &offset,
		Explain: &explain,
	}

	res, err := req.Do(context.Background(), esClient)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()

	if res.IsError() {
		return nil, fmt.Errorf("search %s failed: %s", index, res.String())
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	if explain {
		pprintJson(string(body))
	}

	result := []int32{}
	for _, hit := range gjson.GetBytes(body, "hits.hits").Array() {
		id := hit.Get("_id").Int()
		result = append(result, int32(id))
	}

	return result, nil
}

func pprintJson(j string) {
	fmt.Println(string(pretty.Pretty([]byte(j))))
}
