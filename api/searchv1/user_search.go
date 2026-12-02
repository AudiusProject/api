package searchv1

import (
	"github.com/aquasecurity/esquery"
)

type UserSearchQuery struct {
	Query       string `json:"query"`
	IsVerified  bool   `json:"is_verified"`
	IsTagSearch bool
	Genres      []string
	MyID        int32 `json:"my_id"`
	SortMethod  string
}

func (q *UserSearchQuery) Map() map[string]any {
	builder := esquery.Bool()

	if q.IsTagSearch {
		builder.Must(esquery.MultiMatch().Query(q.Query).Fields("tracks.tags").Type(esquery.MatchTypeBoolPrefix))
	} else if hasQuery(q.Query) {
		builder.Must(q.textQuery())
	} else {
		builder.Must(esquery.MatchAll())
	}

	if len(q.Genres) > 0 {
		builder.Must(esquery.Range("track_count").Gt(0))
		builder.Filter(esquery.Terms("tracks.genre.keyword", toAnySlice(q.Genres)...))
		// by using a match query... the TF/IDF will apply to tracks.  Which will rank profiles higher if they have a larger proportion of genre
		for _, value := range q.Genres {
			builder.Should(esquery.Match("tracks.genre", value)).Boost(10)
		}
	}

	if q.IsVerified {
		builder.Filter(esquery.Term("is_verified", true))
	}

	return builder.Map()
}

func (q *UserSearchQuery) textQuery() esquery.Mappable {
	query, noSpaces := normalizeQuery(cleanQuery(q.Query))
	squashed := squash(query)

	tiers := []dsl{
		// the whole name or handle, as typed
		tier(100, anyOf(
			ciTerm("handle.keyword", query),
			ciTerm("name.keyword", query),
		)),
		// and ignoring spaces and punctuation: 'stereo steve' finds 'StereoSteve'
		tier(90, anyOf(
			ciTerm("handle.keyword", noSpaces),
			ciTerm("name.keyword", noSpaces),
			term("handle.squashed", squashed),
			term("name.squashed", squashed),
		)),
		// name starts with the query as whole words: 'as' finds 'As Was' before 'Astro'
		tier(70, allOf(
			anyOf(ciPrefix("name.keyword", query), prefix("name.squashed", squashed)),
			matchPhrase("name", query),
		)),
		// name or handle starts with the query
		tier(40, anyOf(
			ciPrefix("handle.keyword", noSpaces),
			ciPrefix("name.keyword", query),
			ciPrefix("name.keyword", noSpaces),
			prefix("handle.squashed", squashed),
			prefix("name.squashed", squashed),
		)),
		tier(30, matchPhrase("name", query)),
		tier(20, dsl{"match_phrase_prefix": dsl{"name": dsl{"query": query, "max_expansions": 200}}}),
		tier(12, allWordsPrefix(query, "name", "handle")),
		// a typo somewhere in the whole name or handle
		tier(10, anyOf(
			fuzzyTerm("handle.squashed", squashed),
			fuzzyTerm("name.squashed", squashed),
		)),
		// a typo in each word
		tier(5, anyOf(
			fuzzyWords(query, "name", "handle"),
			fuzzyWords(noSpaces, "name", "handle"),
		)),
	}
	if ngramsCoverQuery(query) {
		tiers = append(tiers, tier(7, ngrams(query, "100%")))
	}
	tiers = append(tiers, tier(1, ngrams(query, "80%")))
	return bestTier(tiers...)
}

func (q *UserSearchQuery) DSL() string {
	inner := q.Map()
	if q.SortMethod == "recent" {
		return sortWithField(inner, "created_at", "desc", recentMinScore(q.Query))
	}

	popularity := popularityFunction("follower_count")
	if q.SortMethod == "popular" {
		popularity = countFunction("follower_count")
	}
	functions := []dsl{
		popularity,
		weightFunction(1.5, dsl{"term": dsl{"is_verified": true}}),
	}
	if q.MyID > 0 {
		functions = append(functions, weightFunction(3, socialsLookup(q.MyID, "following_user_ids")))
	}
	return functionScoreDSL(inner, functions...)
}
