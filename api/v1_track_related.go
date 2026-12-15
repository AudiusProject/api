package api

import (
	"api.audius.co/api/dbv1"
	"api.audius.co/trashid"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
)

type GetTrackRelatedParams struct {
	Limit         int              `query:"limit" default:"10" validate:"min=1,max=100"`
	Offset        int              `query:"offset" default:"0" validate:"min=0,max=500"`
	ExclusionList []trashid.HashId `query:"exclusion_list" validate:"max=200"`
}

// Max tracks any one artist gets in the ranked list, so a station doesn't
// turn into one artist's catalog.
const relatedTracksMaxPerArtist = 2

// v1TrackRelated returns tracks to play after the given track: the "people
// who liked this also liked" list that powers autoplay and the track page's
// recommended row, like SoundCloud's autoplay station.
//
// Candidates come from three sources, best first:
//
//  1. co_saved: tracks saved or reposted by people who saved or reposted the
//     seed. Up to 200 of the seed's savers and reposters are sampled, and
//     each one's 50 latest saves and reposts are read. A track needs at least
//     two of them. Score is the number of co-savers over the square root of
//     the track's own saves and reposts (item-item cosine), so a global hit
//     that everyone saved doesn't top every station.
//  2. same_artist: the seed artist's most played other tracks. Mostly
//     matters for new uploads that have no savers yet.
//  3. genre_trending: this week's trending tracks in the seed's genre.
//  4. trending: this week's trending tracks in any genre, so the list
//     doesn't run dry when a client keeps paging.
//
// The seed, exclusion_list (what the client has already queued) and, when
// user_id is given, anything that user played in the last 7 days are left
// out. Co-saved candidates need 50+ plays to keep save farms out, same as
// the For You feed. Each artist gets at most two tracks across the whole
// ranked list, so pages stay stable when a client pages with offset.
func (app *ApiServer) v1TrackRelated(c *fiber.Ctx) error {
	var params GetTrackRelatedParams
	if err := app.ParseAndValidateQueryParams(c, &params); err != nil {
		return err
	}

	trackId := c.Locals("trackId").(int)
	myId := app.getMyId(c)
	authedWallet := app.tryGetAuthedWallet(c)

	exclusions := make([]int32, 0, len(params.ExclusionList))
	for _, id := range params.ExclusionList {
		exclusions = append(exclusions, int32(id))
	}

	sql := `
	WITH seed AS (
		SELECT track_id, owner_id, genre
		FROM tracks
		WHERE track_id = @trackId AND is_current = true
	),
	seed_fans AS (
		(SELECT s.user_id FROM saves s
		 WHERE s.save_item_id = @trackId AND s.save_type = 'track'
		   AND s.is_delete = false AND s.is_current = true
		 ORDER BY s.user_id DESC LIMIT 150)
		UNION
		(SELECT r.user_id FROM reposts r
		 WHERE r.repost_item_id = @trackId AND r.repost_type = 'track'
		   AND r.is_delete = false AND r.is_current = true
		 ORDER BY r.user_id DESC LIMIT 50)
	),
	co_engaged AS (
		SELECT e.track_id, COUNT(DISTINCT f.user_id) AS n
		FROM seed_fans f
		CROSS JOIN LATERAL (
			(SELECT s.save_item_id AS track_id FROM saves s
			 WHERE s.user_id = f.user_id AND s.save_type = 'track' AND s.is_delete = false
			 ORDER BY s.created_at DESC LIMIT 35)
			UNION
			(SELECT r.repost_item_id FROM reposts r
			 WHERE r.user_id = f.user_id AND r.repost_type = 'track' AND r.is_delete = false
			 ORDER BY r.created_at DESC LIMIT 15)
		) e
		WHERE e.track_id <> @trackId
		GROUP BY e.track_id
		HAVING COUNT(DISTINCT f.user_id) >= 2
	),
	cand_co_saved AS (
		SELECT ce.track_id,
		       1 AS prio,
		       ce.n / SQRT(GREATEST(COALESCE(at.save_count, 0) + COALESCE(at.repost_count, 0), ce.n)::float) AS score
		FROM co_engaged ce
		-- Save farms co-save each other's fresh uploads; a play floor keeps
		-- those out.
		JOIN aggregate_plays ap ON ap.play_item_id = ce.track_id AND ap.count >= 50
		LEFT JOIN aggregate_track at ON at.track_id = ce.track_id
	),
	cand_same_artist AS (
		SELECT t.track_id, 2 AS prio, COALESCE(ap.count, 0)::float AS score
		FROM seed
		JOIN tracks t ON t.owner_id = seed.owner_id
		LEFT JOIN aggregate_plays ap ON ap.play_item_id = t.track_id
		WHERE t.track_id <> seed.track_id
		  AND t.is_current = true AND t.is_delete = false AND t.is_unlisted = false
		ORDER BY COALESCE(ap.count, 0) DESC, t.track_id DESC
		LIMIT 10
	),
	cand_genre_trending AS (
		SELECT tts.track_id, 3 AS prio, tts.score::float AS score
		FROM seed
		JOIN track_trending_scores tts
		  ON tts.genre = seed.genre
		 AND tts.type = 'TRACKS'
		 AND tts.version = 'pnagD'
		 AND tts.time_range = 'week'
		ORDER BY tts.score DESC
		LIMIT 300
	),
	cand_trending AS (
		SELECT tts.track_id, 4 AS prio, tts.score::float AS score
		FROM track_trending_scores tts
		WHERE tts.type = 'TRACKS'
		  AND tts.version = 'pnagD'
		  AND tts.time_range = 'week'
		  -- Null-genre rows are years-old leftovers, not the live list.
		  AND tts.genre IS NOT NULL AND tts.genre <> ''
		ORDER BY tts.score DESC
		LIMIT 300
	),
	candidates AS (
		-- A track found by several sources keeps its best one.
		SELECT DISTINCT ON (track_id) track_id, prio, score
		FROM (
			SELECT * FROM cand_co_saved
			UNION ALL SELECT * FROM cand_same_artist
			UNION ALL SELECT * FROM cand_genre_trending
			UNION ALL SELECT * FROM cand_trending
		) c
		ORDER BY track_id, prio, score DESC
	),
	filtered AS (
		SELECT c.track_id, c.prio, c.score, t.owner_id
		FROM candidates c
		JOIN tracks t ON t.track_id = c.track_id
		JOIN users u ON u.user_id = t.owner_id
		WHERE c.track_id <> @trackId
		  AND c.track_id <> ALL(@exclusions::int[])
		  AND t.is_current = true
		  AND t.is_delete = false
		  AND t.is_unlisted = false
		  AND (t.is_scheduled_release IS NOT TRUE OR t.release_date <= NOW())
		  AND t.is_available = true
		  AND t.stem_of IS NULL
		  AND u.is_current = true
		  AND u.is_deactivated = false
		  AND u.is_available = true
		  AND (t.access_authorities IS NULL
		       OR (COALESCE(@authedWallet, '') <> ''
		           AND EXISTS (
		               SELECT 1 FROM unnest(t.access_authorities) aa
		               WHERE lower(aa) = lower(@authedWallet)
		           )))
		  AND NOT EXISTS (
		      SELECT 1 FROM plays p
		      WHERE @myId <> 0
		        AND p.user_id = @myId
		        AND p.play_item_id = c.track_id
		        AND p.created_at >= NOW() - INTERVAL '7 days'
		  )
	),
	capped AS (
		SELECT track_id, prio, score,
		       ROW_NUMBER() OVER (PARTITION BY owner_id ORDER BY prio, score DESC, track_id DESC) AS artist_rank
		FROM filtered
	)
	SELECT track_id
	FROM capped
	WHERE artist_rank <= @maxPerArtist
	ORDER BY prio, score DESC, track_id DESC
	LIMIT @limit OFFSET @offset
	`

	rows, err := app.pool.Query(c.Context(), sql, pgx.NamedArgs{
		"trackId":      trackId,
		"exclusions":   exclusions,
		"myId":         myId,
		"authedWallet": authedWallet,
		"maxPerArtist": relatedTracksMaxPerArtist,
		"limit":        params.Limit,
		"offset":       params.Offset,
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
			AuthedWallet: authedWallet,
		},
	})
	if err != nil {
		return err
	}

	return v1TracksResponse(c, tracks)
}
