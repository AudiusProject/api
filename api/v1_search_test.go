package api

import (
	"encoding/json"
	"net/url"
	"testing"

	"api.audius.co/database"
	"api.audius.co/esindexer"
	"api.audius.co/trashid"
	"github.com/test-go/testify/require"
)

func TestSearch(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true

	fixtures := database.FixtureMap{
		"users": {
			{
				"user_id": 1001,
				"handle":  "StereoSteve",
				"name":    "StereoSteve",
			},
			{
				"user_id": 1002,
				"handle":  "StereoDave",
				"name":    "Stereo Dave",
			},
			{
				"user_id":     1003,
				"handle":      "monist",
				"name":        "Monist",
				"is_verified": true,
			},
			{
				"user_id": 1004,
				"handle":  "find_infix_works",
				"name":    "asdf",
			},
			{
				"user_id": 1005,
				"handle":  "zerofans",
				"name":    "zerofans",
			},
			{
				"user_id": 1006,
				"handle":  "zerofansclub",
				"name":    "zerofansclub",
			},
			{
				"user_id": 1007,
				"handle":  "aswascreates",
				"name":    "As Was",
			},
			{
				"user_id": 1008,
				"handle":  "Aswas",
				"name":    "Aswas",
			},
			{
				"user_id": 1009,
				"handle":  "KatoProducer",
				"name":    "Kato On The Track",
			},
			{
				"user_id": 1010,
				"handle":  "gunky",
				"name":    "Gunky's Uprising",
			},
			{
				"user_id": 1011,
				"handle":  "bey",
				"name":    "Beyoncé",
			},
		},
		"tracks": {
			{
				"track_id":    1001,
				"owner_id":    1001,
				"title":       "peanut butter jam time",
				"genre":       "Trap",
				"bpm":         88,
				"mood":        "Defiant",
				"musical_key": "A minor",
				"created_at":  parseTime(t, "2022-02-02"),
			},
			{
				"track_id":        1002,
				"owner_id":        1001,
				"title":           "mouse trap",
				"genre":           "Trap",
				"bpm":             99,
				"mood":            "Uplifting",
				"is_downloadable": true,
				"musical_key":     "B minor",
				"tags":            "Tag1,Tag2,Tag3",
				"created_at":      parseTime(t, "2022-03-03"),
			},
			{
				"track_id":          1003,
				"owner_id":          1001,
				"title":             "sunny side",
				"genre":             "Jazz",
				"mood":              "Uplifting",
				"stream_conditions": []byte(`{"usdc_purchase": {"price": 135, "splits": [{"user_id": 6, "percentage": 100.0}]}}`),
			},
			{
				"track_id": 1010,
				"owner_id": 1001,
				"title":    "Two Instruments",
				"genre":    "Drum & Bass",
				"mood":     "Brooding",
			},
			{
				"track_id":  1004,
				"owner_id":  1001,
				"title":     "hidden deleted",
				"is_delete": true,
			},
			{
				"track_id":    1005,
				"owner_id":    1001,
				"title":       "hidden private",
				"is_unlisted": true,
			},
			{
				"track_id":     1006,
				"owner_id":     1001,
				"title":        "hidden unavailable",
				"is_available": false,
			},
			{
				"track_id": 1007,
				"owner_id": 1003,
				"title":    "circular thoughts",
			},
			{
				"track_id": 1008,
				"owner_id": 1004,
				"title":    "RemixComp",
			},
			{
				"track_id": 1009,
				"owner_id": 1004,
				"title":    "RemixComp VocalStem",
				"stem_of":  []byte(`{"category": "LEAD_VOCALS", "parent_track_id": 1221925895}`),
			},
		},
		"stems": {
			{
				"parent_track_id": 1008,
				"child_track_id":  1009,
			},
		},
		"playlists": {
			{
				"playlist_id":       9001,
				"playlist_owner_id": 1001,
				"playlist_name":     "Old and Busted",
			},
			{
				"playlist_id":       9002,
				"playlist_owner_id": 1001,
				"playlist_name":     "My Old Album",
				"is_album":          true,
			},
			{
				"playlist_id":       9003,
				"playlist_owner_id": 1001,
				"playlist_name":     "Hot and New",
			},
			{
				"playlist_id":       9004,
				"playlist_owner_id": 1001,
				"playlist_name":     "Brooding Bangers",
			},
		},
		"playlist_tracks": {
			{
				"playlist_id": 9003,
				"track_id":    1007,
			},
			{
				"playlist_id": 9004,
				"track_id":    1010,
			},
		},
		"follows": {
			{"follower_user_id": 1001, "followee_user_id": 1002},
			{"follower_user_id": 1001, "followee_user_id": 1006},
		},
		"reposts": {
			{
				"repost_item_id": 1001,
				"user_id":        1001,
				"repost_type":    "track",
				"created_at":     parseTime(t, "2024-01-03"),
			},
			{
				"repost_item_id": 1001,
				"user_id":        1002,
				"repost_type":    "track",
				"created_at":     parseTime(t, "2024-01-03"),
			},
			{
				"repost_item_id": 1003,
				"user_id":        1003,
				"repost_type":    "track",
				"created_at":     parseTime(t, "2024-01-03"),
			},
		},
	}

	database.Seed(app.pool.Replicas[0], fixtures)

	// index data to ES
	esindexer.ReindexForTest(app.pool.Replicas[0], app.esClient)

	// users:
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=stereo")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.users.#":        2,
			"data.users.0.handle": "StereoDave",
			"data.users.1.handle": "StereoSteve",
		})
	}

	// users: prefix match
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=ster")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.users.#":        2,
			"data.users.0.handle": "StereoDave",
			"data.users.1.handle": "StereoSteve",
		})
	}

	{
		status, body := testGet(t, app, "/v1/users/search?query=stereo")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":        2,
			"data.0.handle": "StereoDave",
			"data.1.handle": "StereoSteve",
		})
	}

	// users: an exact handle match with no followers still ranks first
	{
		status, body := testGet(t, app, "/v1/users/search?query=zerofans")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":        2,
			"data.0.handle": "zerofans",
			"data.1.handle": "zerofansclub",
		})
	}

	// users: a name typed with its spaces beats the same letters without them
	{
		status, body := testGet(t, app, "/v1/users/search?query=as+was")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.0.handle": "aswascreates",
			"data.1.handle": "Aswas",
		})
	}

	// users: name and handle match in any letter case
	{
		status, body := testGet(t, app, "/v1/users/search?query=ASWASCREATES")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":        1,
			"data.0.handle": "aswascreates",
		})
	}

	// users: spaces in the query still find a handle without them
	{
		status, body := testGet(t, app, "/v1/users/search?query=stereo+steve")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.0.handle": "StereoSteve",
		})
	}

	// users: a typo in a one word query
	{
		status, body := testGet(t, app, "/v1/users/search?query=zerofanz")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.0.handle": "zerofans",
		})
	}

	// tracks: a typo in the title
	{
		status, body := testGet(t, app, "/v1/tracks/search?query=penut+butter")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":       1,
			"data.0.title": "peanut butter jam time",
		})
	}

	// tracks: 'title by artist'
	{
		status, body := testGet(t, app, "/v1/tracks/search?query=sunny+side+by+stereosteve")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.0.title": "sunny side",
		})
	}

	// tracks: a genre name finds tracks in that genre
	{
		status, body := testGet(t, app, "/v1/tracks/search?query=jazz")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":       1,
			"data.0.title": "sunny side",
		})
	}

	// users: a pasted profile link
	{
		status, body := testGet(t, app, "/v1/users/search?query="+url.QueryEscape("https://audius.co/aswascreates"))
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":        1,
			"data.0.handle": "aswascreates",
		})
	}

	// tracks: sorting by date keeps title matches and drops loose ones
	{
		status, body := testGet(t, app, "/v1/tracks/search?query=mouse+trap&sort_method=recent")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":       1,
			"data.0.title": "mouse trap",
		})
	}

	// tracks: artist name while still typing it
	{
		status, body := testGet(t, app, "/v1/tracks/search?query=moni")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":       1,
			"data.0.title": "circular thoughts",
		})
	}

	{
		status, body := testGet(t, app, "/v1/users/search?query=monoist")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":        1,
			"data.0.handle": "monist",
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?is_verified=true")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.users.#":        1,
			"data.users.0.handle": "monist",
		})
	}

	// users: infix match
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=infix")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.users.#":        1,
			"data.users.0.handle": "find_infix_works",
		})
	}

	// but if you pass a user_id and have reposted a track...
	// your history will rank it higher
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=stereosteve&user_id=1003")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.0.title":        "sunny side",
			"data.tracks.0.repost_count": 1,
		})
	}

	// tracks: filter by genre + mood + bpm
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?genre=Trap&sort_method=recent")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":       2,
			"data.tracks.0.title": "mouse trap",
			"data.tracks.1.title": "peanut butter jam time",
		})
	}

	// track with stems
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=RemixComp")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#": 1,
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=RemixComp&has_downloads=true")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#": 1,
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?has_downloads=true")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#": 2,
		})
	}

	// tracks: only verified
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?is_verified=true")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.0.title": "circular thoughts",
		})
	}

	// can search artist + track title
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=stereo+sun")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":       1,
			"data.tracks.0.title": "sunny side",
		})
	}

	// can search tags
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=Tag2")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":       1,
			"data.tracks.0.title": "mouse trap",
		})
	}

	// doesn't show deleted or unlisted tracks
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=hidden")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#": 0,
		})
	}

	// can search artist handle
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=stereosteve")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":             4,
			"data.tracks.0.user.handle": "StereoSteve",
		})
	}

	// can search artist name
	if false {
		status, body := testGet(t, app, "/v1/search/autocomplete?query=stereo+steve")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.users.0.handle": "StereoSteve",
			"data.tracks.#":       1,
			"data.tracks.0.title": "sunny side",
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?genre=Trap&bpm_min=90")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":       1,
			"data.tracks.0.title": "mouse trap",
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?genre=Trap&bpm_max=90")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":       1,
			"data.tracks.0.title": "peanut butter jam time",
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?genre=Trap&bpm=85-89")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":       1,
			"data.tracks.0.title": "peanut butter jam time",
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?genre=Trap&genre=Jazz")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#": 3,
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?genre=Trap&genre=Jazz&mood=Uplifting")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#": 2,
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?is_downloadable=true")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":       1,
			"data.tracks.0.title": "mouse trap",
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?key=A+minor")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":       1,
			"data.tracks.0.title": "peanut butter jam time",
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?key=A+minor&key=B+minor")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#": 2,
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?is_purchaseable=true")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":       1,
			"data.tracks.0.title": "sunny side",
		})
	}

	//
	// Playlists
	//

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?query=old")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.playlists.#":               1,
			"data.playlists.0.playlist_name": "Old and Busted",
			"data.albums.#":                  1,
			"data.albums.0.playlist_name":    "My Old Album",
		})
	}

	{
		status, body := testGet(t, app, "/v1/search/autocomplete?is_verified=true")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.playlists.0.playlist_name": "Hot and New",
		})
	}

	// tracks route wrapper
	{
		status, body := testGet(t, app, "/v1/tracks/search?query=mouse")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":       1,
			"data.0.title": "mouse trap",
		})
	}

	// playlists route wrapper
	{
		status, body := testGet(t, app, "/v1/playlists/search?query=brooding")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":               1,
			"data.0.playlist_name": "Brooding Bangers",
		})
	}

	{
		status, body := testGet(t, app, "/v1/playlists/search?query=old")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":               1,
			"data.0.playlist_name": "Old and Busted",
			"data.0.is_album":      false,
		})
	}

	{
		status, body := testGet(t, app, "/v1/playlists/search?query=old&type=album")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":               1,
			"data.0.playlist_name": "My Old Album",
			"data.0.is_album":      true,
		})
	}

	{
		status, _ := testGet(t, app, "/v1/playlists/search?type=invalid")
		require.Equal(t, 400, status)
	}

	// playlists top endpoint
	{
		status, body := testGet(t, app, "/v1/playlists/top?type=album")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":          1,
			"data.0.is_album": true,
			"data.0.id":       trashid.MustEncodeHashID(9002),
		})
	}

	{
		status, body := testGet(t, app, "/v1/playlists/top?type=playlist&mood=brooding")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.#":               1,
			"data.0.playlist_name": "Brooding Bangers",
			"data.0.is_album":      false,
		})
	}

	{
		status, _ := testGet(t, app, "/v1/playlists/top?type=invalid")
		require.Equal(t, 400, status)
	}

	//
	// tag search
	//

	// users:
	{
		status, body := testGet(t, app, "/v1/search/tags?query=Tag2")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.users.#":        1,
			"data.users.0.handle": "StereoSteve",
			"data.tracks.#":       1,
			"data.tracks.0.title": "mouse trap",
		})
	}

	// filter by two word genre
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?genre=Drum%20%26%20Bass&sort_method=recent")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":                  1,
			"data.tracks.0.title":            "Two Instruments",
			"data.playlists.#":               1,
			"data.playlists.0.playlist_name": "Brooding Bangers",
		})
	}

	// filter by lowercase mood
	{
		status, body := testGet(t, app, "/v1/search/autocomplete?mood=brooding&sort_method=recent")
		require.Equal(t, 200, status)
		jsonAssert(t, body, map[string]any{
			"data.tracks.#":                  1,
			"data.tracks.0.title":            "Two Instruments",
			"data.playlists.#":               1,
			"data.playlists.0.playlist_name": "Brooding Bangers",
		})
	}

	// names match without their spaces, apostrophes or accents
	matchesSquashed := func() {
		for query, handle := range map[string]string{
			"katoonthetrack": "KatoProducer",
			"gunkys upris":   "gunky",
			"beyonce":        "bey",
		} {
			status, body := testGet(t, app, "/v1/users/search?query="+url.QueryEscape(query))
			require.Equal(t, 200, status)
			jsonAssert(t, body, map[string]any{
				"data.#":        1,
				"data.0.handle": handle,
			})
		}
	}
	matchesSquashed()

	// The first reindex after the switch to aliases finds plain indices called
	// "users" etc. in the way and has to replace them.
	// This lives in TestSearch because tests run in parallel and share one Elasticsearch.
	for _, name := range []string{"users", "tracks", "playlists", "socials"} {
		// wildcard deletes are off by default, so look the indices up by name
		existing, err := app.esClient.Indices.Get([]string{name + "-*"})
		require.NoError(t, err)
		indices := map[string]any{}
		require.NoError(t, json.NewDecoder(existing.Body).Decode(&indices))
		for index := range indices {
			_, err := app.esClient.Indices.Delete([]string{index})
			require.NoError(t, err)
		}
		res, err := app.esClient.Indices.Create(name)
		require.NoError(t, err)
		require.False(t, res.IsError(), res.String())
	}

	esindexer.ReindexForTest(app.pool.Replicas[0], app.esClient)

	res, err := app.esClient.Indices.GetAlias(app.esClient.Indices.GetAlias.WithName("users"))
	require.NoError(t, err)
	require.Equal(t, 200, res.StatusCode)
	matchesSquashed()
}
