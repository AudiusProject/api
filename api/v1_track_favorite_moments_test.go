package api

import (
	"testing"
	"time"

	"api.audius.co/database"
	"api.audius.co/trashid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetTrackFavoriteMoments(t *testing.T) {
	app := emptyTestApp(t)
	const viewerWallet = "0x7d273271690538cf855e5b3002a0dd8c154bb060"
	established := time.Now().AddDate(0, 0, -90)
	save := func(userId int, second any) map[string]any {
		return map[string]any{"user_id": userId, "save_item_id": 1, "save_type": "track", "track_timestamp_s": second}
	}
	unsaved := save(9, 40)
	unsaved["is_delete"] = true
	playlistSave := save(3, 40)
	playlistSave["save_type"] = "playlist"
	otherTrack := save(3, 40)
	otherTrack["save_item_id"] = 2

	users := []map[string]any{
		{"user_id": 2, "handle": "viewer", "created_at": established, "wallet": viewerWallet},
		{"user_id": 10, "handle": "new_account", "created_at": time.Now().AddDate(0, 0, -5)},
		{"user_id": 11, "handle": "deactivated", "created_at": established, "is_deactivated": true},
		{"user_id": 12, "handle": "low_score", "created_at": established},
	}
	for id, handle := range map[int]string{
		1: "artist", 3: "stranger", 4: "friend", 5: "big_friend", 6: "stranger2",
		7: "no_position", 8: "past_the_end", 9: "unsaved",
	} {
		users = append(users, map[string]any{"user_id": id, "handle": handle, "created_at": established})
	}

	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"users": users,
		"tracks": []map[string]any{
			{"track_id": 1, "owner_id": 1, "title": "Moments", "duration": 200},
			{"track_id": 2, "owner_id": 1, "title": "Quiet", "duration": 200},
		},
		"follows": []map[string]any{
			{"follower_user_id": 2, "followee_user_id": 4},
			{"follower_user_id": 2, "followee_user_id": 5},
		},
		"saves": {
			save(3, 30), save(4, 33), save(5, 37), // one moment: 37 is within 8s of 30
			save(6, 38), // starts the next one
			save(7, nil), save(8, 200), unsaved, playlistSave, otherTrack,
			save(10, 60), save(11, 60), save(12, 60),
		},
	})
	_, err := app.writePool.Exec(t.Context(), `
		INSERT INTO aggregate_user (user_id, follower_count, score) VALUES (4, 10, 0), (5, 500, 0), (12, 0, -1)
		ON CONFLICT (user_id) DO UPDATE SET follower_count = EXCLUDED.follower_count, score = EXCLUDED.score
	`)
	require.NoError(t, err)

	path := "/v1/tracks/" + trashid.MustEncodeHashID(1) + "/favorites/moments"

	t.Run("groups nearby favorites and drops the ones that don't count", func(t *testing.T) {
		status, body := testGet(t, app, path)
		require.Equal(t, 200, status, string(body))
		jsonAssert(t, body, map[string]any{
			"data.#":                   2,
			"data.0.track_timestamp_s": 30,
			"data.0.count":             3,
			"data.0.followed_user_id":  nil,
			"data.1.track_timestamp_s": 38,
			"data.1.count":             1,
			"related.users.#":          0,
		})
	})

	t.Run("names the most-followed account the viewer follows", func(t *testing.T) {
		status, body := testGetWithWallet(t, app, path+"?user_id="+trashid.MustEncodeHashID(2), viewerWallet)
		require.Equal(t, 200, status, string(body))
		jsonAssert(t, body, map[string]any{
			"data.0.count":            3,
			"data.0.followed_user_id": trashid.MustEncodeHashID(5),
			"data.1.followed_user_id": nil,
			"related.users.#":         1,
			"related.users.0.handle":  "big_friend",
		})
	})

	t.Run("no moments is an empty list", func(t *testing.T) {
		status, body := testGet(t, app, "/v1/tracks/"+trashid.MustEncodeHashID(999)+"/favorites/moments")
		require.Equal(t, 200, status, string(body))
		assert.JSONEq(t, `{"data":[],"related":{"users":[]}}`, string(body))
	})

	t.Run("a hidden track needs its current link", func(t *testing.T) {
		_, err := app.writePool.Exec(t.Context(), `UPDATE tracks SET is_unlisted = true WHERE track_id = 1`)
		require.NoError(t, err)
		_, err = app.writePool.Exec(t.Context(), `INSERT INTO track_share_keys (track_id, share_key) VALUES (1, 'current')`)
		require.NoError(t, err)

		status, _ := testGet(t, app, path)
		assert.Equal(t, 404, status)
		status, _ = testGet(t, app, path+"?share_key=current")
		assert.Equal(t, 200, status)
	})
}

func TestTrackFavoriteMetadata(t *testing.T) {
	for body, want := range map[string]string{
		``:                           ``,
		`{}`:                         ``,
		`not json`:                   ``,
		`{"is_save_of_repost":true}`: `{"is_save_of_repost":true}`,
		`{"track_timestamp_s":0}`:    `{"track_timestamp_s":0}`,
		`{"is_save_of_repost":false,"track_timestamp_s":83,"other":1}`: `{"is_save_of_repost":false,"track_timestamp_s":83}`,
	} {
		assert.Equal(t, want, trackFavoriteMetadata([]byte(body)), body)
	}
}
