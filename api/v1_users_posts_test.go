package api

import (
	"testing"

	"api.audius.co/database"
	"api.audius.co/trashid"
	"github.com/stretchr/testify/require"
)

func testUserPostsURL(artistUserID int, viewerUserID int) string {
	path := "/v1/users/" + trashid.MustEncodeHashID(artistUserID) + "/posts"
	if viewerUserID > 0 {
		path += "?user_id=" + trashid.MustEncodeHashID(viewerUserID)
	}
	return path
}

func TestUserPosts_ArtistWithoutCoin(t *testing.T) {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"users": testFanClubFeedBaseUsers(),
		"comments": []map[string]any{
			{
				"comment_id":      1001,
				"user_id":         1,
				"entity_id":       1,
				"entity_type":     "FanClub",
				"text":            "older public post",
				"is_members_only": false,
				"is_delete":       false,
				"created_at":      "2020-06-01 00:00:00",
			},
			{
				"comment_id":      1002,
				"user_id":         1,
				"entity_id":       1,
				"entity_type":     "FanClub",
				"text":            "newer public post",
				"is_members_only": false,
				"is_delete":       false,
				"created_at":      "2020-06-03 00:00:00",
			},
			{
				"comment_id":      1003,
				"user_id":         2,
				"entity_id":       1,
				"entity_type":     "FanClub",
				"text":            "posted by a fan",
				"is_members_only": false,
				"is_delete":       false,
				"created_at":      "2020-06-04 00:00:00",
			},
			{
				"comment_id":      1004,
				"user_id":         1,
				"entity_id":       1,
				"entity_type":     "FanClub",
				"text":            "deleted post",
				"is_members_only": false,
				"is_delete":       true,
				"created_at":      "2020-06-05 00:00:00",
			},
			{
				"comment_id":      1005,
				"user_id":         1,
				"entity_id":       2,
				"entity_type":     "FanClub",
				"text":            "on someone else's page",
				"created_at":      "2020-06-06 00:00:00",
				"is_members_only": false,
				"is_delete":       false,
			},
		},
	})

	status, body := testGet(t, app, testUserPostsURL(1, 0))
	require.Equal(t, 200, status, string(body))

	jsonAssert(t, body, map[string]any{
		"data.#":                 2,
		"data.0.item_type":       "text_post",
		"data.0.comment.id":      trashid.MustEncodeHashID(1002),
		"data.0.comment.message": "newer public post",
		"data.1.comment.id":      trashid.MustEncodeHashID(1001),
		"related.users.#":        1,
	})
}

func TestUserPosts_ExcludesCoinGatedTracks(t *testing.T) {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"users": testFanClubFeedBaseUsers(),
		"artist_coins": {
			{
				"user_id":  1,
				"mint":     testFanClubFeedMint,
				"decimals": 6,
				"ticker":   "FCT",
			},
		},
		"tracks": {
			{
				"track_id":        1101,
				"owner_id":        1,
				"title":           "Coin gated",
				"is_stream_gated": true,
				"stream_conditions": map[string]any{
					"token_gate": map[string]any{
						"token_mint":   testFanClubFeedMint,
						"token_amount": 1,
					},
				},
			},
		},
		"comments": []map[string]any{
			{
				"comment_id":      1102,
				"user_id":         1,
				"entity_id":       1,
				"entity_type":     "FanClub",
				"text":            "a post",
				"is_members_only": false,
			},
		},
	})

	status, body := testGet(t, app, testUserPostsURL(1, 0))
	require.Equal(t, 200, status, string(body))

	jsonAssert(t, body, map[string]any{
		"data.#":           1,
		"data.0.item_type": "text_post",
	})
}

func TestUserPosts_MembersOnlyWithoutCoinShownOnlyToArtist(t *testing.T) {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"users": testFanClubFeedBaseUsers(),
		"comments": []map[string]any{
			{
				"comment_id":      1201,
				"user_id":         1,
				"entity_id":       1,
				"entity_type":     "FanClub",
				"text":            "secret",
				"is_members_only": true,
			},
		},
	})

	status, body := testGetWithWallet(t, app, testUserPostsURL(1, 2), "0xc3d1d41e6872ffbd15c473d14fc3a9250be5b5e0")
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{
		"data.#":                         1,
		"data.0.comment.message":         nil,
		"data.0.comment.is_members_only": true,
	})

	status, body = testGetWithWallet(t, app, testUserPostsURL(1, 1), "0x7d273271690538cf855e5b3002a0dd8c154bb060")
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{
		"data.0.comment.message": "secret",
	})
}

func TestUserPosts_MembersOnlyRevealedToCoinHolder(t *testing.T) {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"users": append(testFanClubFeedBaseUsers(), map[string]any{
			"user_id":   3,
			"handle":    "nonholder",
			"handle_lc": "nonholder",
			"name":      "Non Holder",
			"wallet":    "0x4954d18926ba0ed9378938444731be4e622537b2",
		}),
		"artist_coins": {
			{
				"user_id":  1,
				"mint":     testFanClubFeedMint,
				"decimals": 6,
				"ticker":   "FCT",
			},
		},
		"sol_user_balances": {
			{
				"user_id": 2,
				"mint":    testFanClubFeedMint,
				"balance": int64(1_000_000),
			},
		},
		"comments": []map[string]any{
			{
				"comment_id":      1301,
				"user_id":         1,
				"entity_id":       1,
				"entity_type":     "FanClub",
				"text":            "for holders",
				"is_members_only": true,
			},
		},
	})

	status, body := testGetWithWallet(t, app, testUserPostsURL(1, 2), "0xc3d1d41e6872ffbd15c473d14fc3a9250be5b5e0")
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{
		"data.0.comment.message": "for holders",
	})

	status, body = testGetWithWallet(t, app, testUserPostsURL(1, 3), "0x4954d18926ba0ed9378938444731be4e622537b2")
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{
		"data.0.comment.message": nil,
	})
}
