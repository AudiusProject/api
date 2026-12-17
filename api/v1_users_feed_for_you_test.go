package api

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"api.audius.co/api/dbv1"
	"api.audius.co/database"
	"api.audius.co/trashid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// feedForYouItem mirrors the heterogenous feed envelope on the wire:
// {type, timestamp, item}. The item is left as raw JSON so tests can
// pick out whichever entity-shape fields they need.
type feedForYouItem struct {
	Type      string          `json:"type"`
	Timestamp time.Time       `json:"timestamp"`
	Item      json.RawMessage `json:"item"`
}

// feedForYouFixtures builds a small graph that exercises the in-network,
// trending, and underground candidate sources for BOTH tracks and
// playlists, plus the standard filters.
//
//	user 1 = me (the viewer)
//	user 2 = an artist I follow         -> in-network track + playlist
//	user 3 = an artist I do NOT follow  -> trending track + playlist
//	user 4 = an underground artist      -> underground track + playlist
//	user 7 = a deactivated artist       -> filter test
//	user 8 = saved artist               -> already-saved filter
func feedForYouFixtures() database.FixtureMap {
	now := time.Now()
	hoursAgo := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	users := []map[string]any{
		{"user_id": 1, "handle": "me", "handle_lc": "me", "wallet": "0x0000000000000000000000000000000000000001"},
		{"user_id": 2, "handle": "followed", "handle_lc": "followed", "wallet": "0x0000000000000000000000000000000000000002"},
		{"user_id": 3, "handle": "trending_artist", "handle_lc": "trending_artist", "wallet": "0x0000000000000000000000000000000000000003"},
		{"user_id": 4, "handle": "underground", "handle_lc": "underground", "wallet": "0x0000000000000000000000000000000000000004"},
		{"user_id": 7, "handle": "deactivated", "handle_lc": "deactivated", "wallet": "0x0000000000000000000000000000000000000007", "is_deactivated": true},
		{"user_id": 8, "handle": "saved_artist", "handle_lc": "saved_artist", "wallet": "0x0000000000000000000000000000000000000008"},
	}

	aggregateUser := []map[string]any{
		{"user_id": 1, "follower_count": 0, "following_count": 1},
		{"user_id": 2, "follower_count": 100, "following_count": 10},
		{"user_id": 3, "follower_count": 5000, "following_count": 200},
		{"user_id": 4, "follower_count": 100, "following_count": 50},
		{"user_id": 7, "follower_count": 0, "following_count": 0},
		{"user_id": 8, "follower_count": 200, "following_count": 50},
	}

	tracks := []map[string]any{
		{"track_id": 101, "owner_id": 2, "title": "in-network 1", "created_at": hoursAgo(2)},
		{"track_id": 102, "owner_id": 2, "title": "in-network 2", "created_at": hoursAgo(10)},
		{"track_id": 201, "owner_id": 3, "title": "trending", "created_at": hoursAgo(72)},
		{"track_id": 301, "owner_id": 4, "title": "underground", "created_at": hoursAgo(50)},
		{"track_id": 801, "owner_id": 8, "title": "already saved", "created_at": hoursAgo(100)},
		{"track_id": 701, "owner_id": 7, "title": "deactivated artist track", "created_at": hoursAgo(2)},
		{"track_id": 901, "owner_id": 2, "title": "unlisted", "created_at": hoursAgo(2), "is_unlisted": true},
		{"track_id": 902, "owner_id": 2, "title": "deleted", "created_at": hoursAgo(2), "is_delete": true},
	}

	playlists := []map[string]any{
		// In-network playlist: recent, by a user I follow.
		{"playlist_id": 1101, "playlist_owner_id": 2, "playlist_name": "in-network playlist", "is_album": false, "is_private": false, "playlist_contents": "{}", "created_at": hoursAgo(3), "updated_at": hoursAgo(3)},
		// Trending playlist by someone I don't follow.
		{"playlist_id": 1201, "playlist_owner_id": 3, "playlist_name": "trending playlist", "is_album": false, "is_private": false, "playlist_contents": "{}", "created_at": hoursAgo(96), "updated_at": hoursAgo(96)},
		// Underground playlist by sub-1500 follower artist.
		{"playlist_id": 1301, "playlist_owner_id": 4, "playlist_name": "underground playlist", "is_album": false, "is_private": false, "playlist_contents": "{}", "created_at": hoursAgo(60), "updated_at": hoursAgo(60)},
		// Already-saved playlist (should be filtered out).
		{"playlist_id": 1801, "playlist_owner_id": 8, "playlist_name": "already saved playlist", "is_album": false, "is_private": false, "playlist_contents": "{}", "created_at": hoursAgo(120), "updated_at": hoursAgo(120)},
		// Private playlist by a user I follow (should be filtered out).
		{"playlist_id": 1102, "playlist_owner_id": 2, "playlist_name": "private playlist", "is_album": false, "is_private": true, "playlist_contents": "{}", "created_at": hoursAgo(3), "updated_at": hoursAgo(3)},
		// Deleted playlist (should be filtered out).
		{"playlist_id": 1103, "playlist_owner_id": 2, "playlist_name": "deleted playlist", "is_album": false, "is_private": false, "playlist_contents": "{}", "created_at": hoursAgo(3), "updated_at": hoursAgo(3), "is_delete": true},
	}

	follows := []map[string]any{
		{"follower_user_id": 1, "followee_user_id": 2},
	}

	saves := []map[string]any{
		{"user_id": 1, "save_item_id": 801, "save_type": "track"},
		{"user_id": 1, "save_item_id": 1801, "save_type": "playlist"},
	}

	trackTrendingScores := []map[string]any{
		{"track_id": 201, "score": 9_000_000_000, "time_range": "week"},
		{"track_id": 301, "score": 5_000_000_000, "time_range": "week"},
	}

	playlistTrendingScores := []map[string]any{
		{"playlist_id": 1201, "type": "PLAYLISTS", "version": "pnagD", "time_range": "week", "score": 9_000_000_000.0},
		{"playlist_id": 1301, "type": "PLAYLISTS", "version": "pnagD", "time_range": "week", "score": 5_000_000_000.0},
	}

	aggregateTrack := []map[string]any{
		{"track_id": 101, "save_count": 5, "repost_count": 2},
		{"track_id": 102, "save_count": 1, "repost_count": 0},
		{"track_id": 201, "save_count": 100, "repost_count": 50},
		{"track_id": 301, "save_count": 30, "repost_count": 10},
	}

	aggregatePlaylist := []map[string]any{
		{"playlist_id": 1101, "is_album": false, "save_count": 4, "repost_count": 1},
		{"playlist_id": 1201, "is_album": false, "save_count": 80, "repost_count": 30},
		{"playlist_id": 1301, "is_album": false, "save_count": 20, "repost_count": 5},
	}

	return database.FixtureMap{
		"users":                    users,
		"aggregate_user":           aggregateUser,
		"tracks":                   tracks,
		"playlists":                playlists,
		"follows":                  follows,
		"saves":                    saves,
		"track_trending_scores":    trackTrendingScores,
		"playlist_trending_scores": playlistTrendingScores,
		"aggregate_track":          aggregateTrack,
		"aggregate_playlist":       aggregatePlaylist,
	}
}

// TestV1FeedForYou_RequiresValidUserId asserts the path :userId is
// validated by requireUserIdMiddleware — a junk hash id should be a 400,
// not silently treated as user 0.
func TestV1FeedForYou_RequiresValidUserId(t *testing.T) {
	app := emptyTestApp(t)
	status, _ := testGet(t, app, "/v1/users/not-a-real-id/feed/for-you")
	assert.Equal(t, 400, status)
}

// TestV1FeedForYou_EmptyFeedForNewUser asserts a brand-new user with no
// follows, no engagement, and no available candidates gets a 200 with an
// empty Data array — not a 500 or a crash. This is the cold-start case.
func TestV1FeedForYou_EmptyFeedForNewUser(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true

	// Only the viewer exists — no follows, no tracks, no trending rows,
	// no engagement. There's nothing for the pipeline to surface.
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"users": []map[string]any{
			{"user_id": 42, "handle": "newbie", "handle_lc": "newbie",
				"wallet": "0x0000000000000000000000000000000000000042"},
		},
	})

	var response struct {
		Data []feedForYouItem
	}
	path := "/v1/users/" + trashid.MustEncodeHashID(42) + "/feed/for-you"
	status, body := testGet(t, app, path, &response)
	require.Equal(t, 200, status, string(body))
	assert.Empty(t, response.Data, "new user with no graph should get an empty feed")
}

// TestV1FeedForYou_OldTrendingCandidateDoesNotUnderflow asserts that very old
// candidates decay to an effectively zero recency score instead of making
// PostgreSQL throw a numeric underflow from exp(...).
func TestV1FeedForYou_OldTrendingCandidateDoesNotUnderflow(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true

	fixtures := feedForYouFixtures()
	ancient := time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)
	fixtures["users"] = append(fixtures["users"], map[string]any{
		"user_id":   5,
		"handle":    "ancient_artist",
		"handle_lc": "ancient_artist",
		"wallet":    "0x0000000000000000000000000000000000000005",
	})
	fixtures["aggregate_user"] = append(fixtures["aggregate_user"], map[string]any{
		"user_id": 5, "follower_count": 5000, "following_count": 100,
	})
	fixtures["tracks"] = append(fixtures["tracks"], map[string]any{
		"track_id": 401, "owner_id": 5, "title": "ancient trending", "created_at": ancient,
	})
	fixtures["track_trending_scores"] = append(fixtures["track_trending_scores"], map[string]any{
		"track_id": 401, "score": 10_000_000_000, "time_range": "week",
	})
	database.Seed(app.pool.Replicas[0], fixtures)

	var resp struct {
		Data []feedForYouItem
	}
	path := fmt.Sprintf("/v1/users/%s/feed/for-you?limit=20", trashid.MustEncodeHashID(1))
	status, body := testGet(t, app, path, &resp)
	require.Equal(t, 200, status, string(body))
	assert.NotEmpty(t, resp.Data)
}

// TestV1FeedForYou_PaginationDoesNotRepeat asserts that two consecutive
// pages of the diversity-ordered list don't overlap on (type, id).
func TestV1FeedForYou_PaginationDoesNotRepeat(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], feedForYouFixtures())

	page := func(limit, offset int) []string {
		var resp struct {
			Data []feedForYouItem
		}
		path := fmt.Sprintf("/v1/users/%s/feed/for-you?limit=%d&offset=%d",
			trashid.MustEncodeHashID(1), limit, offset)
		status, body := testGet(t, app, path, &resp)
		require.Equal(t, 200, status, string(body))
		keys := make([]string, len(resp.Data))
		for i, it := range resp.Data {
			// Pull the id out of the wrapped track/playlist payload.
			var idHolder struct {
				ID         string `json:"id"`
				PlaylistID string `json:"playlist_id"`
				TrackID    string `json:"track_id"`
			}
			_ = json.Unmarshal(it.Item, &idHolder)
			id := idHolder.ID
			if id == "" {
				id = idHolder.PlaylistID
			}
			if id == "" {
				id = idHolder.TrackID
			}
			keys[i] = fmt.Sprintf("%s:%s", it.Type, id)
		}
		return keys
	}

	first := page(2, 0)
	second := page(2, 2)

	seen := map[string]bool{}
	for _, k := range first {
		seen[k] = true
	}
	for _, k := range second {
		assert.Falsef(t, seen[k], "item %s appeared on both pages", k)
	}
}

// TestV1FeedForYou_IncludesCollections asserts that with both tracks
// and playlists available across all three candidate sources, the feed
// surfaces a mix of types — not tracks-only.
func TestV1FeedForYou_IncludesCollections(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], feedForYouFixtures())

	var resp struct {
		Data []feedForYouItem
	}
	// Pull a wide page so all 3 in-network + 2 trending + 2 underground
	// playlists have a chance to land alongside the tracks.
	path := fmt.Sprintf("/v1/users/%s/feed/for-you?limit=20", trashid.MustEncodeHashID(1))
	status, body := testGet(t, app, path, &resp)
	require.Equal(t, 200, status, string(body))

	var (
		sawTrack    bool
		sawPlaylist bool
		ids         = map[string]bool{}
	)
	for _, it := range resp.Data {
		switch it.Type {
		case "track":
			sawTrack = true
		case "playlist":
			sawPlaylist = true
		}

		// Filtered/already-saved entities should never show up.
		var idHolder struct {
			PlaylistID string `json:"playlist_id"`
			TrackID    string `json:"track_id"`
		}
		_ = json.Unmarshal(it.Item, &idHolder)
		key := fmt.Sprintf("%s:%s%s", it.Type, idHolder.PlaylistID, idHolder.TrackID)
		ids[key] = true
	}
	assert.True(t, sawTrack, "expected at least one track in the for-you feed")
	assert.True(t, sawPlaylist, "expected at least one playlist in the for-you feed")
	assert.False(t, ids["playlist:"+trashid.MustEncodeHashID(1801)],
		"already-saved playlist 1801 must not appear")
	assert.False(t, ids["playlist:"+trashid.MustEncodeHashID(1102)],
		"private playlist 1102 must not appear")
	assert.False(t, ids["playlist:"+trashid.MustEncodeHashID(1103)],
		"deleted playlist 1103 must not appear")
	assert.False(t, ids["track:"+trashid.MustEncodeHashID(701)],
		"deactivated-owner track 701 must not appear")
}

// feedForYouTrackPositions fetches a wide page of the for-you feed for
// user 1 and returns the index of each track by raw track id (-1 if the
// track isn't on the page).
func feedForYouTrackPositions(t *testing.T, app *ApiServer, trackIds ...int32) map[int32]int {
	t.Helper()
	var resp struct {
		Data []feedForYouItem
	}
	path := fmt.Sprintf("/v1/users/%s/feed/for-you?limit=20", trashid.MustEncodeHashID(1))
	status, body := testGet(t, app, path, &resp)
	require.Equal(t, 200, status, string(body))

	positions := map[int32]int{}
	for _, id := range trackIds {
		positions[id] = -1
	}
	for i, it := range resp.Data {
		if it.Type != "track" {
			continue
		}
		var idHolder struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(it.Item, &idHolder)
		for _, id := range trackIds {
			if idHolder.ID == trashid.MustEncodeHashID(int(id)) {
				positions[id] = i
			}
		}
	}
	return positions
}

// TestV1FeedForYou_RepeatSuppressionDownranksPlayedTracks asserts that a
// track the viewer played in the last 7 days gets the 0.25x repeat
// penalty: track 101 normally outranks its sibling 102 (same owner,
// fresher, more engagement), but a recent play by user 1 should push it
// below 102 — while still keeping it in the feed.
func TestV1FeedForYou_RepeatSuppressionDownranksPlayedTracks(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true

	fixtures := feedForYouFixtures()
	fixtures["plays"] = []map[string]any{
		{"id": 1, "user_id": 1, "play_item_id": 101,
			"created_at": time.Now().Add(-2 * 24 * time.Hour)},
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	pos := feedForYouTrackPositions(t, app, 101, 102)
	require.NotEqual(t, -1, pos[102], "unplayed track 102 should be in the feed")
	require.NotEqual(t, -1, pos[101], "played track 101 should stay in the feed, just ranked lower")
	assert.Greater(t, pos[101], pos[102],
		"recently played track 101 should rank below unplayed sibling 102")
}

// TestV1FeedForYou_OldPlaysDoNotSuppress asserts the repeat penalty only
// looks back 14 days: a play from 20 days ago should leave track 101 in
// its natural position above 102.
func TestV1FeedForYou_OldPlaysDoNotSuppress(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true

	fixtures := feedForYouFixtures()
	fixtures["plays"] = []map[string]any{
		{"id": 1, "user_id": 1, "play_item_id": 101,
			"created_at": time.Now().Add(-20 * 24 * time.Hour)},
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	pos := feedForYouTrackPositions(t, app, 101, 102)
	require.NotEqual(t, -1, pos[101])
	require.NotEqual(t, -1, pos[102])
	assert.Less(t, pos[101], pos[102],
		"a 20-day-old play is outside the window and should not downrank track 101")
}

// feedForYouGenreFixtures returns the standard fixture graph with
// genres on the two in-network sibling tracks: 101 (the naturally
// stronger one) is Rock, 102 is Electronic. Track 666 is an old upload
// (outside every candidate window) that exists only to receive plays
// that shape the viewer's genre mix.
func feedForYouGenreFixtures() database.FixtureMap {
	fixtures := feedForYouFixtures()
	for _, tr := range fixtures["tracks"] {
		switch tr["track_id"] {
		case 101:
			tr["genre"] = "Rock"
		case 102:
			tr["genre"] = "Electronic"
		}
	}
	fixtures["tracks"] = append(fixtures["tracks"], map[string]any{
		"track_id": 666, "owner_id": 3, "title": "old electronic upload",
		"genre":      "Electronic",
		"created_at": time.Now().Add(-100 * 24 * time.Hour),
	})
	return fixtures
}

// TestV1FeedForYou_GenreAffinityBoostsFavoredGenre asserts the
// genre_affinity multiplier: the viewer's recent plays are 100%
// Electronic, so Electronic track 102 (1.30x) should outrank its
// naturally-stronger Rock sibling 101 (0.85x, unfamiliar genre) —
// while 101 stays in the feed rather than being filtered.
func TestV1FeedForYou_GenreAffinityBoostsFavoredGenre(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true

	fixtures := feedForYouGenreFixtures()
	// Plays of old track 666 build an all-Electronic genre profile.
	// 666 is 100 days old: outside the artist-affinity 90-day window
	// and outside every candidate source, so the only signal these
	// plays add is genre. The plays are 30+ days old so the repeat
	// penalty (14-day window) is not in play either.
	// 12 plays: enough to clear the cold-start threshold.
	plays := make([]map[string]any, 0, 12)
	for i := 0; i < 12; i++ {
		plays = append(plays, map[string]any{
			"id": i + 1, "user_id": 1, "play_item_id": 666,
			"created_at": time.Now().Add(-time.Duration(30+i) * 24 * time.Hour),
		})
	}
	fixtures["plays"] = plays
	database.Seed(app.pool.Replicas[0], fixtures)

	pos := feedForYouTrackPositions(t, app, 101, 102)
	require.NotEqual(t, -1, pos[102], "favored-genre track 102 should be in the feed")
	require.NotEqual(t, -1, pos[101],
		"unfamiliar-genre track 101 should stay in the feed, just ranked lower")
	assert.Greater(t, pos[101], pos[102],
		"Electronic track 102 should outrank Rock sibling 101 for an all-Electronic listener")
}

// TestV1FeedForYou_GenreAffinityNeutralOnColdStart asserts that a user
// with no play history gets no genre boost or penalty: 101 keeps its
// natural position above 102 even though genres differ.
func TestV1FeedForYou_GenreAffinityNeutralOnColdStart(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true

	database.Seed(app.pool.Replicas[0], feedForYouGenreFixtures())

	pos := feedForYouTrackPositions(t, app, 101, 102)
	require.NotEqual(t, -1, pos[101])
	require.NotEqual(t, -1, pos[102])
	assert.Less(t, pos[101], pos[102],
		"with no play history genre_affinity must be neutral; 101 keeps its natural rank")
}

// TestV1FeedForYou_PerArtistCapIsShared asserts that max_per_artist
// applies across both tracks and playlists for the same owner — the
// diversity cap is shared, not per-type. User 2 (followed) has 2 tracks
// and 1 in-network playlist; with max_per_artist=1 we should see at
// most 1 item from user 2 on a page.
func TestV1FeedForYou_PerArtistCapIsShared(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], feedForYouFixtures())

	var (
		_ dbv1.Track    // keep import alive even if Track shape is unused below
		_ dbv1.Playlist // ditto for Playlist
		_ = time.Time{} //
	)

	var resp struct {
		Data []feedForYouItem
	}
	path := fmt.Sprintf("/v1/users/%s/feed/for-you?limit=20&max_per_artist=1",
		trashid.MustEncodeHashID(1))
	status, body := testGet(t, app, path, &resp)
	require.Equal(t, 200, status, string(body))

	// Count entities authored by user 2. Track owner is `user_id`;
	// playlist owner is `user.user_id` inside the wrapped user object on
	// playlists. To stay schema-agnostic in this test we pull the owner
	// hash id out of either `user.id` (playlist shape) or `user.id`
	// (track shape) — both pin owner_id to the same nested user.
	type idHolder struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	user2 := trashid.MustEncodeHashID(2)
	var fromUser2 int
	for _, it := range resp.Data {
		var h idHolder
		_ = json.Unmarshal(it.Item, &h)
		if h.User.ID == user2 {
			fromUser2++
		}
	}
	assert.LessOrEqualf(t, fromUser2, 1,
		"max_per_artist=1 should produce at most 1 item from user 2 across track+playlist, got %d",
		fromUser2)
}

// coldStartTrendingFixtures seeds a viewer (user 1) with no follows and
// no plays, and a live trending list that is mostly electronic, like
// production: six electronic-family tracks with the highest scores, then
// two Hip-Hop/Rap and two Rock tracks. Every row carries a genre, the
// way the live trending job writes them.
func coldStartTrendingFixtures() database.FixtureMap {
	now := time.Now()
	type tr struct {
		id    int
		genre string
		saves int
	}
	list := []tr{
		{1001, "Electronic", 900}, {1002, "Dubstep", 850}, {1003, "House", 800},
		{1004, "Techno", 750}, {1005, "Electronic", 700}, {1006, "Trap", 650},
		{1007, "Hip-Hop/Rap", 300}, {1008, "Hip-Hop/Rap", 250},
		{1009, "Rock", 200}, {1010, "Rock", 150},
	}
	users := []map[string]any{
		{"user_id": 1, "handle": "newbie", "handle_lc": "newbie", "wallet": "0x0000000000000000000000000000000000000001"},
	}
	aggUsers := []map[string]any{{"user_id": 1, "follower_count": 0, "following_count": 1}}
	tracks := []map[string]any{}
	scores := []map[string]any{}
	aggTracks := []map[string]any{}
	aggPlays := []map[string]any{}
	for i, x := range list {
		owner := 100 + i
		handle := fmt.Sprintf("artist%d", owner)
		users = append(users, map[string]any{
			"user_id": owner, "handle": handle, "handle_lc": handle,
			"wallet": fmt.Sprintf("0x%040d", owner),
		})
		aggUsers = append(aggUsers, map[string]any{"user_id": owner, "follower_count": 5000, "following_count": 100})
		tracks = append(tracks, map[string]any{
			"track_id": x.id, "owner_id": owner, "title": fmt.Sprintf("t%d", x.id),
			"genre": x.genre, "created_at": now.Add(-time.Duration(72+i) * time.Hour),
		})
		scores = append(scores, map[string]any{
			"track_id": x.id, "genre": x.genre, "time_range": "week",
			"score": float64(10_000 - i),
		})
		aggTracks = append(aggTracks, map[string]any{"track_id": x.id, "save_count": x.saves, "repost_count": 0})
		aggPlays = append(aggPlays, map[string]any{"play_item_id": x.id, "count": x.saves * 10})
	}
	return database.FixtureMap{
		"users":                 users,
		"aggregate_user":        aggUsers,
		"tracks":                tracks,
		"track_trending_scores": scores,
		"aggregate_track":       aggTracks,
		"aggregate_plays":       aggPlays,
	}
}

func feedForYouTrackIDs(t *testing.T, app *ApiServer, query string) []int32 {
	t.Helper()
	var resp struct {
		Data []feedForYouItem
	}
	path := fmt.Sprintf("/v1/users/%s/feed/for-you?limit=20%s", trashid.MustEncodeHashID(1), query)
	status, body := testGet(t, app, path, &resp)
	require.Equal(t, 200, status, string(body))
	ids := []int32{}
	for _, it := range resp.Data {
		if it.Type != "track" {
			continue
		}
		var tr struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(it.Item, &tr))
		id, err := trashid.DecodeHashId(tr.ID)
		require.NoError(t, err)
		ids = append(ids, int32(id))
	}
	return ids
}

// TestV1FeedForYou_ReadsLiveTrendingRows asserts trending candidates come
// from rows that carry a genre. Those are the live trending list; the
// null-genre rows in production are years-old leftovers, and reading only
// those gave new users a feed of 5-6-year-old tracks.
func TestV1FeedForYou_ReadsLiveTrendingRows(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], coldStartTrendingFixtures())

	ids := feedForYouTrackIDs(t, app, "")
	assert.Len(t, ids, 10, "every live trending track should reach a brand-new user")
}

// TestV1FeedForYou_ColdStartSpreadsGenres asserts a new user's first page
// alternates genre families instead of opening with six electronic tracks
// in a row.
func TestV1FeedForYou_ColdStartSpreadsGenres(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], coldStartTrendingFixtures())

	ids := feedForYouTrackIDs(t, app, "")
	require.GreaterOrEqual(t, len(ids), 5)
	electronic := map[int32]bool{1001: true, 1002: true, 1003: true, 1004: true, 1005: true, 1006: true}
	n := 0
	for _, id := range ids[:5] {
		if electronic[id] {
			n++
		}
	}
	assert.LessOrEqual(t, n, 3, "first five should not be mostly electronic: %v", ids)
}

// TestV1FeedForYou_ColdStartBoostsSignupGenres asserts genres passed as
// ?genre= lead a new user's feed.
func TestV1FeedForYou_ColdStartBoostsSignupGenres(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], coldStartTrendingFixtures())

	ids := feedForYouTrackIDs(t, app, "&genre=Rock&genre=Jazz")
	require.NotEmpty(t, ids)
	assert.Contains(t, []int32{1009, 1010}, ids[0], "a Rock track should lead: %v", ids)
}

// TestV1FeedForYou_CoSavedSource asserts tracks saved by people who
// saved the same track as me reach my feed, even when they are not
// trending and I don't follow their artist.
func TestV1FeedForYou_CoSavedSource(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true

	now := time.Now()
	users := []map[string]any{}
	for _, id := range []int{1, 10, 11, 12, 13} {
		h := fmt.Sprintf("u%d", id)
		users = append(users, map[string]any{"user_id": id, "handle": h, "handle_lc": h, "wallet": fmt.Sprintf("0x%040d", id)})
	}
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"users": users,
		"tracks": []map[string]any{
			{"track_id": 501, "owner_id": 10, "title": "seed", "created_at": now.Add(-48 * time.Hour)},
			{"track_id": 502, "owner_id": 13, "title": "co-saved", "created_at": now.Add(-96 * time.Hour)},
			{"track_id": 503, "owner_id": 13, "title": "saved once", "created_at": now.Add(-96 * time.Hour)},
		},
		"saves": []map[string]any{
			{"user_id": 1, "save_item_id": 501, "save_type": "track"},
			{"user_id": 11, "save_item_id": 501, "save_type": "track"},
			{"user_id": 12, "save_item_id": 501, "save_type": "track"},
			{"user_id": 11, "save_item_id": 502, "save_type": "track"},
			{"user_id": 12, "save_item_id": 502, "save_type": "track"},
			{"user_id": 11, "save_item_id": 503, "save_type": "track"},
		},
		"aggregate_plays": []map[string]any{
			{"play_item_id": 502, "count": 500},
			{"play_item_id": 503, "count": 500},
		},
	})

	ids := feedForYouTrackIDs(t, app, "")
	assert.Contains(t, ids, int32(502))
	assert.NotContains(t, ids, int32(503), "a track only one co-saver saved is too weak a signal")
	assert.NotContains(t, ids, int32(501), "already saved")
}

// TestV1FeedForYou_FollowedRepostsSource asserts tracks reposted in the
// last 14 days by someone I follow reach my feed, like a new user who only
// follows the Audius account. Un-reposted and older reposts don't.
func TestV1FeedForYou_FollowedRepostsSource(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true

	now := time.Now()
	users := []map[string]any{}
	for _, id := range []int{1, 51, 60} {
		h := fmt.Sprintf("u%d", id)
		users = append(users, map[string]any{"user_id": id, "handle": h, "handle_lc": h, "wallet": fmt.Sprintf("0x%040d", id)})
	}
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"users":   users,
		"follows": []map[string]any{{"follower_user_id": 1, "followee_user_id": 51}},
		"tracks": []map[string]any{
			{"track_id": 601, "owner_id": 60, "title": "reposted", "created_at": now.Add(-20 * 24 * time.Hour)},
			{"track_id": 602, "owner_id": 60, "title": "un-reposted", "created_at": now.Add(-20 * 24 * time.Hour)},
			{"track_id": 603, "owner_id": 60, "title": "old repost", "created_at": now.Add(-40 * 24 * time.Hour)},
		},
		"reposts": []map[string]any{
			{"user_id": 51, "repost_type": "track", "repost_item_id": 601, "created_at": now.Add(-2 * time.Hour)},
			{"user_id": 51, "repost_type": "track", "repost_item_id": 602, "created_at": now.Add(-2 * time.Hour), "is_delete": true},
			{"user_id": 51, "repost_type": "track", "repost_item_id": 603, "created_at": now.Add(-30 * 24 * time.Hour)},
		},
	})

	ids := feedForYouTrackIDs(t, app, "")
	assert.Contains(t, ids, int32(601))
	assert.NotContains(t, ids, int32(602))
	assert.NotContains(t, ids, int32(603))
}

// TestV1FeedForYou_PagesReuseTheRankedPool asserts that once a user's
// pool is ranked, later requests page through that same pool instead of
// re-running the ranking query, until the cache entry goes away.
func TestV1FeedForYou_PagesReuseTheRankedPool(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], feedForYouFixtures())

	trackIds := func() []string {
		var resp struct {
			Data []feedForYouItem
		}
		path := fmt.Sprintf("/v1/users/%s/feed/for-you?limit=50", trashid.MustEncodeHashID(1))
		status, body := testGet(t, app, path, &resp)
		require.Equal(t, 200, status, string(body))
		ids := []string{}
		for _, it := range resp.Data {
			if it.Type != "track" {
				continue
			}
			var track struct {
				ID string `json:"id"`
			}
			require.NoError(t, json.Unmarshal(it.Item, &track))
			ids = append(ids, track.ID)
		}
		return ids
	}

	before := trackIds()
	require.NotEmpty(t, before)

	newTrackId := trashid.MustEncodeHashID(103)
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"tracks": []map[string]any{
			{"track_id": 103, "owner_id": 2, "title": "in-network 3", "created_at": time.Now().Add(-time.Hour)},
		},
	})

	assert.Equal(t, before, trackIds(), "a cached pool is served as ranked")

	app.forYouCache.Clear()
	assert.Contains(t, trackIds(), newTrackId, "a fresh ranking picks up the new upload")
}
