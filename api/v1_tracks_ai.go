package api

import (
	"slices"
	"time"

	"api.audius.co/api/dbv1"
	"api.audius.co/botfilter"
	"api.audius.co/trashid"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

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
// reviewer decides.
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

func (app *ApiServer) requireAiReviewer(c *fiber.Ctx) error {
	myId := app.getMyId(c)
	if myId == 0 || !slices.Contains(app.config.AiReviewerUserIDs, myId) {
		return fiber.NewError(fiber.StatusForbidden, "only AI reviewers can do this")
	}
	return c.Next()
}

type aiReviewQueueItem struct {
	Track        dbv1.Track `json:"track"`
	Status       string     `json:"status"`
	QueuedAt     time.Time  `json:"queued_at"`
	AppealedAt   *time.Time `json:"appealed_at"`
	ReviewedAt   *time.Time `json:"reviewed_at"`
	FlagCount    int64      `json:"flag_count"`
	IsSecondLook bool       `json:"is_second_look"`
	ArtistMarked bool       `json:"artist_marked"`
	CountedFlags int64      `json:"counted_flag_count"`
}

type GetAiReviewQueueParams struct {
	Limit  int `query:"limit" default:"50" validate:"min=1,max=100"`
	Offset int `query:"offset" default:"0" validate:"min=0"`
}

// v1AiReviewQueue lists tracks waiting for a reviewer, oldest first: new
// pending reviews and confirmed tracks whose artist asked for a second look.
func (app *ApiServer) v1AiReviewQueue(c *fiber.Ctx) error {
	var params GetAiReviewQueueParams
	if err := app.ParseAndValidateQueryParams(c, &params); err != nil {
		return err
	}
	args := botfilter.Args(time.Now(), time.Now())
	args["limit"] = params.Limit
	args["offset"] = params.Offset
	rows, err := app.pool.Query(c.Context(), `
		SELECT
			r.track_id, r.status, r.queued_at, r.appealed_at, r.reviewed_at,
			(r.status = 'confirmed') AS is_second_look,
			(SELECT COUNT(*) FROM track_ai_flags f WHERE f.track_id = r.track_id) AS flag_count,
			(SELECT COUNT(*)
			   FROM track_ai_flags f
			   JOIN users u ON u.user_id = f.user_id AND u.is_current = true
			   LEFT JOIN aggregate_user au ON au.user_id = f.user_id
			  WHERE f.track_id = r.track_id
			    AND u.created_at < @botfilterEstablishedBefore::timestamp
			    AND u.is_deactivated = false
			    AND COALESCE(au.score, 0) >= 0) AS counted_flag_count
		FROM track_ai_reviews r
		JOIN tracks t ON t.track_id = r.track_id AND t.is_current = true AND t.is_delete = false
		WHERE r.status = 'pending'
		   OR (r.status = 'confirmed' AND r.appealed_at IS NOT NULL AND r.appealed_at > r.reviewed_at)
		ORDER BY COALESCE(r.appealed_at, r.queued_at), r.track_id
		LIMIT @limit OFFSET @offset
	`, args)
	if err != nil {
		return err
	}
	type queueRow struct {
		TrackID          int32
		Status           string
		QueuedAt         time.Time
		AppealedAt       *time.Time
		ReviewedAt       *time.Time
		IsSecondLook     bool
		FlagCount        int64
		CountedFlagCount int64
	}
	queue, err := pgx.CollectRows(rows, pgx.RowToStructByPos[queueRow])
	if err != nil {
		return err
	}

	ids := make([]int32, len(queue))
	for i, q := range queue {
		ids[i] = q.TrackID
	}
	tracks, err := app.queries.Tracks(c.Context(), dbv1.TracksParams{
		GetTracksParams: dbv1.GetTracksParams{
			Ids:             ids,
			MyID:            app.getMyId(c),
			IncludeUnlisted: true,
			AuthedWallet:    app.tryGetAuthedWallet(c),
		},
	})
	if err != nil {
		return err
	}
	byId := make(map[int32]dbv1.Track, len(tracks))
	for _, t := range tracks {
		byId[t.TrackID] = t
	}

	items := make([]aiReviewQueueItem, 0, len(queue))
	for _, q := range queue {
		t, ok := byId[q.TrackID]
		if !ok {
			continue
		}
		items = append(items, aiReviewQueueItem{
			Track:        t,
			Status:       q.Status,
			QueuedAt:     q.QueuedAt,
			AppealedAt:   q.AppealedAt,
			ReviewedAt:   q.ReviewedAt,
			FlagCount:    q.FlagCount,
			CountedFlags: q.CountedFlagCount,
			IsSecondLook: q.IsSecondLook,
			ArtistMarked: t.IsAiGenerated,
		})
	}
	return c.JSON(fiber.Map{"data": items})
}

type postAiReviewBody struct {
	Decision string `json:"decision" validate:"required,oneof=confirm dismiss"`
}

// postV1AiReview records a reviewer's decision on a queued track. Confirm
// labels it AI-generated; dismiss overturns the flags (and, on a second look,
// removes the label).
func (app *ApiServer) postV1AiReview(c *fiber.Ctx) error {
	if app.writePool == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "writes not available")
	}
	trackId, err := trashid.DecodeHashId(c.Params("trackId"))
	if err != nil || trackId == 0 {
		return fiber.NewError(fiber.StatusBadRequest, "invalid trackId")
	}
	var body postAiReviewBody
	if err := app.ParseAndValidateBody(c, &body); err != nil {
		return err
	}
	status := "confirmed"
	if body.Decision == "dismiss" {
		status = "dismissed"
	}
	tag, err := app.writePool.Exec(c.Context(), `
		UPDATE track_ai_reviews
		SET status = $2, reviewed_by = $3, reviewed_at = now()
		WHERE track_id = $1
	`, trackId, status, app.getMyId(c))
	if err != nil {
		app.logger.Error("postV1AiReview: update failed", zap.Error(err))
		return fiber.NewError(fiber.StatusInternalServerError, "failed to save review")
	}
	if tag.RowsAffected() == 0 {
		return fiber.NewError(fiber.StatusNotFound, "track is not in the AI review queue")
	}
	return c.JSON(fiber.Map{"status": status})
}

type aiReviewWeek struct {
	WeekStart time.Time `json:"week_start"`
	Flags     int64     `json:"flags"`
	Queued    int64     `json:"queued"`
	Confirmed int64     `json:"confirmed"`
	Dismissed int64     `json:"dismissed"`
}

// v1AiReviewStats counts flags, newly queued tracks and decisions per week
// (weeks start Monday 00:00 UTC) for the last 12 weeks. Decisions are counted
// by the week of the latest decision on each track.
func (app *ApiServer) v1AiReviewStats(c *fiber.Ctx) error {
	rows, err := app.pool.Query(c.Context(), `
		WITH weeks AS (
			SELECT generate_series(
				date_trunc('week', now() AT TIME ZONE 'UTC') - interval '11 weeks',
				date_trunc('week', now() AT TIME ZONE 'UTC'),
				interval '1 week'
			) AS week_start
		)
		SELECT
			w.week_start,
			(SELECT COUNT(*) FROM track_ai_flags f
			  WHERE date_trunc('week', f.created_at AT TIME ZONE 'UTC') = w.week_start),
			(SELECT COUNT(*) FROM track_ai_reviews r
			  WHERE date_trunc('week', r.queued_at AT TIME ZONE 'UTC') = w.week_start),
			(SELECT COUNT(*) FROM track_ai_reviews r
			  WHERE r.status = 'confirmed' AND date_trunc('week', r.reviewed_at AT TIME ZONE 'UTC') = w.week_start),
			(SELECT COUNT(*) FROM track_ai_reviews r
			  WHERE r.status = 'dismissed' AND date_trunc('week', r.reviewed_at AT TIME ZONE 'UTC') = w.week_start)
		FROM weeks w
		ORDER BY w.week_start DESC
	`)
	if err != nil {
		return err
	}
	weeks, err := pgx.CollectRows(rows, pgx.RowToStructByPos[aiReviewWeek])
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"data": weeks})
}
