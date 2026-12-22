package api

import (
	"time"

	"api.audius.co/botfilter"
	"api.audius.co/config"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

// Everything here is behind config.AiTrackLabelsEnabled, which is off by
// default. While it is off, these endpoints return 404, track responses carry
// no label (see hideAiLabels in dbv1/tracks.go) and trending ignores AI marks
// and reviews. Saved marks, flags and reviews are left as they are.
//
// AI-generated tracks stay up and playable. They carry an "AI-generated"
// label and stay out of trending (see dropAiTracks in jobs/index_trending.go).
//
// A track is labeled when its artist marked it (tracks.is_ai_generated) or a
// reviewer confirmed listener flags (track_ai_reviews.status = 'confirmed').
//
// Listeners flag with POST /tracks/:trackId/ai-flag, one flag per account.
// Every flag is kept, but only flags from established accounts (the same
// definition trending's bot filter uses: at least botfilter.EstablishedAccountDays
// old, not deactivated, non-negative anti-abuse score) count. Once
// aiFlagReviewThreshold of them come in, the track goes into the review queue
// as pending, which also keeps it out of trending until a reviewer looks.
//
// A dismissed track goes back into the queue only when aiFlagReviewThreshold
// new counted flags arrive after the dismissal. The artist can ask for a
// second look at a confirmed track; it shows in the queue again until a
// reviewer decides. Reviewers work in the admin control panel
// (AudiusProject/admin-control-panel), which reads and writes track_ai_reviews
// directly.
const aiFlagReviewThreshold = 3

// queueTrackForAiReviewSQL inserts a pending review once the track has enough
// counted flags. A dismissed review is re-opened only by flags newer than the
// dismissal. Pending and confirmed reviews are left alone.
var queueTrackForAiReviewSQL = `
	WITH counted AS (
		SELECT COUNT(*) AS n
		FROM track_ai_flags f
		JOIN users u ON u.user_id = f.user_id AND u.is_current = true
		LEFT JOIN aggregate_user au ON au.user_id = f.user_id
		LEFT JOIN track_ai_reviews r ON r.track_id = f.track_id
		WHERE f.track_id = @trackId
		  AND u.created_at < @botfilterEstablishedBefore::timestamp
		  AND u.is_deactivated = false
		  AND COALESCE(au.score, 0) >= 0
		  AND (r.status IS DISTINCT FROM 'dismissed' OR f.created_at > r.reviewed_at)
	)
	INSERT INTO track_ai_reviews (track_id, status, queued_at)
	SELECT @trackId, 'pending', now() FROM counted WHERE n >= @threshold
	ON CONFLICT (track_id) DO UPDATE
		SET status = 'pending', queued_at = now(), reviewed_by = NULL, reviewed_at = NULL, appealed_at = NULL
		WHERE track_ai_reviews.status = 'dismissed'
`

func (app *ApiServer) aiTrackForWrite(c *fiber.Ctx) (trackId int32, ownerId int32, err error) {
	if !config.Cfg.AiTrackLabelsEnabled {
		return 0, 0, fiber.NewError(fiber.StatusNotFound, "AI track labels are not available")
	}
	if app.writePool == nil {
		return 0, 0, fiber.NewError(fiber.StatusServiceUnavailable, "writes not available")
	}
	if app.getMyId(c) == 0 {
		return 0, 0, fiber.NewError(fiber.StatusBadRequest, "user_id query param is required")
	}
	trackId = int32(c.Locals("trackId").(int))
	err = app.writePool.QueryRow(c.Context(), `
		SELECT owner_id FROM tracks
		WHERE track_id = $1 AND is_current = true AND is_delete = false
	`, trackId).Scan(&ownerId)
	if err == pgx.ErrNoRows {
		return 0, 0, fiber.NewError(fiber.StatusNotFound, "track not found")
	}
	return trackId, ownerId, err
}

// postV1TrackAiFlag records the current user's "Flag as AI" on a track.
func (app *ApiServer) postV1TrackAiFlag(c *fiber.Ctx) error {
	myId := app.getMyId(c)
	trackId, ownerId, err := app.aiTrackForWrite(c)
	if err != nil {
		return err
	}
	if ownerId == myId {
		return fiber.NewError(fiber.StatusBadRequest, "you can't flag your own track; mark it as AI-generated in its settings instead")
	}

	_, err = app.writePool.Exec(c.Context(), `
		INSERT INTO track_ai_flags (track_id, user_id) VALUES ($1, $2)
		ON CONFLICT DO NOTHING
	`, trackId, myId)
	if err != nil {
		app.logger.Error("postV1TrackAiFlag: insert failed", zap.Error(err))
		return fiber.NewError(fiber.StatusInternalServerError, "failed to flag track")
	}

	args := botfilter.Args(time.Now(), time.Now())
	args["trackId"] = trackId
	args["threshold"] = aiFlagReviewThreshold
	if _, err := app.writePool.Exec(c.Context(), queueTrackForAiReviewSQL, args); err != nil {
		// The flag is saved; the next flag re-checks the threshold.
		app.logger.Error("postV1TrackAiFlag: queue check failed", zap.Error(err))
	}

	return c.JSON(fiber.Map{"flagged": true})
}

// deleteV1TrackAiFlag takes back the current user's flag. A track already in
// the review queue stays there.
func (app *ApiServer) deleteV1TrackAiFlag(c *fiber.Ctx) error {
	trackId, _, err := app.aiTrackForWrite(c)
	if err != nil {
		return err
	}
	_, err = app.writePool.Exec(c.Context(), `
		DELETE FROM track_ai_flags WHERE track_id = $1 AND user_id = $2
	`, trackId, app.getMyId(c))
	if err != nil {
		app.logger.Error("deleteV1TrackAiFlag: delete failed", zap.Error(err))
		return fiber.NewError(fiber.StatusInternalServerError, "failed to remove flag")
	}
	return c.JSON(fiber.Map{"flagged": false})
}

// postV1TrackAiAppeal lets the artist ask for a second look at a track a
// reviewer confirmed as AI-generated.
func (app *ApiServer) postV1TrackAiAppeal(c *fiber.Ctx) error {
	trackId, ownerId, err := app.aiTrackForWrite(c)
	if err != nil {
		return err
	}
	if ownerId != app.getMyId(c) {
		return fiber.NewError(fiber.StatusForbidden, "only the artist can ask for a second look")
	}
	tag, err := app.writePool.Exec(c.Context(), `
		UPDATE track_ai_reviews SET appealed_at = now()
		WHERE track_id = $1 AND status = 'confirmed'
		  AND (appealed_at IS NULL OR appealed_at < reviewed_at)
	`, trackId)
	if err != nil {
		app.logger.Error("postV1TrackAiAppeal: update failed", zap.Error(err))
		return fiber.NewError(fiber.StatusInternalServerError, "failed to request a second look")
	}
	if tag.RowsAffected() == 0 {
		return fiber.NewError(fiber.StatusBadRequest, "this track has no AI review to appeal, or a second look is already pending")
	}
	return c.JSON(fiber.Map{"appealed": true})
}
