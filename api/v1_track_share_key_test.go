package api

import (
	"fmt"
	"net/http/httptest"
	"testing"

	"api.audius.co/database"
	"api.audius.co/trashid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	shareKeyArtistWallet   = "0x7d273271690538cf855e5b3002a0dd8c154bb060"
	shareKeyListenerWallet = "0x4954d18926ba0ed9378938444731be4e622537b2"
)

func resetShareKey(t *testing.T, app *ApiServer, trackId int, userId int, wallet string) (int, string) {
	path := fmt.Sprintf("/v1/tracks/%s/share-key?user_id=%s", trashid.MustEncodeHashID(trackId), trashid.MustEncodeHashID(userId))
	status, body := testPostWithWallet(t, app, path, wallet, nil, nil)
	return status, gjson.GetBytes(body, "data.share_key").String()
}

func TestResetHiddenTrackLink(t *testing.T) {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], hiddenTrackFixtures())
	hidden := trashid.MustEncodeHashID(11)
	trackPath := "/v1/full/tracks/" + hidden

	// Before a reset, the plain link works as it always has.
	status, body := testGet(t, app, trackPath)
	require.Equal(t, 200, status, string(body))
	require.Equal(t, "null", gjson.GetBytes(body, "data.share_key").Raw)

	// Only the artist can reset.
	status, _ = resetShareKey(t, app, 11, 3, shareKeyListenerWallet)
	require.Equal(t, 403, status)

	status, firstKey := resetShareKey(t, app, 11, 1, shareKeyArtistWallet)
	require.Equal(t, 200, status)
	require.Len(t, firstKey, 22)

	// The plain link, a wrong key and an unproven user_id no longer open it.
	for _, path := range []string{
		trackPath,
		trackPath + "?share_key=wrong",
		"/v1/tracks/" + hidden + "?user_id=" + trashid.MustEncodeHashID(1),
	} {
		status, body = testGet(t, app, path)
		require.Equal(t, 404, status, path+" "+string(body))
	}
	status, body = testGet(t, app, "/v1/tracks?id="+hidden)
	require.Equal(t, 200, status, string(body))
	require.Equal(t, "[]", gjson.GetBytes(body, "data").Raw)
	status, body = testGet(t, app, "/v1/tracks?id="+hidden+"&share_key="+firstKey)
	require.Equal(t, 200, status, string(body))
	require.Equal(t, int64(1), gjson.GetBytes(body, "data.#").Int())

	// The new link opens it and carries the key, so it can be shared on.
	status, body = testGet(t, app, trackPath+"?share_key="+firstKey)
	require.Equal(t, 200, status, string(body))
	require.Equal(t, firstKey, gjson.GetBytes(body, "data.share_key").String())

	// The artist sees the key; another signed-in listener without it doesn't see the track.
	status, body = testGetWithWallet(t, app, trackPath+"?user_id="+trashid.MustEncodeHashID(1), shareKeyArtistWallet)
	require.Equal(t, 200, status, string(body))
	require.Equal(t, firstKey, gjson.GetBytes(body, "data.share_key").String())
	status, _ = testGetWithWallet(t, app, trackPath+"?user_id="+trashid.MustEncodeHashID(3), shareKeyListenerWallet)
	require.Equal(t, 404, status)

	// Comments follow the same rule.
	status, _ = testGet(t, app, "/v1/tracks/"+hidden+"/comments")
	require.Equal(t, 404, status)
	status, _ = testGet(t, app, "/v1/tracks/"+hidden+"/comments?share_key="+firstKey)
	require.Equal(t, 200, status)

	// A second reset retires the first link.
	status, secondKey := resetShareKey(t, app, 11, 1, shareKeyArtistWallet)
	require.Equal(t, 200, status)
	require.NotEqual(t, firstKey, secondKey)
	status, _ = testGet(t, app, trackPath+"?share_key="+firstKey)
	require.Equal(t, 404, status)
	status, _ = testGet(t, app, trackPath+"?share_key="+secondKey)
	require.Equal(t, 200, status)

	// Listed tracks don't care about keys.
	status, _ = testGet(t, app, "/v1/full/tracks/"+trashid.MustEncodeHashID(10))
	require.Equal(t, 200, status)
}

func TestResolveKeepsShareKey(t *testing.T) {
	app := emptyTestApp(t)
	fixtures := hiddenTrackFixtures()
	fixtures["users"][0]["handle_lc"] = "artist"
	fixtures["track_routes"] = []map[string]any{
		{"track_id": 11, "owner_id": 1, "slug": "hidden", "title_slug": "hidden", "collision_id": 0, "is_current": true},
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	status, location := testGetRedirect(t, app, "/v1/resolve?url=https://audius.co/artist/hidden?share_key=abc")
	require.Equal(t, 302, status)
	require.Equal(t, "/v1/tracks/"+trashid.MustEncodeHashID(11)+"?share_key=abc", location)

	status, location = testGetRedirect(t, app, "/v1/resolve?url=https://audius.co/artist/hidden&share_key=xyz")
	require.Equal(t, 302, status)
	require.Equal(t, "/v1/tracks/"+trashid.MustEncodeHashID(11)+"?share_key=xyz", location)
}

func testGetRedirect(t *testing.T, app *ApiServer, path string) (int, string) {
	req := httptest.NewRequest("GET", path, nil)
	res, err := app.Test(req, -1)
	require.NoError(t, err)
	return res.StatusCode, res.Header.Get("Location")
}
