package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"

	"api.audius.co/api/dbv1"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

// trackLinkParams wraps a track lookup made for someone opening a track
// link, carrying the link's share_key.
func (app *ApiServer) trackLinkParams(c *fiber.Ctx, params dbv1.GetTracksParams) dbv1.TracksParams {
	params.ShareKey = c.Query("share_key")
	return dbv1.TracksParams{GetTracksParams: params}
}

// canOpenTrackLink reports whether a hidden track is open to this viewer:
// the track is listed, has no share key yet, the key matches, or the viewer
// is its artist or a collaborator.
func (app *ApiServer) canOpenTrackLink(ctx context.Context, trackId int32, viewerId int32, shareKey string) (bool, error) {
	var open bool
	err := app.pool.QueryRow(ctx, `
		SELECT NOT EXISTS (
			SELECT 1 FROM tracks t
			JOIN track_share_keys sk ON sk.track_id = t.track_id
			WHERE t.track_id = @track_id
			  AND t.is_current = true
			  AND t.is_unlisted = true
			  AND sk.share_key <> @share_key
			  AND t.owner_id <> @viewer_id
			  AND NOT EXISTS (
				SELECT 1 FROM track_collaborators tc
				WHERE tc.track_id = t.track_id
				  AND tc.collaborator_user_id = @viewer_id
				  AND tc.status IN ('pending', 'accepted'))
		)
	`, pgx.NamedArgs{
		"track_id":  trackId,
		"viewer_id": viewerId,
		"share_key": shareKey,
	}).Scan(&open)
	return open, err
}

func newShareKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// postV1TrackShareKey gives a track a new share key. Links made with an
// earlier key, or with no key, stop opening the track while it's hidden.
func (app *ApiServer) postV1TrackShareKey(c *fiber.Ctx) error {
	if app.writePool == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "writes not available")
	}
	myId := app.getMyId(c)
	if myId == 0 {
		return fiber.NewError(fiber.StatusBadRequest, "user_id query param is required")
	}
	trackId := int32(c.Locals("trackId").(int))

	var ownerId int32
	err := app.writePool.QueryRow(c.Context(), `
		SELECT owner_id FROM tracks
		WHERE track_id = $1 AND is_current = true AND is_delete = false
	`, trackId).Scan(&ownerId)
	if err == pgx.ErrNoRows {
		return fiber.NewError(fiber.StatusNotFound, "track not found")
	}
	if err != nil {
		return err
	}
	if ownerId != myId {
		return fiber.NewError(fiber.StatusForbidden, "only the artist can reset a track's link")
	}

	key, err := newShareKey()
	if err != nil {
		return err
	}
	_, err = app.writePool.Exec(c.Context(), `
		INSERT INTO track_share_keys (track_id, share_key)
		VALUES ($1, $2)
		ON CONFLICT (track_id) DO UPDATE
		SET share_key = EXCLUDED.share_key, updated_at = now()
	`, trackId, key)
	if err != nil {
		app.logger.Error("postV1TrackShareKey: upsert failed", zap.Error(err))
		return fiber.NewError(fiber.StatusInternalServerError, "failed to reset the link")
	}
	return c.JSON(fiber.Map{"data": fiber.Map{"share_key": key}})
}
