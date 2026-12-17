package api

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"api.audius.co/api/dbv1"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
)

type GetUsersFeedForYouParams struct {
	Limit        int `query:"limit" default:"25" validate:"min=1,max=100"`
	Offset       int `query:"offset" default:"0" validate:"min=0,max=200"`
	MaxPerArtist int `query:"max_per_artist" default:"3" validate:"min=1,max=10"`
	// Genres the user picked at signup. Only used while the user has
	// too little listening history to personalize from.
	Genres []string `query:"genre" validate:"max=10"`
}

// coldStartPlayThreshold is the number of plays below which a user is
// treated as new: their own genre mix is too thin to trust, so the feed
// leans on signup genres and spreads across genres instead.
const coldStartPlayThreshold = 10

// forYouEntry is one item of a user's ranked For You pool, kept small so
// the pool can be cached between pages.
type forYouEntry struct {
	IsTrack   bool
	EntityID  int32
	CreatedAt time.Time
}

// forYouCacheTTL bounds how long a ranked pool is reused. Loading more of
// the feed reads the next slice of the same pool instead of re-running the
// whole ranking query, and pages stay consistent with each other.
const forYouCacheTTL = 3 * time.Minute

func forYouCacheKey(params GetUsersFeedForYouParams, userId, scheduledOwnerId int32, authedWallet string) string {
	return fmt.Sprintf("%d:%d:%s:%d:%s",
		userId, scheduledOwnerId, strings.ToLower(authedWallet),
		params.MaxPerArtist, strings.Join(params.Genres, ","))
}

// v1FeedForYou returns a personalized "For You" feed for the user
// identified in the path. The response is a heterogenous list of
// tracks and playlists/albums (`{type, timestamp, item}` items),
// mirroring the chronological /v1/users/{id}/feed shape so clients can
// render both in a single ranked list.
//
// Modeled on Twitter's open-sourced 2023 algorithm (the-algorithm-ml).
// The shape of the pipeline is candidate-retrieval → ranking →
// filtering+diversity, the same three-stage pattern Twitter uses on top
// of a learned "heavy ranker." Audius doesn't yet have a trained ranker,
// so the heavy ranker is approximated by a hand-tuned linear blend
// below; the candidate retrieval / diversity passes carry over directly
// so a learned model can drop in later.
//
//  1. CANDIDATE RETRIEVAL — six sources, three per entity type, each
//     capped:
//     - cand_in_network_track       — tracks uploaded in the last 14 days
//     by users I follow. Capped at 200.
//     - cand_in_network_repost_track — tracks reposted in the last 14
//     days by users I follow (~300 read in total, 20+ per follow), most-reposted
//     first. Capped at 150. Recency counts from the latest repost.
//     - cand_trending_track         — top week-trending tracks
//     (track_trending_scores). Mirrors GET /tracks/trending. Capped at 100.
//     - cand_underground_track      — week-trending tracks whose owner has
//     < 1500 follower & following count
//     (mirrors GET /tracks/trending/underground). Capped at 50.
//     - cand_in_network_playlist    — playlists/albums created in the last
//     14 days by users I follow. Capped at 30.
//     - cand_trending_playlist      — top week-trending playlists/albums
//     (playlist_trending_scores). Mirrors GET /playlists/trending.
//     Capped at 30.
//     - cand_underground_playlist   — week-trending playlists/albums whose
//     owner has < 1500 follower & following count. Capped at 15.
//     - cand_genre_sample_track     — top 3 trending tracks from each
//     app genre (10 from genres passed as ?genre=), last 30 days and
//     50+ plays only.
//     - cand_co_saved_track         — tracks saved by at least two people
//     who also saved my saved, reposted or recently played tracks,
//     50+ plays, last 180 days. Capped at 100.
//
// Per-source caps are smaller for playlists because they're heavier
// objects to hydrate downstream and rarer in the index — flooding the
// pool with them would crowd out tracks under the shared per-artist cap.
//
// 2. RANKING — three light signals combined linearly, then scaled by a
// content-type weight that keeps the feed track-forward:
//
//	recency_score    = exp(-ln(2) * age_hours / 48)
//	                   // 48h half-life: 48h-old → 0.5, 96h → 0.25
//	engagement_score = ln(1 + 3*saves + 2*reposts + 1*plays) / 12
//	                   // saves > reposts > plays, log-compressed.
//	                   // plays = 0 for playlists (no native play counter).
//	social_boost     = 1.0 + min(my_affinity_with_owner / 4, 1)
//	                   // up to ~2x for owners I already engage with often.
//	                   // Affinity is built from saves+reposts of both
//	                   // tracks AND playlists, plus plays of tracks.
//	source_weight    = {in_network: 1.20, in_network_repost: 1.15,
//	                    co_saved: 1.10,
//	                    trending: 1.00, underground: 0.95,
//	                    genre_sample: 0.90}
//	content_type_weight = {track: 1.00, playlist/album: 0.60}
//	                   // collections stay in the feed but rank below
//	                   // comparably-scored tracks, targeting roughly one
//	                   // collection per 5-6 tracks.
//	repeat_penalty   = {played in last 7d: 0.25, played in last 14d: 0.50,
//	                    unplayed: 1.00}
//	                   // tracks the user already heard recently stay in
//	                   // the feed but rank below fresh content. Playlists
//	                   // always get 1.00 (no per-user playlist play data).
//	genre_affinity   = 0.85 + 0.45 * min(genre_share / 0.30, 1)
//	                   // genre_share is the fraction of my recent plays
//	                   // in the track's genre: a genre at >= 30% of my
//	                   // listening gets the full 1.30x, genres I never
//	                   // play get 0.85x. Neutral 1.00 for playlists,
//	                   // genre-less tracks, and users with fewer than
//	                   // 10 plays.
//
//	final_score = (0.55 * recency_score + 0.45 * engagement_score)
//	              // 0.25 / 0.75 for users with fewer than 10 plays:
//	              // a new user should see proven tracks before brand
//	              // new ones
//	              * social_boost * source_weight * content_type_weight
//	              * repeat_penalty * genre_affinity
//
// 3. FILTERS — applied once after the union to keep the candidate set
// cheap:
//   - Track liveness: is_delete / is_unlisted / is_available / stem_of
//   - Playlist liveness: is_delete / is_private
//   - Owner liveness: users.is_deactivated / is_available
//   - access_authorities (tracks only): caller's wallet must be on the
//     list, else ungated only (matches the v1_users_feed authed-wallet
//     pattern). Playlists don't carry access_authorities.
//   - already-saved by the path-param user (don't resurface, both
//     track and playlist saves)
//   - the path-param user's own uploads/playlists
//
// 4. DIVERSITY — shared owner-cap of N items per owner across BOTH
// types via row_number() (configurable via max_per_artist; default 3),
// then a Go-side greedy pass that, when the next item shares an owner
// with the previously emitted one, prefers the next different-owner
// candidate within a 5-position lookahead. "Consecutive same-artist
// penalty" without paying for a second ranker.
//
// COLD START — users with fewer than 10 plays get two extra steps in Go:
// tracks in the genres passed as ?genre= (picked at signup) get 1.30x,
// and the diversity pass also avoids repeating a genre family (all
// electronic subgenres count as one) from the previous two items,
// searching the whole pool. The first page then samples across genres so
// later engagement has something to learn from.
//
// PERFORMANCE NOTES: follow_set, the affinity sub-selects, and the
// affinity join itself are all bounded — old engagement is weak signal
// of current taste and unbounded scans are what previously took the
// endpoint over the Cloudflare upstream limit for power users
// (see PRs #805 and #806). The track trending sources use the
// (type, version, time_range, score) index on track_trending_scores.
//
// PAGINATION is offset/limit applied on the diversity-ordered list. The
// list is cached per user for forYouCacheTTL, so later pages are slices of
// the same list the first page came from.
//
// Path:
//   - id (required): the user being personalized for. Resolved by
//     requireUserIdMiddleware; the handler returns the 400 from that
//     middleware on an invalid hash id.
//
// Query params:
//   - limit          (default 25, max 100)
//   - offset         (default 0,  max 200)
//   - max_per_artist (default 3,  max 10) — owner cap per page,
//     shared across tracks + playlists.
//   - user_id        (optional): the caller's id. Independent of the
//     path id — used to populate has_current_user_reposted and similar
//     viewer-relative fields on the returned items. Same role it plays
//     on every other /v1/users/{id}/... endpoint. The auth middleware
//     treats this as advisory rather than authoritative on this route.
func (app *ApiServer) v1FeedForYou(c *fiber.Ctx) error {
	var params = GetUsersFeedForYouParams{}
	if err := app.ParseAndValidateQueryParams(c, &params); err != nil {
		return err
	}
	// Signup stores electronic subgenres as "Electronic - Techno"; tracks
	// store "Techno".
	genres := make([]string, 0, len(params.Genres))
	for _, g := range params.Genres {
		genres = append(genres, strings.TrimPrefix(g, "Electronic - "))
	}
	params.Genres = genres

	userId := app.getUserId(c)
	myId := app.getMyId(c)
	authedWallet := app.tryGetAuthedWallet(c)

	scheduledOwnerId := app.feedScheduledOwnerID(c)
	cacheKey := forYouCacheKey(params, userId, scheduledOwnerId, authedWallet)
	ordered, ok := app.forYouCache.Get(cacheKey)
	if !ok {
		var err error
		ordered, err = app.rankForYou(c, params, userId, scheduledOwnerId, authedWallet)
		if err != nil {
			return err
		}
		app.forYouCache.Set(cacheKey, ordered)
	}

	start := params.Offset
	if start > len(ordered) {
		start = len(ordered)
	}
	end := start + params.Limit
	if end > len(ordered) {
		end = len(ordered)
	}
	page := ordered[start:end]

	trackIds := []int32{}
	playlistIds := []int32{}
	for _, r := range page {
		if r.IsTrack {
			trackIds = append(trackIds, r.EntityID)
		} else {
			playlistIds = append(playlistIds, r.EntityID)
		}
	}

	loaded, err := app.queries.Parallel(c.Context(), dbv1.ParallelParams{
		TrackIds:     trackIds,
		PlaylistIds:  playlistIds,
		MyID:         myId,
		AuthedWallet: authedWallet,
	})
	if err != nil {
		return err
	}

	type FeedItem struct {
		EntityType string    `json:"type"`
		CreatedAt  time.Time `json:"timestamp"`
		Item       any       `json:"item"`
	}

	items := make([]FeedItem, 0, len(page))
	for _, r := range page {
		if r.IsTrack {
			if t, ok := loaded.TrackMap[r.EntityID]; ok {
				items = append(items, FeedItem{
					EntityType: "track",
					CreatedAt:  r.CreatedAt,
					Item:       t,
				})
			}
		} else {
			if p, ok := loaded.PlaylistMap[r.EntityID]; ok {
				items = append(items, FeedItem{
					EntityType: "playlist",
					CreatedAt:  r.CreatedAt,
					Item:       p,
				})
			}
		}
	}

	return c.JSON(fiber.Map{
		"data": items,
	})
}

// rankForYou runs the candidate query, ranking and diversity passes and
// returns the whole ordered pool, which v1FeedForYou pages through.
func (app *ApiServer) rankForYou(c *fiber.Ctx, params GetUsersFeedForYouParams, userId, scheduledOwnerId int32, authedWallet string) ([]forYouEntry, error) {
	// Pull a candidate pool larger than the page size so the diversity
	// cap and the consecutive-same-artist pass have headroom to reorder.
	const candidatePoolSize = 300

	sql := `
	WITH
	-- Cap to the 500 most-recently-followed users. A power user with
	-- thousands of follows pulls a huge hash table here that then has to
	-- join against every recent upload to find in-network candidates,
	-- so the planner can stall. Recent follows are a better signal of
	-- current taste anyway.
	follow_set AS (
		SELECT followee_user_id AS user_id
		FROM follows
		WHERE follower_user_id = @userId
		  AND is_current = true
		  AND is_delete = false
		ORDER BY created_at DESC
		LIMIT 500
	),
	my_saved_tracks AS (
		SELECT save_item_id AS track_id
		FROM saves
		WHERE user_id = @userId
		  AND save_type = 'track'
		  AND is_current = true
		  AND is_delete = false
	),
	my_saved_playlists AS (
		SELECT save_item_id AS playlist_id
		FROM saves
		WHERE user_id = @userId
		  AND save_type IN ('playlist', 'album')
		  AND is_current = true
		  AND is_delete = false
	),
	-- Tracks I've played in the last 14 days, with the most recent play
	-- time. Used for the repeat_penalty multiplier so already-heard
	-- tracks rank below fresh content without being filtered out.
	--
	-- Bounded the same way as the affinity play sub-select: a heavy
	-- listener can have hundreds of thousands of play rows, so scan only
	-- the most recent slice before applying the 14-day window.
	--
	-- Every play sub-select orders by the hour first so Postgres can walk
	-- ix_plays_user_hour backwards and stop after the LIMIT. plays has no
	-- (user_id, created_at) index, so ORDER BY created_at alone makes the
	-- planner either sort the user's whole history or walk the global
	-- created_at index until it finds enough of this user's plays, which
	-- for a listener who has gone quiet means millions of rows. The hour
	-- is a prefix of created_at's order, so the rows returned are the same.
	my_recent_plays AS (
		SELECT track_id, MAX(created_at) AS last_played_at
		FROM (
			SELECT play_item_id AS track_id, created_at
			FROM plays
			WHERE user_id = @userId
			ORDER BY date_trunc('hour', created_at) DESC, created_at DESC
			LIMIT 2000
		) p
		WHERE created_at >= NOW() - INTERVAL '14 days'
		GROUP BY track_id
	),
	-- Genre mix of my recent listening: share = fraction of my recent
	-- plays that landed in each genre. Feeds the genre_affinity
	-- multiplier so tracks in genres I play often rank higher and
	-- genres I never touch rank slightly lower.
	--
	-- Bounded like the other play sub-selects: only the most recent
	-- slice of plays is scanned, so a heavy listener can't pull this
	-- CTE wide.
	my_genre_affinity AS (
		SELECT t.genre,
		       COUNT(*)::double precision / SUM(COUNT(*)) OVER () AS share
		FROM (
			SELECT play_item_id AS track_id
			FROM plays
			WHERE user_id = @userId
			ORDER BY date_trunc('hour', created_at) DESC, created_at DESC
			LIMIT 1000
		) p
		JOIN tracks t ON t.track_id = p.track_id
		WHERE t.genre IS NOT NULL AND t.genre <> ''
		GROUP BY t.genre
	),
	-- Per-owner engagement strength: saves+reposts of any of their
	-- tracks/playlists by me, plus plays of their tracks. Used for the
	-- social_boost multiplier.
	--
	-- Each sub-select is bounded by recency: a heavy listener can have
	-- hundreds of thousands of play rows, and the unbounded union forces
	-- a full scan on every request. The inner joins are further
	-- restricted to entities created in the last 90 days so old uploads
	-- can't pull this CTE wide. Old engagement is a weak signal of
	-- current taste anyway.
	my_artist_affinity AS (
		SELECT owner_id AS artist_id,
		       LN(1 + COUNT(*)) AS affinity
		FROM (
			SELECT t.owner_id
			FROM (
				SELECT save_item_id AS track_id FROM saves
				WHERE user_id = @userId AND save_type = 'track'
				  AND is_current = true AND is_delete = false
				ORDER BY created_at DESC
				LIMIT 200
			) s
			JOIN tracks t ON t.track_id = s.track_id
			            AND t.created_at >= NOW() - INTERVAL '90 days'

			UNION ALL

			SELECT t.owner_id
			FROM (
				SELECT repost_item_id AS track_id FROM reposts
				WHERE user_id = @userId AND repost_type = 'track'
				  AND is_current = true AND is_delete = false
				ORDER BY created_at DESC
				LIMIT 200
			) r
			JOIN tracks t ON t.track_id = r.track_id
			            AND t.created_at >= NOW() - INTERVAL '90 days'

			UNION ALL

			SELECT t.owner_id
			FROM (
				SELECT play_item_id AS track_id FROM plays
				WHERE user_id = @userId
				ORDER BY date_trunc('hour', created_at) DESC, created_at DESC
				LIMIT 500
			) p
			JOIN tracks t ON t.track_id = p.track_id
			            AND t.created_at >= NOW() - INTERVAL '90 days'

			UNION ALL

			SELECT pl.playlist_owner_id AS owner_id
			FROM (
				SELECT save_item_id AS playlist_id FROM saves
				WHERE user_id = @userId AND save_type IN ('playlist', 'album')
				  AND is_current = true AND is_delete = false
				ORDER BY created_at DESC
				LIMIT 200
			) sp
			JOIN playlists pl ON pl.playlist_id = sp.playlist_id
			               AND pl.created_at >= NOW() - INTERVAL '90 days'

			UNION ALL

			SELECT pl.playlist_owner_id AS owner_id
			FROM (
				SELECT repost_item_id AS playlist_id FROM reposts
				WHERE user_id = @userId AND repost_type IN ('playlist', 'album')
				  AND is_current = true AND is_delete = false
				ORDER BY created_at DESC
				LIMIT 200
			) rp
			JOIN playlists pl ON pl.playlist_id = rp.playlist_id
			               AND pl.created_at >= NOW() - INTERVAL '90 days'
		) eng
		GROUP BY owner_id
	),
	-- Source 1a: in-network (followed-creator) recent track uploads.
	cand_in_network_track AS (
		SELECT t.track_id AS entity_id,
		       'track'::text AS entity_type,
		       'in_network'::text AS source
		FROM tracks t
		JOIN follow_set f ON f.user_id = t.owner_id
		WHERE t.is_current = true
		  AND t.is_delete = false
		  AND (t.is_unlisted = false
		       OR (t.owner_id = @scheduledOwnerId AND t.is_scheduled_release = true AND t.release_date > NOW()))
		  AND (t.is_scheduled_release IS NOT TRUE OR t.release_date <= NOW() OR t.owner_id = @scheduledOwnerId)
		  AND t.is_available = true
		  AND t.stem_of IS NULL
		  AND t.created_at >= NOW() - INTERVAL '14 days'
		ORDER BY t.created_at DESC
		LIMIT 200
	),
	-- Source 1c: tracks reposted in the last 14 days by people I follow.
	-- Every account auto-follows Audius, which reposts a steady stream of
	-- picks, so this gives new users a curated seed. Tracks reposted by
	-- several follows rank first. Reads at most ~300 reposts in total
	-- (at least 20 per follow) from the (user_id, created_at) index, so
	-- someone following only Audius gets its whole 14 days.
	cand_in_network_repost_track AS (
		SELECT rr.track_id AS entity_id,
		       'track'::text AS entity_type,
		       'in_network_repost'::text AS source,
		       rr.reposted_at
		FROM (
			SELECT r.repost_item_id AS track_id,
			       MAX(r.created_at) AS reposted_at,
			       COUNT(*) AS n
			FROM follow_set f
			CROSS JOIN LATERAL (
				SELECT repost_item_id, created_at
				FROM reposts
				WHERE user_id = f.user_id
				  AND repost_type = 'track'
				  AND is_delete = false
				  AND is_current = true
				  AND created_at >= NOW() - INTERVAL '14 days'
				ORDER BY created_at DESC
				LIMIT (SELECT GREATEST(20, 300 / GREATEST(COUNT(*), 1)) FROM follow_set)
			) r
			GROUP BY r.repost_item_id
		) rr
		ORDER BY rr.n DESC, rr.reposted_at DESC, rr.track_id DESC
		LIMIT 150
	),
	-- Source 2a: weekly trending tracks.
	--
	-- No genre predicate: rows with a genre are the live trending list, and
	-- rows with a null/empty genre are years-old leftovers. Matches
	-- GET /tracks/trending.
	cand_trending_track AS (
		SELECT tts.track_id AS entity_id,
		       'track'::text AS entity_type,
		       'trending'::text AS source
		FROM track_trending_scores tts
		JOIN tracks t ON t.track_id = tts.track_id
		            AND t.is_current = true
		            AND t.is_delete = false
		            AND (t.is_unlisted = false
		                 OR (t.owner_id = @scheduledOwnerId AND t.is_scheduled_release = true AND t.release_date > NOW()))
		            AND (t.is_scheduled_release IS NOT TRUE OR t.release_date <= NOW() OR t.owner_id = @scheduledOwnerId)
		            AND t.is_available = true
		WHERE tts.type = 'TRACKS'
		  AND tts.version = 'pnagD'
		  AND tts.time_range = 'week'
		ORDER BY tts.score DESC, tts.track_id DESC
		LIMIT 100
	),
	-- Source 3a: underground trending tracks (sub-1500 follower & following artists).
	cand_underground_track AS (
		SELECT tts.track_id AS entity_id,
		       'track'::text AS entity_type,
		       'underground'::text AS source
		FROM track_trending_scores tts
		JOIN tracks t ON t.track_id = tts.track_id
		            AND t.is_current = true
		            AND t.is_delete = false
		            AND (t.is_unlisted = false
		                 OR (t.owner_id = @scheduledOwnerId AND t.is_scheduled_release = true AND t.release_date > NOW()))
		            AND (t.is_scheduled_release IS NOT TRUE OR t.release_date <= NOW() OR t.owner_id = @scheduledOwnerId)
		            AND t.is_available = true
		JOIN aggregate_user au ON au.user_id = t.owner_id
		WHERE tts.type = 'TRACKS'
		  AND tts.version = 'pnagD'
		  AND tts.time_range = 'week'
		  AND au.follower_count < 1500
		  AND au.following_count < 1500
		ORDER BY tts.score DESC, tts.track_id DESC
		LIMIT 50
	),
	-- Source 4a: a few top trending tracks from every genre, plus more
	-- from the genres picked at signup. Without this, a new user's feed
	-- is whatever genre dominates trending that week. Only the genres the
	-- apps offer are sampled (free-text genres are mostly one-off
	-- uploads), and only tracks with some plays, since this is a new
	-- user's first impression.
	-- Take the top of trending by index first, then look up each track.
	-- Joining aggregate_plays before the LIMIT makes the planner scan
	-- both tables (~600ms in production).
	trending_top AS MATERIALIZED (
		SELECT tts.track_id, tts.score
		FROM track_trending_scores tts
		WHERE tts.type = 'TRACKS'
		  AND tts.version = 'pnagD'
		  AND tts.time_range = 'week'
		ORDER BY tts.score DESC, tts.track_id DESC
		LIMIT 1000
	),
	trending_recent AS (
		SELECT tt.track_id, tt.score, t.genre
		FROM trending_top tt
		JOIN tracks t ON t.track_id = tt.track_id
		            AND t.is_current = true
		            AND t.is_delete = false
		            AND t.is_unlisted = false
		            AND (t.is_scheduled_release IS NOT TRUE OR t.release_date <= NOW())
		            AND t.is_available = true
		            AND t.created_at >= NOW() - INTERVAL '30 days'
		            AND t.genre IS NOT NULL
		            AND t.genre <> ''
		JOIN aggregate_plays ap ON ap.play_item_id = tt.track_id
		                       AND ap.count >= 50
	),
	cand_genre_sample_track AS (
		SELECT track_id AS entity_id,
		       'track'::text AS entity_type,
		       'genre_sample'::text AS source
		FROM (
			SELECT track_id, genre,
			       ROW_NUMBER() OVER (PARTITION BY lower(genre) ORDER BY score DESC, track_id DESC) AS rn
			FROM trending_recent
			WHERE genre = ANY(@sampleGenres::text[])
			   OR genre = ANY(@genres::text[])
		) s
		WHERE rn <= CASE WHEN genre = ANY(@genres::text[]) THEN 10 ELSE 3 END
	),
	-- Source 5a: tracks saved by people who saved, reposted or recently
	-- played the same tracks I did. This is the only source that grows
	-- with my engagement rather than with my follows.
	--
	-- Bounded at every step: 35 seed tracks, 25 co-savers per seed
	-- (ordered by user_id, which is effectively random, to sample rather
	-- than take the oldest), 25 recent saves per co-saver.
	seed_tracks AS (
		(SELECT save_item_id AS track_id FROM saves
		 WHERE user_id = @userId AND save_type = 'track' AND is_delete = false
		 ORDER BY created_at DESC LIMIT 15)
		UNION
		(SELECT repost_item_id FROM reposts
		 WHERE user_id = @userId AND repost_type = 'track' AND is_delete = false
		 ORDER BY created_at DESC LIMIT 10)
		UNION
		(SELECT track_id FROM my_recent_plays ORDER BY last_played_at DESC LIMIT 10)
	),
	co_savers AS (
		SELECT DISTINCT cs.user_id
		FROM seed_tracks st
		CROSS JOIN LATERAL (
			SELECT s.user_id FROM saves s
			WHERE s.save_item_id = st.track_id
			  AND s.save_type = 'track'
			  AND s.is_delete = false
			  AND s.is_current = true
			  AND s.user_id <> @userId
			ORDER BY s.user_id DESC
			LIMIT 25
		) cs
	),
	cand_co_saved_track AS (
		SELECT cs.track_id AS entity_id,
		       'track'::text AS entity_type,
		       'co_saved'::text AS source
		FROM (
			SELECT s.save_item_id AS track_id, COUNT(*) AS n
			FROM co_savers c
			CROSS JOIN LATERAL (
				SELECT save_item_id FROM saves
				WHERE user_id = c.user_id AND save_type = 'track' AND is_delete = false
				ORDER BY created_at DESC
				LIMIT 25
			) s
			WHERE s.save_item_id NOT IN (SELECT track_id FROM seed_tracks)
			GROUP BY s.save_item_id
			HAVING COUNT(*) >= 2
		) cs
		JOIN tracks t ON t.track_id = cs.track_id
		            AND t.is_current = true
		            AND t.created_at >= NOW() - INTERVAL '180 days'
		-- Save farms co-save each other's fresh uploads; a play floor
		-- keeps those out.
		JOIN aggregate_plays ap ON ap.play_item_id = cs.track_id
		                       AND ap.count >= 50
		ORDER BY cs.n DESC, cs.track_id DESC
		LIMIT 100
	),
	my_play_count AS (
		SELECT COUNT(*) AS n
		FROM (SELECT 1 FROM plays WHERE user_id = @userId LIMIT @coldStartPlays) p
	),
	-- Source 1b: in-network recent playlist/album creations.
	cand_in_network_playlist AS (
		SELECT p.playlist_id AS entity_id,
		       'playlist'::text AS entity_type,
		       'in_network'::text AS source
		FROM playlists p
		JOIN follow_set f ON f.user_id = p.playlist_owner_id
		WHERE p.is_current = true
		  AND p.is_delete = false
		  AND (p.is_private = false
		       OR (p.playlist_owner_id = @scheduledOwnerId AND p.is_scheduled_release = true AND p.release_date > NOW()))
		  AND (p.is_scheduled_release IS NOT TRUE OR p.release_date <= NOW() OR p.playlist_owner_id = @scheduledOwnerId)
		  AND p.created_at >= NOW() - INTERVAL '14 days'
		ORDER BY p.created_at DESC
		LIMIT 30
	),
	-- Source 2b: weekly trending playlists/albums.
	cand_trending_playlist AS (
		SELECT pts.playlist_id AS entity_id,
		       'playlist'::text AS entity_type,
		       'trending'::text AS source
		FROM playlist_trending_scores pts
		JOIN playlists p ON p.playlist_id = pts.playlist_id
		            AND p.is_current = true
		            AND p.is_delete = false
		            AND (p.is_private = false
		                 OR (p.playlist_owner_id = @scheduledOwnerId AND p.is_scheduled_release = true AND p.release_date > NOW()))
		            AND (p.is_scheduled_release IS NOT TRUE OR p.release_date <= NOW() OR p.playlist_owner_id = @scheduledOwnerId)
		WHERE pts.type = 'PLAYLISTS'
		  AND pts.version = 'pnagD'
		  AND pts.time_range = 'week'
		ORDER BY pts.score DESC, pts.playlist_id DESC
		LIMIT 30
	),
	-- Source 3b: underground trending playlists/albums.
	cand_underground_playlist AS (
		SELECT pts.playlist_id AS entity_id,
		       'playlist'::text AS entity_type,
		       'underground'::text AS source
		FROM playlist_trending_scores pts
		JOIN playlists p ON p.playlist_id = pts.playlist_id
		            AND p.is_current = true
		            AND p.is_delete = false
		            AND (p.is_private = false
		                 OR (p.playlist_owner_id = @scheduledOwnerId AND p.is_scheduled_release = true AND p.release_date > NOW()))
		            AND (p.is_scheduled_release IS NOT TRUE OR p.release_date <= NOW() OR p.playlist_owner_id = @scheduledOwnerId)
		JOIN aggregate_user au ON au.user_id = p.playlist_owner_id
		WHERE pts.type = 'PLAYLISTS'
		  AND pts.version = 'pnagD'
		  AND pts.time_range = 'week'
		  AND au.follower_count < 1500
		  AND au.following_count < 1500
		ORDER BY pts.score DESC, pts.playlist_id DESC
		LIMIT 15
	),
	-- One row per (entity_type, entity_id). DISTINCT ON keeps the
	-- strongest (lowest-prio) source so an in-network item that's also
	-- trending keeps the in_network weight rather than the lower
	-- trending weight.
	candidates AS (
		SELECT DISTINCT ON (entity_type, entity_id)
		       entity_type, entity_id, source
		FROM (
			SELECT entity_type, entity_id, source, 1 AS prio FROM cand_in_network_track
			UNION ALL
			SELECT entity_type, entity_id, source, 2 AS prio FROM cand_in_network_repost_track
			UNION ALL
			SELECT entity_type, entity_id, source, 3 AS prio FROM cand_co_saved_track
			UNION ALL
			SELECT entity_type, entity_id, source, 4 AS prio FROM cand_trending_track
			UNION ALL
			SELECT entity_type, entity_id, source, 5 AS prio FROM cand_underground_track
			UNION ALL
			SELECT entity_type, entity_id, source, 6 AS prio FROM cand_genre_sample_track
			UNION ALL
			SELECT entity_type, entity_id, source, 1 AS prio FROM cand_in_network_playlist
			UNION ALL
			SELECT entity_type, entity_id, source, 2 AS prio FROM cand_trending_playlist
			UNION ALL
			SELECT entity_type, entity_id, source, 3 AS prio FROM cand_underground_playlist
		) u
		ORDER BY entity_type, entity_id, prio
	),
	filtered_tracks AS (
		SELECT
			'track'::text                AS entity_type,
			c.entity_id                  AS entity_id,
			t.owner_id                   AS owner_id,
			t.created_at                 AS created_at,
			-- A repost makes an older track fresh again for this feed.
			GREATEST(t.created_at, COALESCE(nr.reposted_at, t.created_at))
			                             AS recency_at,
			c.source                     AS source,
			COALESCE(at.save_count, 0)   AS save_count,
			COALESCE(at.repost_count, 0) AS repost_count,
			COALESCE(ap.count, 0)        AS play_count,
			COALESCE(maa.affinity, 0)    AS affinity,
			mrp.last_played_at           AS last_played_at,
			t.genre                      AS genre,
			mga.share                    AS genre_share
		FROM candidates c
		JOIN tracks t ON t.track_id = c.entity_id
		JOIN users  u ON u.user_id  = t.owner_id
		LEFT JOIN aggregate_track at  ON at.track_id     = c.entity_id
		LEFT JOIN aggregate_plays ap  ON ap.play_item_id = c.entity_id
		LEFT JOIN my_artist_affinity maa ON maa.artist_id = t.owner_id
		LEFT JOIN my_recent_plays mrp ON mrp.track_id = c.entity_id
		LEFT JOIN my_genre_affinity mga ON mga.genre = t.genre
		LEFT JOIN cand_in_network_repost_track nr
		       ON nr.entity_id = c.entity_id AND c.source = 'in_network_repost'
		WHERE c.entity_type = 'track'
		  AND t.is_current   = true
		  AND t.is_delete    = false
		  AND (t.is_unlisted = false
		       OR (t.owner_id = @scheduledOwnerId AND t.is_scheduled_release = true AND t.release_date > NOW()))
		  AND (t.is_scheduled_release IS NOT TRUE OR t.release_date <= NOW() OR t.owner_id = @scheduledOwnerId)
		  AND t.is_available = true
		  AND t.stem_of IS NULL
		  AND u.is_current     = true
		  AND u.is_deactivated = false
		  AND u.is_available   = true
		  AND (t.access_authorities IS NULL
		       OR (COALESCE(@authed_wallet, '') <> ''
		           AND EXISTS (
		               SELECT 1 FROM unnest(t.access_authorities) aa
		               WHERE lower(aa) = lower(@authed_wallet)
		           )))
		  AND NOT EXISTS (
		      SELECT 1 FROM my_saved_tracks ms WHERE ms.track_id = c.entity_id
		  )
		  AND t.owner_id <> @userId
	),
	filtered_playlists AS (
		SELECT
			'playlist'::text             AS entity_type,
			c.entity_id                  AS entity_id,
			p.playlist_owner_id          AS owner_id,
			p.created_at                 AS created_at,
			p.created_at                 AS recency_at,
			c.source                     AS source,
			COALESCE(ap.save_count, 0)   AS save_count,
			COALESCE(ap.repost_count, 0) AS repost_count,
			0                            AS play_count,
			COALESCE(maa.affinity, 0)    AS affinity,
			NULL::timestamp              AS last_played_at,
			NULL::text                   AS genre,
			NULL::double precision       AS genre_share
		FROM candidates c
		JOIN playlists p ON p.playlist_id = c.entity_id
		JOIN users     u ON u.user_id     = p.playlist_owner_id
		LEFT JOIN aggregate_playlist ap   ON ap.playlist_id = c.entity_id
		LEFT JOIN my_artist_affinity maa  ON maa.artist_id  = p.playlist_owner_id
		WHERE c.entity_type = 'playlist'
		  AND p.is_current = true
		  AND p.is_delete  = false
		  AND (p.is_private = false
		       OR (p.playlist_owner_id = @scheduledOwnerId AND p.is_scheduled_release = true AND p.release_date > NOW()))
		  AND (p.is_scheduled_release IS NOT TRUE OR p.release_date <= NOW() OR p.playlist_owner_id = @scheduledOwnerId)
		  AND u.is_current     = true
		  AND u.is_deactivated = false
		  AND u.is_available   = true
		  AND NOT EXISTS (
		      SELECT 1 FROM my_saved_playlists ms WHERE ms.playlist_id = c.entity_id
		  )
		  AND p.playlist_owner_id <> @userId
	),
	filtered AS (
		SELECT entity_type, entity_id, owner_id, created_at, recency_at, source,
		       save_count, repost_count, play_count, affinity, last_played_at,
		       genre, genre_share
		FROM filtered_tracks
		UNION ALL
		SELECT entity_type, entity_id, owner_id, created_at, recency_at, source,
		       save_count, repost_count, play_count, affinity, last_played_at,
		       genre, genre_share
		FROM filtered_playlists
	),
	scored AS (
		SELECT
			f.entity_type,
			f.entity_id,
			f.owner_id,
			f.created_at,
			f.genre,
			EXP(GREATEST(
				-LN(2.0::double precision) * GREATEST(EXTRACT(EPOCH FROM (NOW() - f.recency_at))::double precision / 3600.0, 0.0) / 48.0,
				-700.0
			))
				AS recency_score,
			LN(1 + 3 * f.save_count + 2 * f.repost_count + f.play_count) / 12.0
				AS engagement_score,
			1.0 + LEAST(f.affinity / 4.0, 1.0) AS social_boost,
			CASE f.source
				WHEN 'in_network'        THEN 1.20
				WHEN 'in_network_repost' THEN 1.15
				WHEN 'co_saved'          THEN 1.10
				WHEN 'trending'          THEN 1.00
				WHEN 'underground'       THEN 0.95
				WHEN 'genre_sample'      THEN 0.90
				ELSE 1.00
			END AS source_weight,
			CASE f.entity_type
				WHEN 'track' THEN 1.00
				ELSE 0.60
			END AS content_type_weight,
			CASE
				WHEN f.last_played_at >= NOW() - INTERVAL '7 days'  THEN 0.25
				WHEN f.last_played_at >= NOW() - INTERVAL '14 days' THEN 0.50
				ELSE 1.00
			END AS repeat_penalty,
			CASE
				-- Playlists carry no single genre; genre-less tracks
				-- and cold-start users (no genre history at all) are
				-- neutral rather than penalized.
				WHEN f.entity_type <> 'track'           THEN 1.00
				WHEN f.genre IS NULL OR f.genre = ''    THEN 1.00
				WHEN (SELECT n FROM my_play_count) < @coldStartPlays THEN 1.00
				WHEN f.genre_share IS NULL              THEN 0.85
				ELSE 0.85 + 0.45 * LEAST(f.genre_share / 0.30, 1.0)
			END AS genre_affinity
		FROM filtered f
	),
	final_scored AS (
		SELECT
			entity_type,
			entity_id,
			owner_id,
			created_at,
			genre,
			CASE WHEN (SELECT n FROM my_play_count) < @coldStartPlays
				THEN 0.25 * recency_score + 0.75 * engagement_score
				ELSE 0.55 * recency_score + 0.45 * engagement_score
			END
				* social_boost * source_weight * content_type_weight
				* repeat_penalty * genre_affinity AS score
		FROM scored
	),
	capped AS (
		SELECT entity_type, entity_id, owner_id, created_at, genre, score,
		       ROW_NUMBER() OVER (PARTITION BY owner_id ORDER BY score DESC, entity_id DESC)
		         AS rn_artist
		FROM final_scored
	)
	SELECT entity_type, entity_id, owner_id, created_at,
	       COALESCE(genre, '') AS genre, score::double precision AS score,
	       (SELECT n FROM my_play_count)::int AS play_count
	FROM capped
	WHERE rn_artist <= @maxPerArtist
	ORDER BY score DESC, entity_id DESC
	LIMIT @poolSize
	`

	rows, err := app.pool.Query(c.Context(), sql, pgx.NamedArgs{
		"scheduledOwnerId": scheduledOwnerId,
		"userId":           userId,
		"poolSize":         candidatePoolSize,
		"maxPerArtist":     params.MaxPerArtist,
		"authed_wallet":    authedWallet,
		"genres":           params.Genres,
		"sampleGenres":     sampledGenres,
		"coldStartPlays":   coldStartPlayThreshold,
	})
	if err != nil {
		return nil, err
	}

	type ranked struct {
		EntityType string
		EntityID   int32
		OwnerID    int32
		CreatedAt  time.Time
		Genre      string
		Score      float64
		PlayCount  int32
	}
	pool, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ranked])
	if err != nil {
		return nil, err
	}

	coldStart := len(pool) > 0 && pool[0].PlayCount < coldStartPlayThreshold

	// New users: boost the genres they picked at signup, since there is
	// no listening history to read taste from yet.
	if coldStart && len(params.Genres) > 0 {
		wanted := map[string]bool{}
		for _, g := range params.Genres {
			wanted[genreFamily(g)] = true
		}
		for i := range pool {
			if pool[i].Genre != "" && wanted[genreFamily(pool[i].Genre)] {
				pool[i].Score *= 1.30
			}
		}
		sort.SliceStable(pool, func(i, j int) bool {
			if pool[i].Score != pool[j].Score {
				return pool[i].Score > pool[j].Score
			}
			return pool[i].EntityID > pool[j].EntityID
		})
	}

	// Greedy diversity pass: keep the global rank order, but if the next
	// item shares an owner with the one just emitted, prefer the next
	// different-owner candidate within a small lookahead. For new users,
	// also avoid repeating a genre family from the last two items so the
	// first page samples widely instead of being one genre deep.
	lookahead := 5
	recentGenres := 0
	if coldStart {
		// The top of trending is often one genre deep, so search the
		// whole pool for the next different genre.
		lookahead = len(pool)
		recentGenres = 2
	}
	ordered := make([]ranked, 0, len(pool))
	used := make([]bool, len(pool))
	var lastOwner int32 = -1
	var lastFamilies []string
	repeatsGenre := func(r ranked) bool {
		if r.Genre == "" {
			return false
		}
		f := genreFamily(r.Genre)
		for _, lf := range lastFamilies {
			if lf == f {
				return true
			}
		}
		return false
	}
	for n := 0; n < len(pool); n++ {
		best, ownerOnly := -1, -1
		first := -1
		for i := 0; i < len(pool) && i < n+lookahead+1; i++ {
			if used[i] {
				continue
			}
			if first == -1 {
				first = i
			}
			if pool[i].OwnerID == lastOwner {
				continue
			}
			if ownerOnly == -1 {
				ownerOnly = i
			}
			if !repeatsGenre(pool[i]) {
				best = i
				break
			}
		}
		pickIdx := best
		if pickIdx == -1 {
			pickIdx = ownerOnly
		}
		if pickIdx == -1 {
			pickIdx = first
		}
		if pickIdx == -1 {
			break
		}
		used[pickIdx] = true
		picked := pool[pickIdx]
		ordered = append(ordered, picked)
		lastOwner = picked.OwnerID
		if recentGenres > 0 && picked.Genre != "" {
			lastFamilies = append(lastFamilies, genreFamily(picked.Genre))
			if len(lastFamilies) > recentGenres {
				lastFamilies = lastFamilies[1:]
			}
		}
	}

	entries := make([]forYouEntry, len(ordered))
	for i, r := range ordered {
		entries[i] = forYouEntry{
			IsTrack:   r.EntityType == "track",
			EntityID:  r.EntityID,
			CreatedAt: r.CreatedAt,
		}
	}
	return entries, nil
}

// sampledGenres are the music genres the apps offer at upload (minus
// Podcasts, Audiobooks, Spoken Word, Comedy and Kids). The genre sampler
// only draws from these.
var sampledGenres = []string{
	"Electronic", "Rock", "Metal", "Alternative", "Hip-Hop/Rap",
	"Experimental", "Punk", "Folk", "Pop", "Ambient", "Soundtrack", "World",
	"Jazz", "Acoustic", "Funk", "R&B/Soul", "Devotional", "Classical",
	"Reggae", "Country", "Blues", "Latin", "Lo-Fi", "Hyperpop", "Dancehall",
	"Techno", "Trap", "House", "Tech House", "Deep House", "Disco", "Electro",
	"Jungle", "Progressive House", "Hardstyle", "Glitch Hop", "Trance",
	"Future Bass", "Future House", "Tropical House", "Downtempo",
	"Drum & Bass", "Dubstep", "Jersey Club", "Vaporwave", "Moombahton",
}

// electronicSubgenres are the genres the apps list under "Electronic - ".
// They count as one family when spreading a new user's feed across genres.
var electronicSubgenres = map[string]bool{
	"techno": true, "trap": true, "house": true, "tech house": true,
	"deep house": true, "disco": true, "electro": true, "jungle": true,
	"progressive house": true, "hardstyle": true, "glitch hop": true,
	"trance": true, "future bass": true, "future house": true,
	"tropical house": true, "downtempo": true, "drum & bass": true,
	"dubstep": true, "jersey club": true, "vaporwave": true,
	"moombahton": true,
}

func genreFamily(genre string) string {
	g := strings.ToLower(strings.TrimSpace(genre))
	g = strings.TrimPrefix(g, "electronic - ")
	if electronicSubgenres[g] {
		return "electronic"
	}
	return g
}
