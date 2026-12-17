package api

import (
	"context"
	"fmt"
	"testing"
	"time"

	"api.audius.co/api/dbv1"
	"api.audius.co/database"
	"api.audius.co/trashid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Hidden (unlisted) tracks are meant to be reachable only by their link.
// These tests cover the places that used to hand out hidden tracks without it.

func hiddenTrackFixtures() database.FixtureMap {
	return database.FixtureMap{
		"users": []map[string]any{
			{"user_id": 1, "handle": "artist", "wallet": "0x7d273271690538cf855e5b3002a0dd8c154bb060"},
			{"user_id": 2, "handle": "curator", "wallet": "0xc3d1d41e6872ffbd15c473d14fc3a9250be5b5e0"},
			{"user_id": 3, "handle": "listener", "wallet": "0x4954d18926ba0ed9378938444731be4e622537b2"},
		},
		"tracks": []map[string]any{
			{"track_id": 10, "owner_id": 1, "title": "public", "created_at": time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)},
			{"track_id": 11, "owner_id": 1, "title": "hidden", "is_unlisted": true, "created_at": time.Date(2025, 1, 1, 0, 1, 0, 0, time.UTC)},
			{"track_id": 12, "owner_id": 1, "title": "public later", "created_at": time.Date(2025, 1, 1, 0, 2, 0, 0, time.UTC)},
			{"track_id": 20, "owner_id": 2, "title": "curator hidden", "is_unlisted": true, "created_at": time.Date(2025, 1, 1, 0, 3, 0, 0, time.UTC)},
		},
		"playlists": []map[string]any{
			{
				"playlist_id":       1,
				"playlist_owner_id": 2,
				"playlist_name":     "curator mix",
				"playlist_contents": map[string]any{
					"track_ids": []map[string]any{
						{"track": 10, "time": 1, "metadata_time": 1},
						{"track": 11, "time": 2, "metadata_time": 2},
						{"track": 20, "time": 3, "metadata_time": 3},
					},
				},
			},
		},
	}
}

func TestSubsequentSkipsHiddenTracks(t *testing.T) {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], hiddenTrackFixtures())

	status, body := testGet(t, app, fmt.Sprintf("/v1/tracks/%s/subsequent?limit=10", trashid.MustEncodeHashID(10)))
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{
		"data.#": 1,
		"data.0": trashid.MustEncodeHashID(12),
	})
}

func TestPlaylistDropsSomeoneElsesHiddenTrack(t *testing.T) {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], hiddenTrackFixtures())
	playlistId := trashid.MustEncodeHashID(1)

	// Anyone: the curator's own hidden track stays, the artist's hidden track goes.
	status, body := testGet(t, app, "/v1/playlists/"+playlistId+"/tracks")
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{
		"data.#":    2,
		"data.0.id": trashid.MustEncodeHashID(10),
		"data.1.id": trashid.MustEncodeHashID(20),
	})

	status, body = testGet(t, app, "/v1/full/playlists/"+playlistId)
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{
		"data.0.tracks.#":            2,
		"data.0.playlist_contents.#": 2,
	})
	assert.NotContains(t, string(body), trashid.MustEncodeHashID(11))

	// The artist still sees their own hidden track in the playlist.
	status, body = testGetWithWallet(t, app,
		"/v1/playlists/"+playlistId+"/tracks?user_id="+trashid.MustEncodeHashID(1),
		"0x7d273271690538cf855e5b3002a0dd8c154bb060")
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{"data.#": 3})
}

func TestHiddenTrackOldSlugStopsResolving(t *testing.T) {
	app := testAppWithFixtures(t)
	ctx := context.Background()

	// Track 500 was renamed: its old slug is no longer current.
	_, err := app.writePool.Exec(ctx, `
		INSERT INTO track_routes (slug, title_slug, collision_id, owner_id, track_id, is_current, blockhash, blocknumber, txhash)
		VALUES ('old-name', 'old-name', 0, 6, 500, false, '', 1, '')`)
	require.NoError(t, err)

	var resp struct{ Data []dbv1.Track }

	// While public, the old link still redirects to the track.
	status, _ := testGet(t, app, "/v1/full/tracks?permalink=/TracksByPermalink/old-name", &resp)
	require.Equal(t, 200, status)
	require.Len(t, resp.Data, 1)

	_, err = app.writePool.Exec(ctx, `UPDATE tracks SET is_unlisted = true WHERE track_id = 500 AND is_current = true`)
	require.NoError(t, err)

	// Once hidden, only the current link works.
	resp.Data = nil
	status, _ = testGet(t, app, "/v1/full/tracks?permalink=/TracksByPermalink/old-name", &resp)
	assert.Equal(t, 200, status)
	assert.Len(t, resp.Data, 0, "a hidden track's old link must stop resolving")

	resp.Data = nil
	status, _ = testGet(t, app, "/v1/full/tracks?permalink=/TracksByPermalink/track-by-permalink", &resp)
	assert.Equal(t, 200, status)
	assert.Len(t, resp.Data, 1, "a hidden track's current link still works")
}

func TestFavoritesHideSomeoneElsesHiddenTrack(t *testing.T) {
	app := emptyTestApp(t)
	fixtures := hiddenTrackFixtures()
	fixtures["saves"] = []map[string]any{
		{"user_id": 3, "save_item_id": 10, "save_type": "track"},
		{"user_id": 3, "save_item_id": 11, "save_type": "track"},
	}
	database.Seed(app.pool.Replicas[0], fixtures)
	path := "/v1/users/" + trashid.MustEncodeHashID(3) + "/favorites"

	status, body := testGet(t, app, path)
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{"data.#": 1})

	// The listener still sees everything they favorited.
	status, body = testGetWithWallet(t, app, path+"?user_id="+trashid.MustEncodeHashID(3),
		"0x4954d18926ba0ed9378938444731be4e622537b2")
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{"data.#": 2})
}

func TestCommentByIdOnHiddenTrack(t *testing.T) {
	app := emptyTestApp(t)
	fixtures := hiddenTrackFixtures()
	fixtures["comments"] = []map[string]any{
		{"comment_id": 1, "user_id": 3, "entity_id": 11, "entity_type": "Track", "text": "nice"},
	}
	database.Seed(app.pool.Replicas[0], fixtures)
	path := "/v1/comments/" + trashid.MustEncodeHashID(1)

	// A stranger can't find the hidden track by walking comment ids.
	status, body := testGet(t, app, path)
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{"data.#": 0})

	// The track's owner and the commenter still can.
	for _, viewer := range []struct {
		id     int
		wallet string
	}{
		{1, "0x7d273271690538cf855e5b3002a0dd8c154bb060"},
		{3, "0x4954d18926ba0ed9378938444731be4e622537b2"},
	} {
		status, body = testGetWithWallet(t, app, path+"?user_id="+trashid.MustEncodeHashID(viewer.id), viewer.wallet)
		require.Equal(t, 200, status, string(body))
		jsonAssert(t, body, map[string]any{"data.#": 1})
	}
}
