package api

import (
	"context"
	"fmt"
	"testing"
	"time"

	"api.audius.co/api/dbv1"
	"api.audius.co/database"
	"api.audius.co/weeklyrotation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// weeklyRotationFixtures builds a graph covering every filter and both
// candidate sources.
//
//	user 1  = me (the viewer). Plays rock, so rock is my affinity genre.
//	user 2  = big unfollowed artist       -> the expected top pick
//	user 3  = underground artist          -> underground source
//	user 4  = an artist I follow          -> demoted, not excluded
//	user 5  = deactivated artist          -> filtered
//	user 6  = artist whose track I played -> filtered
//	user 7  = artist whose track I saved  -> filtered
//	user 8  = artist with a gated track   -> filtered
//	user 9  = artist with an ancient track-> filtered (age)
//	user 10 = artist with two good tracks -> one-per-artist cap
func weeklyRotationFixtures() database.FixtureMap {
	now := time.Now()
	daysAgo := func(d int) time.Time { return now.AddDate(0, 0, -d) }

	users := []map[string]any{
		{"user_id": 1, "handle": "me", "handle_lc": "me", "wallet": "0x0000000000000000000000000000000000000001"},
		{"user_id": 2, "handle": "bigartist", "handle_lc": "bigartist", "wallet": "0x0000000000000000000000000000000000000002"},
		{"user_id": 3, "handle": "underground", "handle_lc": "underground", "wallet": "0x0000000000000000000000000000000000000003"},
		{"user_id": 4, "handle": "followed", "handle_lc": "followed", "wallet": "0x0000000000000000000000000000000000000004"},
		{"user_id": 5, "handle": "deactivated", "handle_lc": "deactivated", "is_deactivated": true, "wallet": "0x0000000000000000000000000000000000000005"},
		{"user_id": 6, "handle": "alreadyplayed", "handle_lc": "alreadyplayed", "wallet": "0x0000000000000000000000000000000000000006"},
		{"user_id": 7, "handle": "alreadysaved", "handle_lc": "alreadysaved", "wallet": "0x0000000000000000000000000000000000000007"},
		{"user_id": 8, "handle": "gated", "handle_lc": "gated", "wallet": "0x0000000000000000000000000000000000000008"},
		{"user_id": 9, "handle": "ancient", "handle_lc": "ancient", "wallet": "0x0000000000000000000000000000000000000009"},
		{"user_id": 10, "handle": "twotracks", "handle_lc": "twotracks", "wallet": "0x000000000000000000000000000000000000000a"},
	}

	// Everyone is over the underground threshold except user 3.
	aggregateUser := []map[string]any{
		{"user_id": 1, "follower_count": 0, "following_count": 1},
		{"user_id": 2, "follower_count": 5000, "following_count": 10},
		{"user_id": 3, "follower_count": 100, "following_count": 50},
		{"user_id": 4, "follower_count": 5000, "following_count": 10},
		{"user_id": 5, "follower_count": 5000, "following_count": 10},
		{"user_id": 6, "follower_count": 5000, "following_count": 10},
		{"user_id": 7, "follower_count": 5000, "following_count": 10},
		{"user_id": 8, "follower_count": 5000, "following_count": 10},
		{"user_id": 9, "follower_count": 5000, "following_count": 10},
		{"user_id": 10, "follower_count": 5000, "following_count": 10},
	}

	tracks := []map[string]any{
		// track 100 is mine: excluded as an own upload.
		{"track_id": 100, "owner_id": 1, "title": "my own track", "genre": "Rock", "created_at": daysAgo(5)},
		{"track_id": 200, "owner_id": 2, "title": "big hit", "genre": "Rock", "created_at": daysAgo(5)},
		{"track_id": 300, "owner_id": 3, "title": "underground gem", "genre": "Rock", "created_at": daysAgo(5)},
		{"track_id": 400, "owner_id": 4, "title": "followed artist track", "genre": "Rock", "created_at": daysAgo(5)},
		{"track_id": 500, "owner_id": 5, "title": "deactivated owner", "genre": "Rock", "created_at": daysAgo(5)},
		{"track_id": 600, "owner_id": 6, "title": "already played", "genre": "Rock", "created_at": daysAgo(5)},
		{"track_id": 700, "owner_id": 7, "title": "already saved", "genre": "Rock", "created_at": daysAgo(5)},
		{"track_id": 800, "owner_id": 8, "title": "gated", "genre": "Rock", "created_at": daysAgo(5), "is_stream_gated": true},
		{"track_id": 900, "owner_id": 9, "title": "ancient", "genre": "Rock", "created_at": daysAgo(400)},
		{"track_id": 1000, "owner_id": 10, "title": "two tracks a", "genre": "Rock", "created_at": daysAgo(5)},
		{"track_id": 1001, "owner_id": 10, "title": "two tracks b", "genre": "Rock", "created_at": daysAgo(5)},
		{"track_id": 1100, "owner_id": 2, "title": "unlisted", "genre": "Rock", "created_at": daysAgo(5), "is_unlisted": true},
		{"track_id": 1200, "owner_id": 2, "title": "deleted", "genre": "Rock", "created_at": daysAgo(5), "is_delete": true},
	}

	// My listening history: a rock track by user 6, which makes Rock my
	// affinity genre and track 600 an already-played exclusion.
	//
	// History must predate the period start, so fixtures are dated 8 days ago.
	plays := []map[string]any{
		{"id": 1, "user_id": 1, "play_item_id": 600, "created_at": daysAgo(8)},
	}

	saves := []map[string]any{
		{"user_id": 1, "save_item_id": 700, "save_type": "track", "created_at": daysAgo(8)},
	}

	follows := []map[string]any{
		{"follower_user_id": 1, "followee_user_id": 4, "created_at": daysAgo(8)},
	}

	// Every candidate needs a trending row to be retrieved at all.
	trackTrendingScores := []map[string]any{}
	for _, id := range []int{100, 200, 300, 400, 500, 600, 700, 800, 900, 1000, 1001, 1100, 1200} {
		trackTrendingScores = append(trackTrendingScores, map[string]any{
			"track_id": id, "score": 1_000_000_000, "time_range": "week",
		})
	}

	// Engagement is what drives quality_score. The gaps here are wide enough
	// to survive the +/-15% week jitter where the tests assert on ordering.
	aggregateTrack := []map[string]any{
		{"track_id": 200, "save_count": 500, "repost_count": 200},
		{"track_id": 300, "save_count": 30, "repost_count": 10},
		{"track_id": 400, "save_count": 30, "repost_count": 10},
		{"track_id": 500, "save_count": 400, "repost_count": 100},
		{"track_id": 600, "save_count": 400, "repost_count": 100},
		{"track_id": 700, "save_count": 400, "repost_count": 100},
		{"track_id": 800, "save_count": 400, "repost_count": 100},
		{"track_id": 900, "save_count": 400, "repost_count": 100},
		{"track_id": 1000, "save_count": 20, "repost_count": 5},
		{"track_id": 1001, "save_count": 20, "repost_count": 5},
	}

	return database.FixtureMap{
		"users":                 users,
		"aggregate_user":        aggregateUser,
		"tracks":                tracks,
		"plays":                 plays,
		"saves":                 saves,
		"follows":               follows,
		"track_trending_scores": trackTrendingScores,
		"aggregate_track":       aggregateTrack,
	}
}

// titles pulls the track titles out of a response, in order.
func weeklyRotationTitles(tracks []dbv1.Track) []string {
	out := make([]string, len(tracks))
	for i, t := range tracks {
		out[i] = t.Title.String
	}
	return out
}

func TestV1UsersWeeklyRotation(t *testing.T) {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], weeklyRotationFixtures())

	var resp struct {
		Data []dbv1.Track
	}

	status, _ := testGet(t, app, "/v1/users/7eP5n/weekly-rotation", &resp)
	assert.Equal(t, 200, status)

	titles := weeklyRotationTitles(resp.Data)

	// Every filter, asserted as absence rather than ordering so the week
	// jitter can't make this flaky.
	assert.NotContains(t, titles, "my own track", "own uploads are excluded")
	assert.NotContains(t, titles, "deactivated owner", "deactivated owners are excluded")
	assert.NotContains(t, titles, "already played", "played tracks are excluded")
	assert.NotContains(t, titles, "already saved", "saved tracks are excluded")
	assert.NotContains(t, titles, "gated", "stream-gated tracks are excluded")
	assert.NotContains(t, titles, "ancient", "tracks past the age cutoff are excluded")
	assert.NotContains(t, titles, "unlisted", "unlisted tracks are excluded")
	assert.NotContains(t, titles, "deleted", "deleted tracks are excluded")

	// The survivors: users 2, 3, 4, and exactly one of user 10's two tracks.
	assert.Contains(t, titles, "big hit")
	assert.Contains(t, titles, "underground gem")
	assert.Contains(t, titles, "followed artist track")
	assert.Len(t, resp.Data, 4, "one track per artist across users 2, 3, 4, 10")

	// One-per-artist: user 10 uploaded two equally-scored tracks and gets
	// exactly one slot.
	twoTrackCount := 0
	for _, title := range titles {
		if title == "two tracks a" || title == "two tracks b" {
			twoTrackCount++
		}
	}
	assert.Equal(t, 1, twoTrackCount, "an artist never occupies two slots")
}

// Followed artists are demoted, not removed. The discovery weight gap
// (0.70 vs 1.25, 1.79x) is wider than the jitter band (1.35x at most), so the
// ordering is deterministic.
func TestV1UsersWeeklyRotationDemotesFollowedArtists(t *testing.T) {
	app := emptyTestApp(t)

	fixtures := database.FixtureMap{
		"users": []map[string]any{
			{"user_id": 1, "handle": "me", "handle_lc": "me", "wallet": "0x0000000000000000000000000000000000000001"},
			{"user_id": 2, "handle": "followed", "handle_lc": "followed", "wallet": "0x0000000000000000000000000000000000000002"},
			{"user_id": 3, "handle": "stranger", "handle_lc": "stranger", "wallet": "0x0000000000000000000000000000000000000003"},
		},
		"aggregate_user": []map[string]any{
			{"user_id": 1, "follower_count": 0, "following_count": 1},
			{"user_id": 2, "follower_count": 5000, "following_count": 10},
			{"user_id": 3, "follower_count": 5000, "following_count": 10},
		},
		// Identical engagement and genre, so discovery_weight is the only
		// thing separating them.
		"tracks": []map[string]any{
			{"track_id": 200, "owner_id": 2, "title": "followed track", "genre": "Rock"},
			{"track_id": 300, "owner_id": 3, "title": "stranger track", "genre": "Rock"},
		},
		"aggregate_track": []map[string]any{
			{"track_id": 200, "save_count": 100, "repost_count": 50},
			{"track_id": 300, "save_count": 100, "repost_count": 50},
		},
		"follows": []map[string]any{
			{"follower_user_id": 1, "followee_user_id": 2, "created_at": time.Now().AddDate(0, 0, -8)},
		},
		"track_trending_scores": []map[string]any{
			{"track_id": 200, "score": 1_000_000_000, "time_range": "week"},
			{"track_id": 300, "score": 1_000_000_000, "time_range": "week"},
		},
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	var resp struct {
		Data []dbv1.Track
	}
	status, _ := testGet(t, app, "/v1/users/7eP5n/weekly-rotation", &resp)
	assert.Equal(t, 200, status)
	require.Len(t, resp.Data, 2)

	assert.Equal(t, "stranger track", resp.Data[0].Title.String,
		"an artist I don't follow outranks one I do, all else equal")
	assert.Equal(t, "followed track", resp.Data[1].Title.String,
		"but the followed artist is demoted, not filtered out")
}

// A listener with no plays, saves, follows, or reposts still gets a mix.
func TestV1UsersWeeklyRotationColdStart(t *testing.T) {
	app := emptyTestApp(t)

	fixtures := database.FixtureMap{
		"users": []map[string]any{
			{"user_id": 1, "handle": "me", "handle_lc": "me", "wallet": "0x0000000000000000000000000000000000000001"},
			{"user_id": 2, "handle": "artist", "handle_lc": "artist", "wallet": "0x0000000000000000000000000000000000000002"},
		},
		"aggregate_user": []map[string]any{
			{"user_id": 1, "follower_count": 0, "following_count": 0},
			{"user_id": 2, "follower_count": 5000, "following_count": 10},
		},
		"tracks": []map[string]any{
			{"track_id": 200, "owner_id": 2, "title": "a track", "genre": "Rock"},
		},
		"aggregate_track": []map[string]any{
			{"track_id": 200, "save_count": 100, "repost_count": 50},
		},
		"track_trending_scores": []map[string]any{
			{"track_id": 200, "score": 1_000_000_000, "time_range": "week"},
		},
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	var resp struct {
		Data []dbv1.Track
	}
	status, _ := testGet(t, app, "/v1/users/7eP5n/weekly-rotation", &resp)
	assert.Equal(t, 200, status)
	assert.Len(t, resp.Data, 1, "no listening history still yields a mix")
	assert.Equal(t, "a track", resp.Data[0].Title.String)
}

// The mix is identical within a period and changes across periods and
// listeners. Calls getWeeklyRotationTrackIds directly because the handler
// takes the period from the wall clock.
func TestV1UsersWeeklyRotationStableWithinWeek(t *testing.T) {
	app := emptyTestApp(t)

	fixtures := database.FixtureMap{
		"users":                 []map[string]any{{"user_id": 1, "handle": "me", "handle_lc": "me", "wallet": "0x0000000000000000000000000000000000000001"}},
		"aggregate_user":        []map[string]any{{"user_id": 1, "follower_count": 0, "following_count": 0}},
		"tracks":                []map[string]any{},
		"aggregate_track":       []map[string]any{},
		"track_trending_scores": []map[string]any{},
	}
	// Equal-score candidates by distinct artists, so only the week seed
	// decides the order.
	for i := 0; i < 40; i++ {
		userId := 100 + i
		trackId := 1000 + i
		fixtures["users"] = append(fixtures["users"], map[string]any{
			"user_id": userId,
			"handle":  string(rune('a'+i%26)) + string(rune('a'+i/26)) + "artist",
			"wallet":  "0x" + padWallet(userId),
		})
		fixtures["aggregate_user"] = append(fixtures["aggregate_user"], map[string]any{
			"user_id": userId, "follower_count": 5000, "following_count": 10,
		})
		fixtures["tracks"] = append(fixtures["tracks"], map[string]any{
			"track_id": trackId, "owner_id": userId, "title": "track", "genre": "Rock",
		})
		fixtures["aggregate_track"] = append(fixtures["aggregate_track"], map[string]any{
			"track_id": trackId, "save_count": 100, "repost_count": 50,
		})
		fixtures["track_trending_scores"] = append(fixtures["track_trending_scores"], map[string]any{
			"track_id": trackId, "score": 1_000_000_000, "time_range": "week",
		})
	}
	// handle_lc is required alongside handle.
	for _, u := range fixtures["users"] {
		if h, ok := u["handle"].(string); ok {
			u["handle_lc"] = h
		}
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	ctx := context.Background()

	weekA1, err := app.getWeeklyRotationTrackIds(ctx, 1, 2026, 10, 20)
	require.NoError(t, err)
	require.NotEmpty(t, weekA1)

	// Same period, recomputed: byte-identical.
	app.weeklyRotationCache.Clear()
	weekA2, err := app.getWeeklyRotationTrackIds(ctx, 1, 2026, 10, 20)
	require.NoError(t, err)
	assert.Equal(t, weekA1, weekA2,
		"the mix is deterministic for a given (user, year, week)")

	// Next week: same candidates, different mix.
	weekB, err := app.getWeeklyRotationTrackIds(ctx, 1, 2026, 11, 20)
	require.NoError(t, err)
	require.NotEmpty(t, weekB)
	assert.NotEqual(t, weekA1, weekB,
		"the week seed rotates the mix when the week rolls over")
	for _, id := range weekB {
		assert.NotContains(t, weekA1, id,
			"a track from last week's mix is not repeated")
	}

	// And a different listener gets a different mix in the same week.
	weekAOther, err := app.getWeeklyRotationTrackIds(ctx, 2, 2026, 10, 20)
	require.NoError(t, err)
	assert.NotEqual(t, weekA1, weekAOther,
		"the seed is per-listener, not global")
}

// padWallet builds a distinct 40-hex-char wallet suffix from an int.
func padWallet(n int) string {
	const hexDigits = "0123456789abcdef"
	out := make([]byte, 40)
	for i := range out {
		out[i] = '0'
	}
	for i := len(out) - 1; i >= 0 && n > 0; i-- {
		out[i] = hexDigits[n%16]
		n /= 16
	}
	return string(out)
}

// The path :userId goes through requireUserIdMiddleware, so a junk hash id
// is a 400 rather than a silent fallback to user 0.
func TestV1UsersWeeklyRotationRequiresValidUserId(t *testing.T) {
	app := emptyTestApp(t)
	var resp struct {
		Data []dbv1.Track
	}
	status, _ := testGet(t, app, "/v1/users/not-a-real-id/weekly-rotation", &resp)
	assert.Equal(t, 400, status)
}

// Candidates must come from genre-carrying trending rows, which are the live
// population in production. The other tests seed genre-less rows.
func TestV1UsersWeeklyRotationReadsGenreCarryingTrendingRows(t *testing.T) {
	app := emptyTestApp(t)

	fixtures := database.FixtureMap{
		"users": []map[string]any{
			{"user_id": 1, "handle": "me", "handle_lc": "me", "wallet": "0x0000000000000000000000000000000000000001"},
			{"user_id": 2, "handle": "artist", "handle_lc": "artist", "wallet": "0x0000000000000000000000000000000000000002"},
		},
		"aggregate_user": []map[string]any{
			{"user_id": 1, "follower_count": 0, "following_count": 0},
			{"user_id": 2, "follower_count": 5000, "following_count": 10},
		},
		"tracks":          []map[string]any{{"track_id": 200, "owner_id": 2, "title": "genred track", "genre": "Rock"}},
		"aggregate_track": []map[string]any{{"track_id": 200, "save_count": 100, "repost_count": 50}},
		"track_trending_scores": []map[string]any{
			{"track_id": 200, "score": 1_000_000_000, "time_range": "week", "genre": "Rock"},
		},
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	var resp struct {
		Data []dbv1.Track
	}
	status, _ := testGet(t, app, "/v1/users/7eP5n/weekly-rotation", &resp)
	assert.Equal(t, 200, status)
	assert.Len(t, resp.Data, 1,
		"a score row carrying a genre must still be a candidate")
}

// Plays inside the current period don't exclude tracks from the mix.
func TestV1UsersWeeklyRotationKeepsTracksPlayedThisPeriod(t *testing.T) {
	app := emptyTestApp(t)

	fixtures := database.FixtureMap{
		"users": []map[string]any{
			{"user_id": 1, "handle": "me", "handle_lc": "me", "wallet": "0x0000000000000000000000000000000000000001"},
			{"user_id": 2, "handle": "artist", "handle_lc": "artist", "wallet": "0x0000000000000000000000000000000000000002"},
			{"user_id": 3, "handle": "other", "handle_lc": "other", "wallet": "0x0000000000000000000000000000000000000003"},
		},
		"aggregate_user": []map[string]any{
			{"user_id": 1, "follower_count": 0, "following_count": 0},
			{"user_id": 2, "follower_count": 5000, "following_count": 10},
			{"user_id": 3, "follower_count": 5000, "following_count": 10},
		},
		"tracks": []map[string]any{
			{"track_id": 200, "owner_id": 2, "title": "played this week", "genre": "Rock"},
			{"track_id": 300, "owner_id": 3, "title": "played last week", "genre": "Rock"},
		},
		"aggregate_track": []map[string]any{
			{"track_id": 200, "save_count": 100, "repost_count": 50},
			{"track_id": 300, "save_count": 100, "repost_count": 50},
		},
		"plays": []map[string]any{
			// Inside the current period: does not count as history.
			{"id": 1, "user_id": 1, "play_item_id": 200, "created_at": time.Now()},
			// Before any possible rollover: counts, and excludes track 300.
			{"id": 2, "user_id": 1, "play_item_id": 300, "created_at": time.Now().AddDate(0, 0, -8)},
		},
		"track_trending_scores": []map[string]any{
			{"track_id": 200, "score": 1_000_000_000, "time_range": "week"},
			{"track_id": 300, "score": 1_000_000_000, "time_range": "week"},
		},
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	var resp struct {
		Data []dbv1.Track
	}
	status, _ := testGet(t, app, "/v1/users/7eP5n/weekly-rotation", &resp)
	assert.Equal(t, 200, status)

	titles := weeklyRotationTitles(resp.Data)
	assert.Contains(t, titles, "played this week", "a play inside the period leaves the mix alone")
	assert.NotContains(t, titles, "played last week", "a play before the rollover still excludes")
}

// A track in both the trending and underground sources keeps the underground
// upweight. Week 9 is pinned because its seeds put the trending-only track
// about 1% ahead, so without the upweight it would sort first.
func TestV1UsersWeeklyRotationPrefersUndergroundSource(t *testing.T) {
	app := emptyTestApp(t)

	fixtures := database.FixtureMap{
		"users": []map[string]any{
			{"user_id": 1, "handle": "me", "handle_lc": "me", "wallet": "0x0000000000000000000000000000000000000001"},
			{"user_id": 2, "handle": "small", "handle_lc": "small", "wallet": "0x0000000000000000000000000000000000000002"},
			{"user_id": 3, "handle": "big", "handle_lc": "big", "wallet": "0x0000000000000000000000000000000000000003"},
		},
		"aggregate_user": []map[string]any{
			{"user_id": 1, "follower_count": 0, "following_count": 0},
			{"user_id": 2, "follower_count": 100, "following_count": 50},
			{"user_id": 3, "follower_count": 5000, "following_count": 10},
		},
		"tracks": []map[string]any{
			{"track_id": 200, "owner_id": 2, "title": "underground track", "genre": "Rock"},
			{"track_id": 300, "owner_id": 3, "title": "trending track", "genre": "Rock"},
		},
		"aggregate_track": []map[string]any{
			{"track_id": 200, "save_count": 100, "repost_count": 50},
			{"track_id": 300, "save_count": 100, "repost_count": 50},
		},
		"track_trending_scores": []map[string]any{
			{"track_id": 200, "score": 1_000_000_000, "time_range": "week"},
			{"track_id": 300, "score": 1_000_000_000, "time_range": "week"},
		},
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	ids, err := app.getWeeklyRotationTrackIds(context.Background(), 1, 2026, 9, 10)
	require.NoError(t, err)
	assert.Equal(t, []int32{200, 300}, ids)
}

// weeklyRotationTrackFixtures seeds listener 1 (no history) and one trending
// track per entry, each by its own artist. Entries need track_id, title and
// save_count; any other track columns pass through.
func weeklyRotationTrackFixtures(tracks []map[string]any) database.FixtureMap {
	fixtures := database.FixtureMap{
		"users":                 []map[string]any{{"user_id": 1, "handle": "me", "handle_lc": "me", "wallet": "0x0000000000000000000000000000000000000001"}},
		"aggregate_user":        []map[string]any{{"user_id": 1, "follower_count": 0, "following_count": 0}},
		"tracks":                []map[string]any{},
		"aggregate_track":       []map[string]any{},
		"track_trending_scores": []map[string]any{},
	}
	for i, track := range tracks {
		userId := 100 + i
		handle := fmt.Sprintf("artist%d", userId)
		fixtures["users"] = append(fixtures["users"], map[string]any{
			"user_id": userId, "handle": handle, "handle_lc": handle, "wallet": "0x" + padWallet(userId),
		})
		fixtures["aggregate_user"] = append(fixtures["aggregate_user"], map[string]any{
			"user_id": userId, "follower_count": 5000, "following_count": 10,
		})
		fixtures["aggregate_track"] = append(fixtures["aggregate_track"], map[string]any{
			"track_id": track["track_id"], "save_count": track["save_count"],
		})
		fixtures["track_trending_scores"] = append(fixtures["track_trending_scores"], map[string]any{
			"track_id": track["track_id"], "score": 1_000_000_000, "time_range": "week",
		})
		row := map[string]any{"owner_id": userId, "genre": "Rock"}
		for k, v := range track {
			if k != "save_count" {
				row[k] = v
			}
		}
		fixtures["tracks"] = append(fixtures["tracks"], row)
	}
	return fixtures
}

// The mix is stored on first request, so later changes to the candidate pool
// don't reshuffle it mid-week. A track deleted since drops out.
func TestV1UsersWeeklyRotationStoredForThePeriod(t *testing.T) {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], weeklyRotationTrackFixtures([]map[string]any{
		{"track_id": 200, "title": "first", "save_count": 1000},
		{"track_id": 201, "title": "second", "save_count": 100},
		{"track_id": 202, "title": "third", "save_count": 10},
	}))

	ctx := context.Background()
	first, err := app.getWeeklyRotationTrackIds(ctx, 1, 2026, 10, 30)
	require.NoError(t, err)
	assert.Equal(t, []int32{200, 201, 202}, first)

	// After the mix is stored: the weakest track becomes the strongest, and
	// another is deleted.
	_, err = app.pool.Exec(ctx, `UPDATE aggregate_track SET save_count = 1000000 WHERE track_id = 202`)
	require.NoError(t, err)
	_, err = app.pool.Exec(ctx, `UPDATE tracks SET is_delete = true WHERE track_id = 201`)
	require.NoError(t, err)

	app.weeklyRotationCache.Clear()
	again, err := app.getWeeklyRotationTrackIds(ctx, 1, 2026, 10, 30)
	require.NoError(t, err)
	assert.Equal(t, []int32{200, 202}, again,
		"stored order is kept and deleted tracks drop out")

	var stored []int32
	err = app.writePool.QueryRow(ctx,
		`SELECT track_ids FROM weekly_rotation_mixes WHERE user_id = 1`).Scan(&stored)
	require.NoError(t, err)
	assert.Equal(t, []int32{200, 201, 202}, stored)
}

// A long-form set stays in the mix but doesn't open it.
func TestV1UsersWeeklyRotationDoesNotOpenWithLongForm(t *testing.T) {
	app := emptyTestApp(t)
	database.Seed(app.pool.Replicas[0], weeklyRotationTrackFixtures([]map[string]any{
		{"track_id": 200, "title": "two hour set", "save_count": 1000, "duration": 2 * 60 * 60},
		{"track_id": 201, "title": "hour long mix", "save_count": 500, "duration": 60 * 60},
		{"track_id": 202, "title": "song", "save_count": 10, "duration": 200},
	}))

	ids, err := app.getWeeklyRotationTrackIds(context.Background(), 1, 2026, 10, 30)
	require.NoError(t, err)
	assert.Equal(t, []int32{202, 200, 201}, ids)
}

// weeklyRotationEngagers seeds `count` accounts, made `ageDays` ago with the
// given anti-abuse score, that each save trackId. Ids start at firstUserId.
func weeklyRotationEngagers(fixtures database.FixtureMap, trackId, firstUserId, count, ageDays, score int) {
	createdAt := time.Now().AddDate(0, 0, -ageDays)
	if _, ok := fixtures["saves"]; !ok {
		fixtures["saves"] = []map[string]any{}
	}
	for i := 0; i < count; i++ {
		userId := firstUserId + i
		handle := fmt.Sprintf("fan%d", userId)
		fixtures["users"] = append(fixtures["users"], map[string]any{
			"user_id": userId, "handle": handle, "handle_lc": handle,
			"wallet": "0x" + padWallet(userId), "created_at": createdAt,
		})
		fixtures["aggregate_user"] = append(fixtures["aggregate_user"], map[string]any{
			"user_id": userId, "follower_count": 0, "following_count": 0, "score": score,
		})
		fixtures["saves"] = append(fixtures["saves"], map[string]any{
			"user_id": userId, "save_item_id": trackId, "save_type": "track", "created_at": createdAt,
		})
	}
}

// A track liked mostly by fresh accounts is botted and stays out; one with
// the same engagement from established accounts stays in. A track with only
// a few fresh fans isn't judged.
func TestV1UsersWeeklyRotationDropsBottedEngagement(t *testing.T) {
	app := emptyTestApp(t)
	fixtures := weeklyRotationTrackFixtures([]map[string]any{
		{"track_id": 200, "title": "botted", "save_count": 1000},
		{"track_id": 201, "title": "real", "save_count": 30},
		{"track_id": 202, "title": "new artist", "save_count": 5},
		{"track_id": 203, "title": "flagged fans", "save_count": 1000},
	})
	weeklyRotationEngagers(fixtures, 200, 1000, 25, 3, 0)
	weeklyRotationEngagers(fixtures, 200, 1100, 2, 400, 0)
	weeklyRotationEngagers(fixtures, 201, 1200, 25, 400, 0)
	weeklyRotationEngagers(fixtures, 202, 1300, 5, 3, 0)
	weeklyRotationEngagers(fixtures, 203, 1400, 25, 400, -10)
	database.Seed(app.pool.Replicas[0], fixtures)

	year, week := weeklyrotation.Period(time.Now())
	ids, err := app.getWeeklyRotationTrackIds(context.Background(), 1, year, week, 30)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int32{201, 202}, ids)
}

// Owners the anti-abuse score has flagged never appear.
func TestV1UsersWeeklyRotationDropsFlaggedOwners(t *testing.T) {
	app := emptyTestApp(t)
	fixtures := weeklyRotationTrackFixtures([]map[string]any{
		{"track_id": 200, "title": "flagged owner", "save_count": 1000},
		{"track_id": 201, "title": "fine owner", "save_count": 10},
	})
	fixtures["aggregate_user"][1]["score"] = -100
	database.Seed(app.pool.Replicas[0], fixtures)

	ids, err := app.getWeeklyRotationTrackIds(context.Background(), 1, 2026, 10, 30)
	require.NoError(t, err)
	assert.Equal(t, []int32{201}, ids)
}
