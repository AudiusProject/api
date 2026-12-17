package api

import (
	"strings"

	"api.audius.co/api/dbv1"
	"api.audius.co/trashid"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
)

type PlaylistTracksParams struct {
	ExcludeGated bool `query:"exclude_gated" default:"true" validate:"boolean"`
}

func (app *ApiServer) v1PlaylistTracks(c *fiber.Ctx) error {
	var params PlaylistTracksParams
	if err := app.ParseAndValidateQueryParams(c, &params); err != nil {
		return err
	}

	excludeGated := c.QueryBool("exclude_gated", true)
	myId := app.getMyId(c)
	playlistId, err := trashid.DecodeHashId(c.Params("playlistId"))
	if err != nil {
		return err
	}

	filters := []string{
		"p.playlist_id = @playlistId",
		"t.is_delete = false",
		"t.is_current = true",
		// Someone else's hidden track in a public playlist stays out, so the
		// playlist can't spread its link. Matches dbv1.CanSeeTrackInPlaylist.
		`(t.is_unlisted = false
			OR t.owner_id = p.playlist_owner_id
			OR (@myId::int != 0 AND t.owner_id = @myId::int)
			OR EXISTS (SELECT 1 FROM track_collaborators tc
				WHERE tc.track_id = t.track_id
				AND tc.collaborator_user_id = p.playlist_owner_id
				AND tc.status = 'accepted'))`,
	}
	if excludeGated {
		filters = append(filters, "t.is_stream_gated != true")
	}
	filterString := strings.Join(filters, " AND ")

	sql := `
	SELECT
		(e.value->>'track')::int AS track_id
	FROM playlists p
	CROSS JOIN LATERAL jsonb_array_elements(p.playlist_contents->'track_ids') AS e(value)
	JOIN tracks t
	ON t.track_id = (e.value->>'track')::int
	WHERE ` + filterString + `;`

	rows, err := app.pool.Query(c.Context(), sql, pgx.NamedArgs{
		"playlistId": playlistId,
		"myId":       myId,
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
			Ids:             trackIds,
			MyID:            myId,
			AuthedWallet:    app.tryGetAuthedWallet(c),
			IncludeUnlisted: true,
		},
	})

	if err != nil {
		return err
	}

	return v1TracksResponse(c, tracks)
}
