package api

import (
	"api.audius.co/api/dbv1"
	"api.audius.co/trashid"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
)

type GetRecommendedTracksParams struct {
	Limit         int              `query:"limit" default:"10" validate:"min=1,max=100"`
	Offset        int              `query:"offset" default:"0" validate:"min=0,max=200"`
	Time          string           `query:"time" default:"week" validate:"oneof=week month allTime"`
	Genre         string           `query:"genre" default:""`
	ExclusionList []trashid.HashId `query:"exclusion_list" validate:"max=200"`
}

// v1TracksRecommended is trending for a genre, minus the tracks in
// exclusion_list.
//
// It used to be the trending handler itself, which ignored exclusion_list and
// user_id. Autoplay calls this route with the queue as exclusion_list, so
// every call after the first came back with tracks already in the queue and
// playback stopped. Newer clients use /tracks/{track_id}/related instead; this
// keeps older app versions from hitting the same dead end.
//
// user_id is an unverified viewer hint on this route (see
// isAdvisoryUserIdPath), so it only decorates the response and never filters
// by the viewer's plays: that would let anyone read another user's listening.
func (app *ApiServer) v1TracksRecommended(c *fiber.Ctx) error {
	var params GetRecommendedTracksParams
	if err := app.ParseAndValidateQueryParams(c, &params); err != nil {
		return err
	}

	myId := app.getMyId(c)

	exclusions := make([]int32, 0, len(params.ExclusionList))
	for _, id := range params.ExclusionList {
		exclusions = append(exclusions, int32(id))
	}

	sql := `
	SELECT tts.track_id
	FROM track_trending_scores tts
	WHERE tts.type = 'TRACKS'
	  AND tts.version = 'pnagD'
	  AND tts.time_range = @time
	  AND (@genre = '' OR tts.genre = @genre)
	  AND tts.track_id <> ALL(@exclusions::int[])
	ORDER BY tts.score DESC, tts.track_id DESC
	LIMIT @limit
	OFFSET @offset
	`

	rows, err := app.pool.Query(c.Context(), sql, pgx.NamedArgs{
		"time":       params.Time,
		"genre":      params.Genre,
		"exclusions": exclusions,
		"limit":      params.Limit,
		"offset":     params.Offset,
	})
	if err != nil {
		return err
	}

	trackIds, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		return err
	}

	tracks, err := app.queries.Tracks(c.Context(), dbv1.TracksParams{
		GetTracksParams: dbv1.GetTracksParams{
			Ids:          trackIds,
			MyID:         myId,
			AuthedWallet: app.tryGetAuthedWallet(c),
		},
	})
	if err != nil {
		return err
	}

	return v1TracksResponse(c, tracks)
}
