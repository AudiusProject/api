package api

import (
	"encoding/json"
	"strings"

	"api.audius.co/api/comms"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

// Cross-device playback state: the latest snapshot (track, position, queue,
// shuffle/repeat) any of a user's devices published, so another device can
// cue up the same thing. Every write is also pushed live to the user's other
// devices over the comms websocket (comms.MethodPlaybackState).
// See ddl/migrations/0251_user_playback_state.sql.

const (
	// A queue of a few hundred entries is ~20-30kb; this leaves headroom
	// without letting a client park arbitrary blobs in the row.
	maxPlaybackStateBytes = 256 * 1024
	maxPlaybackDeviceLen  = 128
)

var playbackDeviceTypes = map[string]bool{
	"web":     true,
	"desktop": true,
	"ios":     true,
	"android": true,
	"other":   true,
}

type putPlaybackStateBody struct {
	ExpectedVersion *int64          `json:"expected_version"`
	DeviceID        string          `json:"device_id"`
	DeviceName      string          `json:"device_name"`
	DeviceType      string          `json:"device_type"`
	State           json.RawMessage `json:"state"`
}

// GET /v1/users/:userId/playback-state
//
// Returns the user's latest playback snapshot, or data: null if no device has
// published one. Reads the primary so a device that just wrote (or was just
// told about a write) never sees a lagging replica.
func (app *ApiServer) v1UsersPlaybackState(c *fiber.Ctx) error {
	if app.writePool == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "write database unavailable")
	}

	state, err := comms.GetPlaybackState(c.Context(), app.writePool, app.getUserId(c))
	if err != nil {
		return err
	}
	if state == nil {
		return c.JSON(fiber.Map{"data": nil})
	}

	// Never let a shared cache hold a user's private playback state.
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.JSON(fiber.Map{"data": state})
}

// PUT /v1/users/:userId/playback-state
//
// Replaces the user's playback snapshot. Last write wins, ordered by arrival
// at the server; the response carries the new version.
func (app *ApiServer) putV1UsersPlaybackState(c *fiber.Ctx) error {
	if app.writePool == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "write database unavailable")
	}

	var body putPlaybackStateBody
	if err := c.BodyParser(&body); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	body.DeviceID = strings.TrimSpace(body.DeviceID)
	body.DeviceName = strings.TrimSpace(body.DeviceName)
	if body.DeviceID == "" {
		return fiber.NewError(fiber.StatusBadRequest, "device_id is required")
	}
	if len(body.DeviceID) > maxPlaybackDeviceLen || len(body.DeviceName) > maxPlaybackDeviceLen {
		return fiber.NewError(fiber.StatusBadRequest, "device_id / device_name too long")
	}
	if body.DeviceType != "" && !playbackDeviceTypes[body.DeviceType] {
		return fiber.NewError(fiber.StatusBadRequest, "invalid device_type")
	}
	if len(body.State) > maxPlaybackStateBytes {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "state too large")
	}
	var stateObj map[string]json.RawMessage
	if err := json.Unmarshal(body.State, &stateObj); err != nil || stateObj == nil {
		return fiber.NewError(fiber.StatusBadRequest, "state must be a JSON object")
	}

	rows, err := app.writePool.Query(c.Context(), `
INSERT INTO user_playback_state (user_id, device_id, device_name, device_type, state, version, updated_at)
VALUES (@user_id, @device_id, NULLIF(@device_name, ''), NULLIF(@device_type, ''), @state::jsonb, 1, now())
ON CONFLICT (user_id) DO UPDATE SET
    device_id   = excluded.device_id,
    device_name = excluded.device_name,
    device_type = excluded.device_type,
    state       = excluded.state,
    version     = user_playback_state.version + 1,
    updated_at  = excluded.updated_at
WHERE @expected_version::bigint IS NULL OR user_playback_state.version=@expected_version
RETURNING device_id, device_name, device_type, state, version, updated_at
`, pgx.NamedArgs{
		"expected_version": body.ExpectedVersion,
		"user_id":          app.getUserId(c),
		"device_id":        body.DeviceID,
		"device_name":      body.DeviceName,
		"device_type":      body.DeviceType,
		"state":            string(body.State),
	})
	if err != nil {
		return err
	}
	row, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[comms.PlaybackState])
	if err == pgx.ErrNoRows {
		return fiber.ErrConflict
	}
	if err != nil {
		return err
	}

	// Push to the user's other devices over the comms websocket. The write
	// already succeeded, so a failed notify only costs them the live update.
	if err := comms.NotifyPlaybackStateChanged(c.Context(), app.writePool, app.getUserId(c)); err != nil {
		app.logger.Warn("playback state notify failed", zap.Error(err))
	}

	return c.JSON(fiber.Map{"data": row})
}
