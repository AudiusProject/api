package api

import (
	"time"

	"api.audius.co/api/dbv1"
	"api.audius.co/botfilter"
	"api.audius.co/trashid"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
)

// Players pop a heart as playback passes the moments people favorited a track.
// Favorites this close together share one heart, so a busy track shows a
// steady few instead of a constant stream.
const favoriteMomentWindowS = 8

// favoriteMoment is one heart: when it pops and how many people are behind it.
type favoriteMoment struct {
	TrackTimestampS int32 `json:"track_timestamp_s"`
	Count           int   `json:"count"`
	// The most-followed account the viewer follows among them, if any.
	FollowedUserID *trashid.HashId `json:"followed_user_id"`
}

type favoriteAtSecond struct {
	Second         int32  `db:"track_timestamp_s"`
	Count          int    `db:"count"`
	FollowedUserID *int32 `db:"followed_user_id"`
	FollowerCount  int64  `db:"follower_count"`
}

// favoritesBySecondSQL counts a track's favorites per second of the song. It
// counts only established accounts, by the same definition trending's bot
// filter uses (see botfilter).
const favoritesBySecondSQL = `
	WITH counted AS (
		SELECT
			s.track_timestamp_s,
			s.user_id,
			COALESCE(au.follower_count, 0) AS follower_count,
			f.follower_user_id IS NOT NULL AS is_followed
		FROM saves s
		JOIN tracks t ON t.track_id = s.save_item_id AND t.is_current = true
		JOIN users u ON u.user_id = s.user_id AND u.is_current = true
		LEFT JOIN aggregate_user au ON au.user_id = s.user_id
		LEFT JOIN follows f ON f.follower_user_id = @myId
			AND f.followee_user_id = s.user_id
			AND f.is_current = true
			AND f.is_delete = false
		WHERE s.save_item_id = @trackId
			AND s.save_type = 'track'
			AND s.is_current = true
			AND s.is_delete = false
			AND s.track_timestamp_s IS NOT NULL
			AND (COALESCE(t.duration, 0) = 0 OR s.track_timestamp_s < t.duration)
			AND t.is_delete = false
			AND u.created_at < @botfilterEstablishedBefore::timestamp
			AND u.is_deactivated = false
			AND COALESCE(au.score, 0) >= 0
	)
	SELECT
		track_timestamp_s,
		COUNT(*)::int AS count,
		(ARRAY_AGG(user_id ORDER BY follower_count DESC, user_id)
			FILTER (WHERE is_followed))[1] AS followed_user_id,
		COALESCE(MAX(follower_count) FILTER (WHERE is_followed), 0)::bigint AS follower_count
	FROM counted
	GROUP BY track_timestamp_s
	ORDER BY track_timestamp_s
`

func (app *ApiServer) v1TrackFavoriteMoments(c *fiber.Ctx) error {
	myId := app.getMyId(c)
	trackId := int32(c.Locals("trackId").(int))

	open, err := app.canOpenTrackLink(c.Context(), trackId, myId, c.Query("share_key"))
	if err != nil {
		return err
	}
	if !open {
		return fiber.NewError(fiber.StatusNotFound, "track not found")
	}

	rows, err := app.pool.Query(c.Context(), favoritesBySecondSQL, pgx.NamedArgs{
		"myId":                       myId,
		"trackId":                    trackId,
		"botfilterEstablishedBefore": time.Now().AddDate(0, 0, -botfilter.EstablishedAccountDays),
	})
	if err != nil {
		return err
	}
	seconds, err := pgx.CollectRows(rows, pgx.RowToStructByName[favoriteAtSecond])
	if err != nil {
		return err
	}

	moments := groupFavoriteMoments(seconds)

	userIds := []int32{}
	for _, m := range moments {
		if m.FollowedUserID != nil {
			userIds = append(userIds, int32(*m.FollowedUserID))
		}
	}
	users := []dbv1.User{}
	if len(userIds) > 0 {
		users, err = app.queries.Users(c.Context(), dbv1.GetUsersParams{Ids: userIds, MyID: myId})
		if err != nil {
			return err
		}
	}

	return c.JSON(fiber.Map{
		"data":    moments,
		"related": fiber.Map{"users": users},
	})
}

// groupFavoriteMoments merges per-second counts, ordered by second, into
// moments that start at least favoriteMomentWindowS apart.
func groupFavoriteMoments(seconds []favoriteAtSecond) []favoriteMoment {
	moments := []favoriteMoment{}
	var topFollowerCount int64
	for _, s := range seconds {
		last := len(moments) - 1
		if last < 0 || s.Second-moments[last].TrackTimestampS >= favoriteMomentWindowS {
			moments = append(moments, favoriteMoment{TrackTimestampS: s.Second})
			last++
			topFollowerCount = -1
		}
		m := &moments[last]
		m.Count += s.Count
		if s.FollowedUserID != nil && s.FollowerCount > topFollowerCount {
			id := trashid.HashId(*s.FollowedUserID)
			m.FollowedUserID = &id
			topFollowerCount = s.FollowerCount
		}
	}
	return moments
}
