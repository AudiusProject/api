package api

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"net/http/httptest"

	"api.audius.co/api/dbv1"
	"api.audius.co/api/testdata"
	"api.audius.co/database"
	"api.audius.co/trashid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Wallets with signature fixtures (testdata/signatures.go).
const (
	aiArtistWallet   = "0x7d273271690538cf855e5b3002a0dd8c154bb060" // user 1
	aiFan3Wallet     = "0xc3d1d41e6872ffbd15c473d14fc3a9250be5b5e0" // user 3
	aiFan4Wallet     = "0x4954d18926ba0ed9378938444731be4e622537b2" // user 4
	aiReviewerWallet = "0x855d28d495ec1b06364bb7a521212753e2190b95" // user 11
)

func aiTestApp(t *testing.T) *ApiServer {
	app := emptyTestApp(t)
	if app.writePool == nil {
		t.Skip("no write pool")
	}
	ctx := context.Background()
	_, err := app.pool.Exec(ctx, `
		INSERT INTO public.blocks (blockhash, parenthash, number)
		VALUES ('block1', 'block0', 101) ON CONFLICT DO NOTHING;`)
	require.NoError(t, err)

	yearAgo := time.Now().AddDate(-1, 0, 0)
	database.SeedTable(app.pool.Replicas[0], "users", []map[string]any{
		{"user_id": 1, "handle": "aiartist", "wallet": aiArtistWallet, "created_at": yearAgo},
		{"user_id": 3, "handle": "fan3", "wallet": aiFan3Wallet, "created_at": yearAgo},
		{"user_id": 4, "handle": "fan4", "wallet": aiFan4Wallet, "created_at": yearAgo},
		{"user_id": 11, "handle": "reviewer", "wallet": aiReviewerWallet, "created_at": yearAgo},
		{"user_id": 20, "handle": "newfan1", "created_at": time.Now()},
		{"user_id": 21, "handle": "newfan2", "created_at": time.Now()},
		{"user_id": 22, "handle": "oldfan", "created_at": yearAgo},
		{"user_id": 23, "handle": "flaggedfan", "created_at": yearAgo},
	})
	_, err = app.pool.Exec(ctx, `UPDATE aggregate_user SET score = -10 WHERE user_id = 23`)
	require.NoError(t, err)
	database.SeedTable(app.pool.Replicas[0], "tracks", []map[string]any{
		{"track_id": 700, "owner_id": 1, "title": "Maybe AI"},
		{"track_id": 701, "owner_id": 1, "title": "Marked AI", "is_ai_generated": true},
	})
	app.config.AiReviewerUserIDs = []int32{11}
	return app
}

func aiUserQuery(userId int) string {
	return "?user_id=" + trashid.MustEncodeHashID(userId)
}

func aiGetTrack(t *testing.T, app *ApiServer, trackId, userId int) dbv1.Track {
	t.Helper()
	var resp struct{ Data dbv1.Track }
	wallets := map[int]string{1: aiArtistWallet, 3: aiFan3Wallet, 4: aiFan4Wallet, 11: aiReviewerWallet}
	status, body := testGetWithWallet(t, app, fmt.Sprintf("/v1/full/tracks/%s%s", trashid.MustEncodeHashID(trackId), aiUserQuery(userId)), wallets[userId], &resp)
	require.Equal(t, 200, status, string(body))
	return resp.Data
}

func aiReviewStatus(t *testing.T, app *ApiServer, trackId int) string {
	t.Helper()
	var status string
	err := app.pool.QueryRow(context.Background(), `SELECT status FROM track_ai_reviews WHERE track_id = $1`, trackId).Scan(&status)
	if err != nil {
		return ""
	}
	return status
}

func TestTrackAiFlagsAndReview(t *testing.T) {
	app := aiTestApp(t)
	ctx := context.Background()
	track := trashid.MustEncodeHashID(700)
	flagPath := "/v1/tracks/" + track + "/ai-flag"

	// The artist's own mark shows as a label with no review.
	marked := aiGetTrack(t, app, 701, 3)
	assert.True(t, marked.IsAiGenerated)
	assert.True(t, marked.IsAiLabeled)

	// The artist can't flag their own track.
	status, _ := testPostWithWallet(t, app, flagPath+aiUserQuery(1), aiArtistWallet, nil, nil)
	assert.Equal(t, 400, status)

	// Signing as one user can't flag as another.
	status, _ = testPostWithWallet(t, app, flagPath+aiUserQuery(4), aiFan3Wallet, nil, nil)
	assert.Equal(t, 403, status)

	status, body := testPostWithWallet(t, app, flagPath+aiUserQuery(3), aiFan3Wallet, nil, nil)
	require.Equal(t, 200, status, string(body))
	// Flagging twice is a no-op.
	status, _ = testPostWithWallet(t, app, flagPath+aiUserQuery(3), aiFan3Wallet, nil, nil)
	require.Equal(t, 200, status)
	assert.True(t, aiGetTrack(t, app, 700, 3).HasCurrentUserFlaggedAi)
	assert.False(t, aiGetTrack(t, app, 700, 4).HasCurrentUserFlaggedAi)

	// New and low-score accounts' flags are kept but don't count.
	_, err := app.writePool.Exec(ctx, `INSERT INTO track_ai_flags (track_id, user_id) VALUES (700, 20), (700, 21), (700, 23)`)
	require.NoError(t, err)
	status, _ = testPostWithWallet(t, app, flagPath+aiUserQuery(4), aiFan4Wallet, nil, nil)
	require.Equal(t, 200, status)
	assert.Equal(t, "", aiReviewStatus(t, app, 700), "two counted flags should not queue")

	// The third established account's flag puts it in the queue.
	_, err = app.writePool.Exec(ctx, `INSERT INTO track_ai_flags (track_id, user_id) VALUES (700, 22)`)
	require.NoError(t, err)
	status, _ = testPostWithWallet(t, app, flagPath+aiUserQuery(3), aiFan3Wallet, nil, nil)
	require.Equal(t, 200, status)
	assert.Equal(t, "pending", aiReviewStatus(t, app, 700))
	pending := aiGetTrack(t, app, 700, 3)
	assert.False(t, pending.IsAiLabeled, "pending tracks are not labeled yet")

	// Only reviewers see the queue.
	status, _ = testGetWithWallet(t, app, "/v1/ai-review/queue"+aiUserQuery(3), aiFan3Wallet)
	assert.Equal(t, 403, status)
	var queue struct {
		Data []struct {
			Track            dbv1.Track `json:"track"`
			Status           string     `json:"status"`
			FlagCount        int        `json:"flag_count"`
			CountedFlagCount int        `json:"counted_flag_count"`
			IsSecondLook     bool       `json:"is_second_look"`
		}
	}
	status, body = testGetWithWallet(t, app, "/v1/ai-review/queue"+aiUserQuery(11), aiReviewerWallet, &queue)
	require.Equal(t, 200, status, string(body))
	require.Len(t, queue.Data, 1)
	assert.Equal(t, track, queue.Data[0].Track.ID)
	assert.Equal(t, 6, queue.Data[0].FlagCount)
	assert.Equal(t, 3, queue.Data[0].CountedFlagCount)
	assert.False(t, queue.Data[0].IsSecondLook)

	reviewPath := "/v1/ai-review/" + track + aiUserQuery(11)
	confirm, _ := json.Marshal(map[string]string{"decision": "confirm"})
	dismiss, _ := json.Marshal(map[string]string{"decision": "dismiss"})

	// Non-reviewers can't decide.
	status, _ = testPostWithWallet(t, app, "/v1/ai-review/"+track+aiUserQuery(3), aiFan3Wallet, confirm, nil)
	assert.Equal(t, 403, status)

	status, body = testPostWithWallet(t, app, reviewPath, aiReviewerWallet, confirm, nil)
	require.Equal(t, 200, status, string(body))
	confirmed := aiGetTrack(t, app, 700, 3)
	assert.True(t, confirmed.IsAiLabeled)
	assert.False(t, confirmed.IsAiGenerated, "a confirmed flag is not the artist's own mark")

	// Only the artist can ask for a second look, once.
	appealPath := "/v1/tracks/" + track + "/ai-review/appeal"
	status, _ = testPostWithWallet(t, app, appealPath+aiUserQuery(3), aiFan3Wallet, nil, nil)
	assert.Equal(t, 403, status)
	status, body = testPostWithWallet(t, app, appealPath+aiUserQuery(1), aiArtistWallet, nil, nil)
	require.Equal(t, 200, status, string(body))
	status, _ = testPostWithWallet(t, app, appealPath+aiUserQuery(1), aiArtistWallet, nil, nil)
	assert.Equal(t, 400, status)

	status, _ = testGetWithWallet(t, app, "/v1/ai-review/queue"+aiUserQuery(11), aiReviewerWallet, &queue)
	require.Equal(t, 200, status)
	require.Len(t, queue.Data, 1)
	assert.True(t, queue.Data[0].IsSecondLook)
	assert.True(t, queue.Data[0].Track.IsAiLabeled, "the label stays until a reviewer overturns it")

	// Dismissing overturns the label and empties the queue.
	status, _ = testPostWithWallet(t, app, reviewPath, aiReviewerWallet, dismiss, nil)
	require.Equal(t, 200, status)
	assert.False(t, aiGetTrack(t, app, 700, 3).IsAiLabeled)
	status, _ = testGetWithWallet(t, app, "/v1/ai-review/queue"+aiUserQuery(11), aiReviewerWallet, &queue)
	require.Equal(t, 200, status)
	assert.Empty(t, queue.Data)

	// Old flags don't re-queue a dismissed track.
	status, _ = testPostWithWallet(t, app, flagPath+aiUserQuery(4), aiFan4Wallet, nil, nil)
	require.Equal(t, 200, status)
	assert.Equal(t, "dismissed", aiReviewStatus(t, app, 700))

	// Taking a flag back.
	req := httptestDelete(t, app, flagPath+aiUserQuery(3), aiFan3Wallet)
	assert.Equal(t, 200, req)
	assert.False(t, aiGetTrack(t, app, 700, 3).HasCurrentUserFlaggedAi)

	// Weekly numbers for the reviewer.
	var stats struct {
		Data []struct {
			Flags     int `json:"flags"`
			Queued    int `json:"queued"`
			Confirmed int `json:"confirmed"`
			Dismissed int `json:"dismissed"`
		}
	}
	status, body = testGetWithWallet(t, app, "/v1/ai-review/stats"+aiUserQuery(11), aiReviewerWallet, &stats)
	require.Equal(t, 200, status, string(body))
	require.Len(t, stats.Data, 12)
	assert.Equal(t, 5, stats.Data[0].Flags)
	assert.Equal(t, 1, stats.Data[0].Queued)
	assert.Equal(t, 0, stats.Data[0].Confirmed)
	assert.Equal(t, 1, stats.Data[0].Dismissed)
}

func httptestDelete(t *testing.T, app *ApiServer, path, wallet string) int {
	t.Helper()
	req := httptest.NewRequest("DELETE", path, nil)
	sigData := testdata.GetSignatureData(wallet)
	req.Header.Set("Encoded-Data-Message", sigData.Message)
	req.Header.Set("Encoded-Data-Signature", sigData.Signature)
	res, err := app.Test(req, -1)
	require.NoError(t, err)
	return res.StatusCode
}
