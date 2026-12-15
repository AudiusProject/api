package api

import (
	"time"

	"api.audius.co/api/dbv1"
	"api.audius.co/botfilter"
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

// Fans with more saves plus reposts than this aren't sampled. The accounts
// that put the same trending tracks on every station have 30,000 to 120,000
// reposts; a heavy real listener has a few thousand.
const relatedTracksMaxFanEngagements = 10000

// A co-saved track with at least relatedTracksMaxEngagementUnchecked saves
// plus reposts is left out when they come to more than
// relatedTracksMaxEngagementPerPlay of its plays. This week's Electronic
// trending tracks run 5% to 18%; five of seven tracks checked from a
// save-and-repost ring in production ran 38% to 165%. The botfilter checks
// below are for the rest.
const (
	relatedTracksMaxEngagementUnchecked = 100
	relatedTracksMaxEngagementPerPlay   = 0.3
)

// Only saves and reposts from this many days back count toward botfilter's
// checks, the same window trending uses.
const relatedTracksEngagedDays = 30

// How many of the best co-saved tracks get botfilter's checks. The rest
// are dropped, since checking each one costs a scan of its engagers.
const relatedTracksMaxJudged = 100

// Co-saved tracks in the seed's genre get their score multiplied by this,
// so a station leans toward the seed's sound without being locked to it.
const relatedTracksSameGenreBoost = 1.5

// Bot rings follow each other, so most of a ring account's follows are
// other accounts that signed up within days of each other, while a real
// listener follows artists who joined over years. A seed fan who follows at
// least relatedTracksRingMinFollows accounts, and for whom
// relatedTracksRingCohortShare of them signed up in the same
// relatedTracksRingCohortWeeks weeks, is left out. Only each fan's
// relatedTracksMaxFollowsRead latest follows are read.
const (
	relatedTracksRingMinFollows  = 50
	relatedTracksRingCohortShare = 0.4
	relatedTracksRingCohortWeeks = 3
	relatedTracksMaxFollowsRead  = 500
)

// relatedFanOKSQL is true for a seed fan (users u, aggregate_user au) whose
// saves are worth reading: an established account in good standing, as
// botfilter defines it, that doesn't save and repost at farm volume.
const relatedFanOKSQL = `u.is_deactivated = false
		   AND u.created_at < @botfilterEstablishedBefore::timestamp
		   AND COALESCE(au.score, 0) >= 0
		   AND COALESCE(au.track_save_count, 0) + COALESCE(au.repost_count, 0) <= @maxFanEngagements`

// relatedFanWeightSQL is how much one seed fan's co-saves count.
const relatedFanWeightSQL = `1 / SQRT(GREATEST(COALESCE(au.track_save_count, 0) + COALESCE(au.repost_count, 0), 1)::float)`

// v1TrackRelated returns tracks to play after the given track: the "people
// who liked this also liked" list that powers autoplay and the track page's
// recommended row, like SoundCloud's autoplay station.
//
// Candidates come from three sources, best first:
//
//  1. co_saved: tracks saved or reposted by people who saved or reposted the
//     seed. Up to 200 of the seed's savers and reposters are sampled, and
//     each one's 50 latest saves and reposts are read. A track needs at least
//     two of them. Each fan counts 1/sqrt(their own saves and reposts), so
//     someone who saves everything says less about taste than someone who
//     saves a few things; accounts that save and repost at farm volume
//     (over relatedTracksMaxFanEngagements) or are under 30 days old or have a
//     negative anti-abuse score aren't sampled at all (see botfilter), and
//     sampled fans who follow mostly one signup cohort are dropped (see
//     relatedTracksRingCohortShare). The
//     summed weight is divided by the square root of the track's own saves
//     and reposts (item-item cosine), so a global hit that everyone saved
//     doesn't top every station, and tracks in the seed's genre get
//     relatedTracksSameGenreBoost. Tracks with far more saves and reposts
//     than plays are left out (see relatedTracksMaxEngagementPerPlay), and
//     the best relatedTracksMaxJudged get the bot checks trending uses
//     (flagged owner, engagement mostly from new or flagged accounts, or a
//     ring of accounts engaging the same tracks; see botfilter).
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
	seed_fans_sampled AS (
		(SELECT s.user_id, ` + relatedFanWeightSQL + ` AS w
		 FROM saves s
		 JOIN users u ON u.user_id = s.user_id AND u.is_current = true
		 LEFT JOIN aggregate_user au ON au.user_id = s.user_id
		 WHERE s.save_item_id = @trackId AND s.save_type = 'track'
		   AND s.is_delete = false AND s.is_current = true
		   AND ` + relatedFanOKSQL + `
		 ORDER BY s.user_id DESC LIMIT 150)
		UNION
		(SELECT r.user_id, ` + relatedFanWeightSQL + ` AS w
		 FROM reposts r
		 JOIN users u ON u.user_id = r.user_id AND u.is_current = true
		 LEFT JOIN aggregate_user au ON au.user_id = r.user_id
		 WHERE r.repost_item_id = @trackId AND r.repost_type = 'track'
		   AND r.is_delete = false AND r.is_current = true
		   AND ` + relatedFanOKSQL + `
		 ORDER BY r.user_id DESC LIMIT 50)
	),
	-- How many of each fan's latest follows signed up in each week.
	fan_follow_weeks AS (
		SELECT f.user_id,
		       FLOOR(EXTRACT(EPOCH FROM fu.created_at) / 604800)::bigint AS wk,
		       COUNT(*) AS n
		FROM seed_fans_sampled f
		CROSS JOIN LATERAL (
			SELECT fo.followee_user_id FROM follows fo
			WHERE fo.follower_user_id = f.user_id
			  AND fo.is_current = true AND fo.is_delete = false
			ORDER BY fo.created_at DESC
			LIMIT @maxFollowsRead
		) fo
		JOIN users fu ON fu.user_id = fo.followee_user_id AND fu.is_current = true
		GROUP BY f.user_id, wk
	),
	-- Fans whose follows are mostly one signup cohort (see
	-- relatedTracksRingCohortShare).
	ring_fans AS (
		SELECT a.user_id
		FROM fan_follow_weeks a
		JOIN (SELECT user_id, SUM(n) AS total FROM fan_follow_weeks GROUP BY user_id) t
		  ON t.user_id = a.user_id
		JOIN fan_follow_weeks b
		  ON b.user_id = a.user_id AND b.wk >= a.wk AND b.wk < a.wk + @ringCohortWeeks
		WHERE t.total >= @ringMinFollows
		GROUP BY a.user_id, a.wk, t.total
		HAVING SUM(b.n)::float / t.total >= @ringCohortShare::float
	),
	seed_fans AS (
		SELECT f.user_id, f.w
		FROM seed_fans_sampled f
		WHERE f.user_id NOT IN (SELECT user_id FROM ring_fans)
	),
	co_engaged AS (
		-- The lateral UNION gives each fan one row per track, so COUNT(*)
		-- counts distinct fans.
		SELECT e.track_id, COUNT(*) AS n, SUM(f.w) AS weight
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
		HAVING COUNT(*) >= 2
	),
	cand_co_saved AS (
		SELECT ce.track_id,
		       1 AS prio,
		       ce.weight
		         / SQRT(GREATEST(COALESCE(at.save_count, 0) + COALESCE(at.repost_count, 0), ce.n)::float)
		         * CASE WHEN ct.genre = seed.genre THEN @sameGenreBoost::float ELSE 1 END AS score
		FROM co_engaged ce
		CROSS JOIN seed
		-- Save farms co-save each other's fresh uploads; a play floor keeps
		-- those out.
		JOIN aggregate_plays ap ON ap.play_item_id = ce.track_id AND ap.count >= 50
		LEFT JOIN aggregate_track at ON at.track_id = ce.track_id
		LEFT JOIN tracks ct ON ct.track_id = ce.track_id AND ct.is_current = true
		-- Rings save and repost each other's uploads far more than anyone
		-- listens to them.
		WHERE COALESCE(at.save_count, 0) + COALESCE(at.repost_count, 0) < @maxEngagementUnchecked
		   OR COALESCE(at.save_count, 0) + COALESCE(at.repost_count, 0) <= ap.count * @maxEngagementPerPlay::float
	),
	-- The best co-saved picks get the same bot checks trending uses: owner
	-- in good standing, enough engagement from established accounts, and
	-- no ring of accounts engaging the same tracks (see botfilter).
	co_judged AS (
		SELECT cs.track_id, t.owner_id
		FROM cand_co_saved cs
		JOIN tracks t ON t.track_id = cs.track_id AND t.is_current = true
		ORDER BY cs.score DESC, cs.track_id DESC
		LIMIT @maxJudged
	),
	co_engagement AS (` + botfilter.EngagementSQL("co_judged") + `),
	co_coordinated AS (` + botfilter.CoordinatedSQL("co_judged") + `),
	cand_co_saved_ok AS (
		SELECT cs.*
		FROM cand_co_saved cs
		JOIN co_judged cj ON cj.track_id = cs.track_id
		LEFT JOIN aggregate_user oau ON oau.user_id = cj.owner_id
		LEFT JOIN co_engagement eng ON eng.track_id = cs.track_id
		WHERE ` + botfilter.OwnerOKSQL("oau") + `
		  AND ` + botfilter.EngagementOKSQL("eng") + `
		  AND cs.track_id NOT IN (SELECT track_id FROM co_coordinated)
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
			SELECT * FROM cand_co_saved_ok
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

	now := time.Now()
	args := botfilter.Args(now, now.AddDate(0, 0, -relatedTracksEngagedDays))
	for k, v := range map[string]any{
		"trackId":                trackId,
		"exclusions":             exclusions,
		"myId":                   myId,
		"authedWallet":           authedWallet,
		"maxPerArtist":           relatedTracksMaxPerArtist,
		"maxFanEngagements":      relatedTracksMaxFanEngagements,
		"sameGenreBoost":         relatedTracksSameGenreBoost,
		"maxEngagementUnchecked": relatedTracksMaxEngagementUnchecked,
		"maxEngagementPerPlay":   relatedTracksMaxEngagementPerPlay,
		"maxJudged":              relatedTracksMaxJudged,
		"ringMinFollows":         relatedTracksRingMinFollows,
		"ringCohortShare":        relatedTracksRingCohortShare,
		"ringCohortWeeks":        relatedTracksRingCohortWeeks,
		"maxFollowsRead":         relatedTracksMaxFollowsRead,
		"limit":                  params.Limit,
		"offset":                 params.Offset,
	} {
		args[k] = v
	}

	rows, err := app.pool.Query(c.Context(), sql, args)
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
