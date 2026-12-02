package comms

import (
	"context"
	"encoding/json"
	"testing"

	"api.audius.co/database"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestHandleUserPlaybackStateChangedPushesSnapshot(t *testing.T) {
	pool := database.CreateTestDatabase(t, "test_comms")
	defer pool.Close()
	ctx := context.Background()

	_, err := pool.Exec(ctx, `
INSERT INTO user_playback_state (user_id, device_id, device_name, device_type, state, version)
VALUES (7, 'phone-1', 'iPhone', 'ios', '{"is_playing": true}', 3)`)
	require.NoError(t, err)

	proc := &RPCProcessor{
		writePool:        pool,
		logger:           zap.NewNop(),
		websocketManager: NewCommsWebsocketManager(zap.NewNop()),
	}

	err = proc.handleUserPlaybackStateChanged(ctx, &pgconn.Notification{
		Channel: UserPlaybackStateChangedChannel,
		Payload: `{"user_id":7}`,
	}, nil)
	require.NoError(t, err)

	pushed := proc.websocketManager.recentMessages
	require.Len(t, pushed, 1)
	assert.Equal(t, int32(7), pushed[0].userId)

	var event struct {
		RPC struct {
			Method string        `json:"method"`
			Params PlaybackState `json:"params"`
		} `json:"rpc"`
	}
	require.NoError(t, json.Unmarshal(pushed[0].payload, &event))
	assert.Equal(t, MethodPlaybackState, event.RPC.Method)
	assert.Equal(t, "phone-1", event.RPC.Params.DeviceID)
	assert.Equal(t, int64(3), event.RPC.Params.Version)
	assert.JSONEq(t, `{"is_playing": true}`, string(event.RPC.Params.State))

	err = proc.handleUserPlaybackStateChanged(ctx, &pgconn.Notification{
		Channel: UserPlaybackStateChangedChannel,
		Payload: `{"user_id":8}`,
	}, nil)
	require.NoError(t, err)
	assert.Len(t, proc.websocketManager.recentMessages, 1)
}
