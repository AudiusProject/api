package comms

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// UserPlaybackStateChangedChannel is notified after every write to
// user_playback_state, so each API instance can push the new snapshot to the
// user's other connected devices.
const UserPlaybackStateChangedChannel = "user_playback_state_changed"

// MethodPlaybackState is the websocket event carrying a user's latest
// playback snapshot. Clients that don't know it ignore it.
const MethodPlaybackState = "playback.state"

// PlaybackState is one row of user_playback_state as clients see it, over
// GET /v1/users/:userId/playback-state and the websocket.
type PlaybackState struct {
	DeviceID   string          `db:"device_id" json:"device_id"`
	DeviceName *string         `db:"device_name" json:"device_name"`
	DeviceType *string         `db:"device_type" json:"device_type"`
	State      json.RawMessage `db:"state" json:"state"`
	Version    int64           `db:"version" json:"version"`
	UpdatedAt  time.Time       `db:"updated_at" json:"updated_at"`
}

type playbackStateRPC struct {
	Method string        `json:"method"`
	Params PlaybackState `json:"params"`
}

type userPlaybackStateChangedNotification struct {
	UserID int32 `json:"user_id"`
}

// GetPlaybackState returns the user's latest snapshot, or nil if none.
func GetPlaybackState(ctx context.Context, pool *pgxpool.Pool, userId int32) (*PlaybackState, error) {
	rows, err := pool.Query(ctx, `
SELECT device_id, device_name, device_type, state, version, updated_at
FROM user_playback_state
WHERE user_id = $1
`, userId)
	if err != nil {
		return nil, err
	}
	row, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[PlaybackState])
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// NotifyPlaybackStateChanged tells every API instance that the user's
// snapshot changed.
func NotifyPlaybackStateChanged(ctx context.Context, pool *pgxpool.Pool, userId int32) error {
	payload := `{"user_id":` + strconv.Itoa(int(userId)) + `}`
	_, err := pool.Exec(ctx, `SELECT pg_notify($1, $2)`, UserPlaybackStateChangedChannel, payload)
	return err
}

func (proc *RPCProcessor) handleUserPlaybackStateChanged(ctx context.Context, notification *pgconn.Notification, conn *pgx.Conn) error {
	var payload userPlaybackStateChangedNotification
	if err := json.Unmarshal([]byte(notification.Payload), &payload); err != nil {
		proc.logger.Error("Failed to parse playback state notification payload", zap.Error(err))
		return err
	}

	state, err := GetPlaybackState(ctx, proc.writePool, payload.UserID)
	if err != nil {
		proc.logger.Error("Failed to load playback state for websocket push", zap.Error(err))
		return err
	}
	if state == nil {
		return nil
	}

	rpcJson, err := json.Marshal(playbackStateRPC{Method: MethodPlaybackState, Params: *state})
	if err != nil {
		return err
	}

	proc.websocketManager.WebsocketPush(payload.UserID, payload.UserID, rpcJson, state.UpdatedAt.UTC().Round(time.Microsecond))
	return nil
}
