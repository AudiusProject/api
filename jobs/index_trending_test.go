package jobs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"api.audius.co/database"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTrendingJob_PopulatesScores is a smoke test against a seeded DB:
// after a run, track_trending_scores has rows for each (type, version,
// time_range) tuple we register. The actual score values follow apps'
// formula verbatim and aren't independently validated here — drift would
// surface in parity comparison against discovery, not in unit tests.
func TestTrendingJob_PopulatesScores(t *testing.T) {
	pool := database.CreateTestDatabase(t, "test_jobs")
	defer pool.Close()
	ctx := context.Background()

	now := time.Now()
	database.Seed(pool, database.FixtureMap{
		"users": {
			{"user_id": 1, "wallet": "0x01", "name": "Alice"},
			{
				"user_id": 2, "wallet": "0x02", "name": "Bob",
				"cover_photo": "cover", "profile_picture": "profile", "bio": "bio",
			},
		},
		"aggregate_user": {
			{"user_id": 1, "follower_count": 10},
			{"user_id": 2, "follower_count": 100},
		},
		"tracks": {{
			"track_id": 100, "owner_id": 1, "title": "T",
			"release_date": now.Add(-2 * 24 * time.Hour),
			"created_at":   now.Add(-2 * 24 * time.Hour),
		}},
		"plays": {
			{"id": 1, "user_id": 1, "play_item_id": 100, "created_at": now.Add(-1 * time.Hour)},
		},
		"reposts": {
			{"user_id": 2, "repost_item_id": 100, "repost_type": "track", "created_at": now.Add(-1 * time.Hour)},
		},
	})

	job := NewTrendingJob(newTestConfig(), pool)
	require.NoError(t, job.run(ctx))

	// Track scores: 3 ranges for TRACKS/pnagD.
	// At minimum we expect 3 positive rows for the seeded track.
	var nTracks int
	require.NoError(t, pool.QueryRow(ctx, "SELECT COUNT(*) FROM track_trending_scores WHERE track_id = 100").Scan(&nTracks))
	assert.GreaterOrEqual(t, nTracks, 3, "expected at least 3 score rows for the seeded track")

	// Re-running should keep the same row shape.
	require.NoError(t, job.run(ctx))
	var nAfter int
	require.NoError(t, pool.QueryRow(ctx, "SELECT COUNT(*) FROM track_trending_scores WHERE track_id = 100").Scan(&nAfter))
	assert.Equal(t, nTracks, nAfter, "second run must not duplicate rows")
}

func TestTrendingJob_AllTimeRunsDaily(t *testing.T) {
	pool := database.CreateTestDatabase(t, "test_jobs")
	defer pool.Close()
	ctx := context.Background()

	now := time.Now()
	database.Seed(pool, database.FixtureMap{
		"users": {
			{"user_id": 1, "wallet": "0x01", "name": "Alice"},
			{
				"user_id": 2, "wallet": "0x02", "name": "Bob",
				"cover_photo": "cover", "profile_picture": "profile", "bio": "bio",
			},
		},
		"aggregate_user": {
			{"user_id": 1, "follower_count": 10},
			{"user_id": 2, "follower_count": 100},
		},
		"tracks": {{
			"track_id": 300, "owner_id": 1, "title": "Daily AllTime",
			"release_date": now.Add(-2 * 24 * time.Hour),
			"created_at":   now.Add(-2 * 24 * time.Hour),
		}},
		"plays": {
			{"id": 1, "user_id": 1, "play_item_id": 300, "created_at": now.Add(-1 * time.Hour)},
		},
		"reposts": {
			{"user_id": 2, "repost_item_id": 300, "repost_type": "track", "created_at": now.Add(-1 * time.Hour)},
		},
	})

	fixedNow := time.Unix(1_700_000_000, 0)
	job := NewTrendingJob(newTestConfig(), pool)
	job.now = func() time.Time { return fixedNow }
	require.NoError(t, job.run(ctx))

	var firstScore float64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT score FROM track_trending_scores
		WHERE track_id = 300 AND type = 'TRACKS' AND version = 'pnagD' AND time_range = 'allTime'
	`).Scan(&firstScore))
	var firstCheckpoint int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT last_checkpoint FROM indexing_checkpoints WHERE tablename = $1
	`, trendingAllTimeCheckpoint).Scan(&firstCheckpoint))
	require.Equal(t, fixedNow.Unix(), firstCheckpoint)

	_, err := pool.Exec(ctx, "UPDATE aggregate_plays SET count = count + 100 WHERE play_item_id = 300")
	require.NoError(t, err)

	job.now = func() time.Time { return fixedNow.Add(time.Hour) }
	require.NoError(t, job.run(ctx))

	var skippedScore float64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT score FROM track_trending_scores
		WHERE track_id = 300 AND type = 'TRACKS' AND version = 'pnagD' AND time_range = 'allTime'
	`).Scan(&skippedScore))
	assert.Equal(t, firstScore, skippedScore, "allTime should not be recomputed within 24 hours")
	var skippedCheckpoint int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT last_checkpoint FROM indexing_checkpoints WHERE tablename = $1
	`, trendingAllTimeCheckpoint).Scan(&skippedCheckpoint))
	assert.Equal(t, firstCheckpoint, skippedCheckpoint, "checkpoint should stay unchanged while allTime is skipped")

	dailyNow := fixedNow.Add(25 * time.Hour)
	job.now = func() time.Time { return dailyNow }
	require.NoError(t, job.run(ctx))

	var refreshedScore float64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT score FROM track_trending_scores
		WHERE track_id = 300 AND type = 'TRACKS' AND version = 'pnagD' AND time_range = 'allTime'
	`).Scan(&refreshedScore))
	assert.Greater(t, refreshedScore, skippedScore, "allTime should recompute after 24 hours")
	var refreshedCheckpoint int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT last_checkpoint FROM indexing_checkpoints WHERE tablename = $1
	`, trendingAllTimeCheckpoint).Scan(&refreshedCheckpoint))
	assert.Equal(t, dailyNow.Unix(), refreshedCheckpoint)
}

func TestTrendingJob_SkipsZeroTrackScores(t *testing.T) {
	pool := database.CreateTestDatabase(t, "test_jobs")
	defer pool.Close()
	ctx := context.Background()

	now := time.Now()
	database.Seed(pool, database.FixtureMap{
		"users": {{"user_id": 1, "wallet": "0x01", "name": "Alice"}},
		"aggregate_user": {
			{"user_id": 1, "follower_count": 0},
		},
		"tracks": {{
			"track_id": 150, "owner_id": 1, "title": "Quiet Track",
			"release_date": now.Add(-2 * 24 * time.Hour),
			"created_at":   now.Add(-2 * 24 * time.Hour),
		}},
		"plays": {
			{"id": 1, "user_id": 1, "play_item_id": 150, "created_at": now.Add(-1 * time.Hour)},
		},
	})

	job := NewTrendingJob(newTestConfig(), pool)
	require.NoError(t, job.run(ctx))

	var n int
	require.NoError(t, pool.QueryRow(ctx, "SELECT COUNT(*) FROM track_trending_scores WHERE track_id = 150").Scan(&n))
	assert.Equal(t, 0, n, "zero-score tracks should not be persisted")
}

// TestTrendingJob_PrunesStaleRows verifies that a track that drops out of the
// trending source set (here, by being deleted) has its previously-written score
// rows removed on the next run.
func TestTrendingJob_PrunesStaleRows(t *testing.T) {
	pool := database.CreateTestDatabase(t, "test_jobs")
	defer pool.Close()
	ctx := context.Background()

	now := time.Now()
	database.Seed(pool, database.FixtureMap{
		"users": {
			{"user_id": 1, "wallet": "0x01", "name": "Alice"},
			{
				"user_id": 2, "wallet": "0x02", "name": "Bob",
				"cover_photo": "cover", "profile_picture": "profile", "bio": "bio",
			},
		},
		"aggregate_user": {
			{"user_id": 1, "follower_count": 10},
			{"user_id": 2, "follower_count": 100},
		},
		"tracks": {{
			"track_id": 200, "owner_id": 1, "title": "T",
			"release_date": now.Add(-2 * 24 * time.Hour),
			"created_at":   now.Add(-2 * 24 * time.Hour),
		}},
		"plays": {
			{"id": 1, "user_id": 1, "play_item_id": 200, "created_at": now.Add(-1 * time.Hour)},
		},
		"reposts": {
			{"user_id": 2, "repost_item_id": 200, "repost_type": "track", "created_at": now.Add(-1 * time.Hour)},
		},
	})

	job := NewTrendingJob(newTestConfig(), pool)
	require.NoError(t, job.run(ctx))

	var nBefore int
	require.NoError(t, pool.QueryRow(ctx, "SELECT COUNT(*) FROM track_trending_scores WHERE track_id = 200").Scan(&nBefore))
	require.Greater(t, nBefore, 0, "expected score rows for the seeded track before deletion")

	// Remove the track from the trending source set, then re-run. The hourly job
	// must clear stale rolling score rows; allTime is pruned on its daily pass.
	_, err := pool.Exec(ctx, "UPDATE tracks SET is_delete = true WHERE track_id = 200")
	require.NoError(t, err)
	require.NoError(t, job.run(ctx))

	var nAfter int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM track_trending_scores
		WHERE track_id = 200 AND time_range IN ('week', 'month')
	`).Scan(&nAfter))
	assert.Equal(t, 0, nAfter, "stale rolling score rows must be pruned after the track leaves the source set")
}

// trendingEngagers seeds count users whose accounts are ageDays old, with the
// given anti-abuse score, each saving trackId an hour ago. They carry a
// profile and a follower so they add karma, like real engagers.
func trendingEngagers(fixtures database.FixtureMap, trackId, firstUserId, count, ageDays, score int) {
	now := time.Now()
	for i := 0; i < count; i++ {
		userId := firstUserId + i
		fixtures["users"] = append(fixtures["users"], map[string]any{
			"user_id": userId, "wallet": fmt.Sprintf("0x%040x", userId),
			"handle": fmt.Sprintf("fan%d", userId), "handle_lc": fmt.Sprintf("fan%d", userId),
			"cover_photo": "cover", "profile_picture": "profile", "bio": "bio",
			"created_at": now.AddDate(0, 0, -ageDays),
		})
		fixtures["aggregate_user"] = append(fixtures["aggregate_user"], map[string]any{
			"user_id": userId, "follower_count": 1, "score": score,
		})
		fixtures["saves"] = append(fixtures["saves"], map[string]any{
			"user_id": userId, "save_item_id": trackId, "save_type": "track",
			"created_at": now.Add(-time.Hour),
		})
	}
}

// trendingSaves adds saves of trackId by the existing users firstUserId to
// firstUserId+count-1.
func trendingSaves(fixtures database.FixtureMap, trackId, firstUserId, count int) {
	for i := 0; i < count; i++ {
		fixtures["saves"] = append(fixtures["saves"], map[string]any{
			"user_id": firstUserId + i, "save_item_id": trackId, "save_type": "track",
			"created_at": time.Now().Add(-time.Hour),
		})
	}
}

// TestTrendingJob_DropsBottedTracks checks the botfilter rule on week and
// month trending: tracks pushed by new or flagged accounts, and tracks from
// flagged owners, get no score; so do large tracks whose engagers almost all
// engaged one other owner's track too. Real and small tracks keep theirs.
func TestTrendingJob_DropsBottedTracks(t *testing.T) {
	pool := database.CreateTestDatabase(t, "test_jobs")
	defer pool.Close()
	ctx := context.Background()

	now := time.Now()
	track := func(id, owner int) map[string]any {
		return map[string]any{
			"track_id": id, "owner_id": owner, "title": fmt.Sprintf("T%d", id),
			"release_date": now.Add(-2 * 24 * time.Hour),
			"created_at":   now.Add(-2 * 24 * time.Hour),
		}
	}
	fixtures := database.FixtureMap{
		"users": {
			{"user_id": 1, "wallet": "0x01", "name": "Artist", "created_at": now.AddDate(-1, 0, 0)},
			{"user_id": 2, "wallet": "0x02", "name": "Flagged artist", "created_at": now.AddDate(-1, 0, 0)},
			{"user_id": 3, "wallet": "0x03", "name": "Artist 3", "created_at": now.AddDate(-1, 0, 0)},
			{"user_id": 4, "wallet": "0x04", "name": "Artist 4", "created_at": now.AddDate(-1, 0, 0)},
		},
		"aggregate_user": {
			{"user_id": 1, "follower_count": 10, "score": 50},
			{"user_id": 2, "follower_count": 10, "score": -100},
			{"user_id": 3, "follower_count": 10, "score": 50},
			{"user_id": 4, "follower_count": 10, "score": 50},
		},
		"tracks": {
			track(400, 1), track(401, 1), track(402, 1), track(403, 2), track(404, 1),
			track(405, 3), track(406, 4), track(407, 1), track(408, 3),
		},
		"saves": {},
	}
	trendingEngagers(fixtures, 400, 1000, 25, 2, 0)     // fresh accounts: botted
	trendingEngagers(fixtures, 400, 1100, 2, 365, 0)    //   plus two real fans
	trendingEngagers(fixtures, 401, 1200, 25, 365, 0)   // real fans: kept
	trendingEngagers(fixtures, 402, 1300, 5, 2, 0)      // too few to judge: kept
	trendingEngagers(fixtures, 403, 1400, 5, 365, 0)    // flagged owner: dropped
	trendingEngagers(fixtures, 404, 1500, 25, 365, -10) // flagged fans: dropped
	trendingEngagers(fixtures, 405, 2000, 150, 365, 0)  // same 150 accounts on two
	trendingSaves(fixtures, 406, 2000, 150)             //   owners' tracks: both dropped
	trendingEngagers(fixtures, 407, 3000, 160, 365, 0)  // 100 of 160 shared: kept
	trendingSaves(fixtures, 408, 3000, 100)             //   too few to judge: kept
	database.Seed(pool, fixtures)

	job := NewTrendingJob(newTestConfig(), pool)
	require.NoError(t, job.run(ctx))

	for _, timeRange := range []string{"week", "month"} {
		rows, err := pool.Query(ctx, `
			SELECT track_id FROM track_trending_scores
			WHERE type = 'TRACKS' AND version = 'pnagD' AND time_range = $1
		`, timeRange)
		require.NoError(t, err)
		var ids []int32
		for rows.Next() {
			var id int32
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		assert.ElementsMatch(t, []int32{401, 402, 407, 408}, ids, timeRange)
	}
}

func TestTrendingJob_DropsAiTracks(t *testing.T) {
	pool := database.CreateTestDatabase(t, "test_jobs")
	defer pool.Close()
	ctx := context.Background()

	now := time.Now()
	track := func(id int, aiMarked bool) map[string]any {
		return map[string]any{
			"track_id": id, "owner_id": 1, "title": fmt.Sprintf("T%d", id),
			"release_date":    now.Add(-2 * 24 * time.Hour),
			"created_at":      now.Add(-2 * 24 * time.Hour),
			"is_ai_generated": aiMarked,
		}
	}
	fixtures := database.FixtureMap{
		"users": {
			{"user_id": 1, "wallet": "0x01", "name": "Artist", "created_at": now.AddDate(-1, 0, 0)},
		},
		"aggregate_user": {
			{"user_id": 1, "follower_count": 10, "score": 50},
		},
		"tracks": {
			track(500, false), // no AI: kept
			track(501, true),  // artist marked it: dropped
			track(502, false), // waiting for review: dropped
			track(503, false), // confirmed: dropped
			track(504, false), // flags dismissed: kept
		},
		"saves": {},
	}
	for _, id := range []int{500, 501, 502, 503, 504} {
		trendingEngagers(fixtures, id, 1000+id*10, 5, 365, 0)
	}
	database.Seed(pool, fixtures)
	_, err := pool.Exec(ctx, `
		INSERT INTO track_ai_reviews (track_id, status) VALUES
			(502, 'pending'), (503, 'confirmed'), (504, 'dismissed')
	`)
	require.NoError(t, err)

	for _, tc := range []struct {
		labelsEnabled bool
		want          []int32
	}{
		{true, []int32{500, 504}},
		// Labels off (the default): saved marks and reviews don't affect trending.
		{false, []int32{500, 501, 502, 503, 504}},
	} {
		cfg := newTestConfig()
		cfg.AiTrackLabelsEnabled = tc.labelsEnabled
		job := NewTrendingJob(cfg, pool)
		require.NoError(t, job.run(ctx))

		for _, timeRange := range []string{"week", "month"} {
			rows, err := pool.Query(ctx, `
				SELECT track_id FROM track_trending_scores
				WHERE type = 'TRACKS' AND version = 'pnagD' AND time_range = $1
			`, timeRange)
			require.NoError(t, err)
			ids, err := pgx.CollectRows(rows, pgx.RowTo[int32])
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, ids, "labels enabled: %v, %s", tc.labelsEnabled, timeRange)
		}
	}
}
