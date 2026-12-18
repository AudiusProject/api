package api

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"api.audius.co/api/comms"
	"api.audius.co/api/testdata"
	"api.audius.co/database"
	"api.audius.co/trashid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	playbackWallet1 = "0x7d273271690538cf855e5b3002a0dd8c154bb060"
	playbackWallet2 = "0xc3d1d41e6872ffbd15c473d14fc3a9250be5b5e0"
)

func playbackStateApp(t *testing.T) *ApiServer {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"users": []map[string]any{
			{"user_id": 1, "handle": "one", "wallet": playbackWallet1},
			{"user_id": 2, "handle": "two", "wallet": playbackWallet2},
		},
	})
	return app
}

func playbackStatePath(userID int) string {
	return "/v1/users/" + trashid.MustEncodeHashID(userID) + "/playback-state"
}

func testPutWithWallet(t *testing.T, app *ApiServer, path string, wallet string, body string) (int, []byte) {
	req := httptest.NewRequest("PUT", path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if wallet != "" {
		sig := testdata.GetSignatureData(wallet)
		req.Header.Set("Encoded-Data-Message", sig.Message)
		req.Header.Set("Encoded-Data-Signature", sig.Signature)
	}
	res, err := app.Test(req, -1)
	require.NoError(t, err)
	resBody, _ := io.ReadAll(res.Body)
	return res.StatusCode, resBody
}

func TestPlaybackStateEmpty(t *testing.T) {
	app := playbackStateApp(t)

	status, body := testGetWithWallet(t, app, playbackStatePath(1), playbackWallet1)
	assert.Equal(t, 200, status)
	jsonAssert(t, body, map[string]any{"data": nil})
}

func TestPlaybackStateRoundTrip(t *testing.T) {
	app := playbackStateApp(t)
	path := playbackStatePath(1)

	status, body := testPutWithWallet(t, app, path, playbackWallet1, `{
		"device_id": "desktop-abc",
		"device_name": "Chrome on macOS",
		"device_type": "web",
		"state": {"track_id": "7eP5n", "position_ms": 42000, "is_playing": true, "queue": [{"track_id": "7eP5n"}, {"track_id": "ML51L"}], "queue_index": 0}
	}`)
	require.Equal(t, 200, status, string(body))
	jsonAssert(t, body, map[string]any{
		"data.version":   1,
		"data.device_id": "desktop-abc",
	})

	status, body = testGetWithWallet(t, app, path, playbackWallet1)
	assert.Equal(t, 200, status)
	jsonAssert(t, body, map[string]any{
		"data.version":                1,
		"data.device_id":              "desktop-abc",
		"data.device_name":            "Chrome on macOS",
		"data.device_type":            "web",
		"data.state.track_id":         "7eP5n",
		"data.state.position_ms":      42000,
		"data.state.is_playing":       true,
		"data.state.queue.#":          2,
		"data.state.queue.1.track_id": "ML51L",
	})

	// A second device takes over: last write wins, version bumps, and the
	// optional device fields it omitted are cleared rather than inherited.
	status, body = testPutWithWallet(t, app, path, playbackWallet1, `{
		"device_id": "phone-xyz",
		"state": {"track_id": "ML51L", "position_ms": 1000, "is_playing": false}
	}`)
	require.Equal(t, 200, status, string(body))

	status, body = testGetWithWallet(t, app, path, playbackWallet1)
	assert.Equal(t, 200, status)
	jsonAssert(t, body, map[string]any{
		"data.version":          2,
		"data.device_id":        "phone-xyz",
		"data.device_name":      nil,
		"data.device_type":      nil,
		"data.state.track_id":   "ML51L",
		"data.state.queue":      nil,
		"data.state.is_playing": false,
	})
}

func TestPlaybackStateIsPrivate(t *testing.T) {
	app := playbackStateApp(t)
	path := playbackStatePath(1)

	status, _ := testPutWithWallet(t, app, path, playbackWallet1, `{"device_id": "d", "state": {"track_id": "7eP5n"}}`)
	require.Equal(t, 200, status)

	// Anonymous
	status, _ = testGet(t, app, path)
	assert.Equal(t, 401, status)
	status, _ = testPutWithWallet(t, app, path, "", `{"device_id": "d", "state": {}}`)
	assert.Equal(t, 401, status)

	// Another signed-in user
	status, _ = testGetWithWallet(t, app, path, playbackWallet2)
	assert.Equal(t, 403, status)
	status, _ = testPutWithWallet(t, app, path, playbackWallet2, `{"device_id": "evil", "state": {"track_id": "x"}}`)
	assert.Equal(t, 403, status)

	// "me" resolves to no user id and must not authorize
	status, _ = testGetWithWallet(t, app, "/v1/users/me/playback-state", playbackWallet1)
	assert.Equal(t, 403, status)

	// Untouched by the rejected write
	status, body := testGetWithWallet(t, app, path, playbackWallet1)
	assert.Equal(t, 200, status)
	jsonAssert(t, body, map[string]any{"data.version": 1, "data.device_id": "d"})

	// Users are isolated from each other
	status, body = testGetWithWallet(t, app, playbackStatePath(2), playbackWallet2)
	assert.Equal(t, 200, status)
	jsonAssert(t, body, map[string]any{"data": nil})
}

func TestPlaybackStateValidation(t *testing.T) {
	app := playbackStateApp(t)
	path := playbackStatePath(1)

	cases := map[string]struct {
		body   string
		status int
	}{
		"missing device_id":    {`{"state": {}}`, 400},
		"blank device_id":      {`{"device_id": "  ", "state": {}}`, 400},
		"long device_id":       {`{"device_id": "` + strings.Repeat("a", 200) + `", "state": {}}`, 400},
		"bad device_type":      {`{"device_id": "d", "device_type": "toaster", "state": {}}`, 400},
		"missing state":        {`{"device_id": "d"}`, 400},
		"null state":           {`{"device_id": "d", "state": null}`, 400},
		"array state":          {`{"device_id": "d", "state": []}`, 400},
		"string state":         {`{"device_id": "d", "state": "hi"}`, 400},
		"malformed json":       {`{"device_id": "d", "state": {`, 400},
		"oversized state":      {`{"device_id": "d", "state": {"pad": "` + strings.Repeat("a", maxPlaybackStateBytes) + `"}}`, 413},
		"empty object is fine": {`{"device_id": "d", "state": {}}`, 200},
	}
	for name, tc := range cases {
		status, body := testPutWithWallet(t, app, path, playbackWallet1, tc.body)
		assert.Equal(t, tc.status, status, "%s: %s", name, string(body))
	}
}

func TestPlaybackStatePutNotifiesOtherDevices(t *testing.T) {
	app := playbackStateApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := app.writePool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, "LISTEN "+comms.UserPlaybackStateChangedChannel)
	require.NoError(t, err)

	status, body := testPutWithWallet(t, app, playbackStatePath(1), playbackWallet1, `{
		"device_id": "phone-1",
		"device_type": "ios",
		"state": {"is_playing": true}
	}`)
	require.Equal(t, 200, status, string(body))

	notification, err := conn.Conn().WaitForNotification(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"user_id":1}`, notification.Payload)

	state, err := comms.GetPlaybackState(ctx, app.writePool, 1)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, "phone-1", state.DeviceID)
	assert.Equal(t, int64(1), state.Version)
}
