// Package botfilter holds the rule that keeps botted tracks out of trending
// (jobs/index_trending.go) and Weekly Rotation (api/v1_users_weekly_rotation.go).
// Both apply the same definition, so it lives in one place.
//
// Botnets push a track with plays, saves and reposts from freshly made
// accounts. A real track with that much engagement gets plenty of it from
// older accounts too. So a track is botted when:
//   - its owner has a negative anti-abuse score (aggregate_user.score < 0,
//     the same "shadowbanned" line comments and notifications use), or
//   - it has at least MinEngagers saves and reposts and fewer than
//     MinEstablishedShare of them come from established accounts.
//
// An engager is established when their account was created at least
// EstablishedAccountDays before the reference time, is not deactivated, and
// has a non-negative anti-abuse score. Tracks below MinEngagers are not
// judged on engagement.
//
// The trending job also drops tracks whose engagement is coordinated: at
// least CoordinatedMinEngagers distinct engagers, of whom at least
// CoordinatedShare also engaged one other judged track by a different owner
// (see CoordinatedSQL). Weekly Rotation reads trending scores, so it
// inherits that rule without running it per request. The related-tracks
// endpoint runs all three rules on its "fans also saved" picks.
package botfilter

import (
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	EstablishedAccountDays = 30
	MinEngagers            = 20
	MinEstablishedShare    = 0.25

	CoordinatedMinEngagers = 150
	CoordinatedShare       = 0.95
)

// engagementRowsSQL returns a subquery with one (track_id, user_id) row per
// save or repost of a track in candidates made at or after
// @botfilterEngagedSince.
func engagementRowsSQL(candidates string) string {
	return fmt.Sprintf(`
			SELECT s.save_item_id AS track_id, s.user_id
			FROM saves s
			JOIN %[1]s c ON c.track_id = s.save_item_id
			WHERE s.save_type = 'track'
			  AND s.is_current = true
			  AND s.is_delete = false
			  AND s.created_at >= @botfilterEngagedSince::timestamp

			UNION ALL

			SELECT r.repost_item_id AS track_id, r.user_id
			FROM reposts r
			JOIN %[1]s c ON c.track_id = r.repost_item_id
			WHERE r.repost_type = 'track'
			  AND r.is_current = true
			  AND r.is_delete = false
			  AND r.created_at >= @botfilterEngagedSince::timestamp
	`, candidates)
}

// EngagementSQL returns the body of a CTE with one row per track in
// candidates (any relation with a track_id column) that has saves or
// reposts: (track_id, engagers, established_engagers). Only saves and
// reposts made at or after @botfilterEngagedSince count. It needs the named
// args from Args.
func EngagementSQL(candidates string) string {
	return fmt.Sprintf(`
		SELECT
			e.track_id,
			COUNT(*) AS engagers,
			COUNT(*) FILTER (
				WHERE eu.created_at < @botfilterEstablishedBefore::timestamp
				  AND COALESCE(eau.score, 0) >= 0
				  AND eu.is_deactivated = false
			) AS established_engagers
		FROM (%s) e
		JOIN users eu ON eu.user_id = e.user_id AND eu.is_current = true
		LEFT JOIN aggregate_user eau ON eau.user_id = e.user_id
		GROUP BY e.track_id
	`, engagementRowsSQL(candidates))
}

// DistinctEngagersSQL returns the body of a CTE with one (track_id, user_id)
// row per distinct account that saved or reposted a track in candidates at
// or after @botfilterEngagedSince.
func DistinctEngagersSQL(candidates string) string {
	return fmt.Sprintf(`SELECT DISTINCT e.track_id, e.user_id FROM (%s) e`,
		engagementRowsSQL(candidates))
}

// CoordinatedSQL returns a query whose rows are the track_ids in candidates
// (any relation with track_id and owner_id columns) whose engagement is
// coordinated: at least @botfilterCoordinatedMin distinct engagers, of whom
// at least @botfilterCoordinatedShare also engaged one other candidate by a
// different owner. Only candidates with at least @botfilterMinEngagers
// engagers count as that other track. Only saves and reposts made at or
// after @botfilterEngagedSince count. It needs the named args from Args.
func CoordinatedSQL(candidates string) string {
	return fmt.Sprintf(`
		WITH bf_engagers AS (%[2]s),
		bf_engager_counts AS (
			SELECT track_id, COUNT(*) AS n FROM bf_engagers
			GROUP BY track_id
			HAVING COUNT(*) >= @botfilterMinEngagers::int
		),
		bf_judged_engagers AS (
			SELECT DISTINCT e.track_id, e.user_id, c.owner_id
			FROM bf_engagers e
			JOIN bf_engager_counts USING (track_id)
			JOIN %[1]s c USING (track_id)
		),
		bf_shared AS (
			SELECT a.track_id, b.track_id AS other_track_id, COUNT(*) AS n
			FROM bf_judged_engagers a
			JOIN bf_engager_counts ac ON ac.track_id = a.track_id
			  AND ac.n >= @botfilterCoordinatedMin::int
			JOIN bf_judged_engagers b ON b.user_id = a.user_id
			  AND b.owner_id <> a.owner_id
			GROUP BY a.track_id, b.track_id
		)
		SELECT sh.track_id
		FROM bf_shared sh
		JOIN bf_engager_counts ec ON ec.track_id = sh.track_id
		GROUP BY sh.track_id, ec.n
		HAVING MAX(sh.n)::float8 / ec.n >= @botfilterCoordinatedShare::float8
	`, candidates, DistinctEngagersSQL(candidates))
}

// EngagementOKSQL is a boolean expression that is true when the row of the
// EngagementSQL CTE aliased as eng (possibly NULL from a LEFT JOIN) passes.
func EngagementOKSQL(eng string) string {
	return fmt.Sprintf(`(
		COALESCE(%[1]s.engagers, 0) < @botfilterMinEngagers::int
		OR %[1]s.established_engagers::float8 / %[1]s.engagers
		   >= @botfilterMinEstablishedShare::float8
	)`, eng)
}

// OwnerOKSQL is a boolean expression that is true when the aggregate_user
// row aliased as au (possibly NULL from a LEFT JOIN) belongs to an owner in
// good standing.
func OwnerOKSQL(au string) string {
	return fmt.Sprintf("COALESCE(%s.score, 0) >= 0", au)
}

// Args returns the named args the SQL above needs. asOf is the reference
// time for account age; only engagement at or after engagedSince counts
// (pass the zero time to count all of it).
func Args(asOf, engagedSince time.Time) pgx.NamedArgs {
	return pgx.NamedArgs{
		"botfilterEstablishedBefore":   asOf.AddDate(0, 0, -EstablishedAccountDays),
		"botfilterEngagedSince":        engagedSince,
		"botfilterMinEngagers":         MinEngagers,
		"botfilterMinEstablishedShare": MinEstablishedShare,
		"botfilterCoordinatedMin":      CoordinatedMinEngagers,
		"botfilterCoordinatedShare":    CoordinatedShare,
	}
}
