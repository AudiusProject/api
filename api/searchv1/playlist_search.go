package searchv1

import (
	"strings"

	"github.com/aquasecurity/esquery"
)

type PlaylistSearchQuery struct {
	Query        string
	Genres       []string
	Moods        []string
	IsTagSearch  bool
	IsAlbum      bool
	OnlyVerified bool
	MyID         int32
	SortMethod   string
}

func (q *PlaylistSearchQuery) Map() map[string]any {
	builder := esquery.Bool()

	if q.IsTagSearch {
		builder.Must(esquery.MultiMatch().Query(q.Query).Fields("tracks.tags").Type(esquery.MatchTypeBoolPrefix))
	} else if hasQuery(q.Query) {
		// a playlist's track tags cover a lot of ground, so they count for little
		builder.Must(titleTiers(q.Query, 2, "tracks.tags"))
	} else {
		builder.Must(esquery.MatchAll())
	}

	builder.Filter(esquery.Term("is_album", q.IsAlbum))

	if len(q.Genres) > 0 {
		builder.Filter(esquery.Terms("tracks.genre.keyword", toAnySlice(q.Genres)...))
		// by using a match query... the TF/IDF will apply to tracks.  Which will rank playlists higher if they have a larger proportion of genre
		for _, value := range q.Genres {
			builder.Should(esquery.Match("tracks.genre", value)).Boost(10)
		}
	}

	if len(q.Moods) > 0 {
		// Normalize to capitalized names since keyword filtering must be exact
		capitalizedMoods := make([]string, len(q.Moods))
		for i, value := range q.Moods {
			capitalizedMoods[i] = strings.ToUpper(string(value[0])) + strings.ToLower(value[1:])
		}
		builder.Filter(esquery.Terms("tracks.mood.keyword", toAnySlice(capitalizedMoods)...))
		// by using a match query... the TF/IDF will apply to tracks.  Which will rank playlists higher if they have a larger proportion of mood
		for _, value := range capitalizedMoods {
			builder.Should(esquery.Match("tracks.mood", value)).Boost(10)
		}
	}

	if q.OnlyVerified {
		builder.Filter(esquery.Term("tracks.user.is_verified", true))
	}

	return builder.Map()
}

func (q *PlaylistSearchQuery) DSL() string {
	inner := q.Map()
	if q.SortMethod == "recent" {
		return sortWithField(inner, "created_at", "desc", recentMinScore(q.Query))
	}

	popularity := popularityFunction("repost_count")
	if q.SortMethod == "popular" {
		popularity = countFunction("repost_count")
	}
	functions := []dsl{
		popularity,
		weightFunction(1.5, dsl{"term": dsl{"user.is_verified": true}}),
	}
	// personalize results
	if q.MyID > 0 {
		functions = append(functions, weightFunction(3, anyOf(
			socialsLookup(q.MyID, "reposted_playlist_ids"),
			socialsLookup(q.MyID, "saved_playlist_ids"),
		)))
	}
	return functionScoreDSL(inner, functions...)
}
