package api

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"api.audius.co/database"
	"api.audius.co/trashid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func relatedTrackIDs(t *testing.T, app *ApiServer, seed int, query string) []int32 {
	t.Helper()
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		}
	}
	path := fmt.Sprintf("/v1/tracks/%s/related?limit=50%s", trashid.MustEncodeHashID(seed), query)
	status, body := testGet(t, app, path, &resp)
	require.Equal(t, 200, status, string(body))
	ids := []int32{}
	for _, tr := range resp.Data {
		id, err := trashid.DecodeHashId(tr.ID)
		require.NoError(t, err)
		ids = append(ids, int32(id))
	}
	return ids
}

func relatedTestUsers(ids ...int) []map[string]any {
	users := []map[string]any{}
	for _, id := range ids {
		h := fmt.Sprintf("u%d", id)
		users = append(users, map[string]any{"user_id": id, "handle": h, "handle_lc": h, "wallet": fmt.Sprintf("0x%040d", id), "created_at": time.Now().AddDate(-1, 0, 0)})
	}
	return users
}

// Users 11-14 saved the seed 701. What else they saved decides the order:
// 702 (3 of them) before 703 (2 of them); 704 (1 of them) is too weak a
// signal; 705 was co-saved but has too few plays to rule out a save farm.
// Then the seed artist's other tracks, then genre trending.
func relatedFixtures() database.FixtureMap {
	now := time.Now()
	tracks := []map[string]any{
		{"track_id": 701, "owner_id": 10, "title": "seed", "genre": "House"},
		{"track_id": 702, "owner_id": 20, "title": "co-saved by 3", "genre": "Techno"},
		{"track_id": 703, "owner_id": 21, "title": "co-saved by 2", "genre": "Techno"},
		{"track_id": 704, "owner_id": 22, "title": "co-saved by 1", "genre": "Techno"},
		{"track_id": 705, "owner_id": 23, "title": "co-saved, few plays", "genre": "Techno"},
		{"track_id": 706, "owner_id": 10, "title": "same artist", "genre": "House"},
		{"track_id": 707, "owner_id": 30, "title": "house trending", "genre": "House"},
		{"track_id": 708, "owner_id": 31, "title": "rock trending", "genre": "Rock"},
		{"track_id": 709, "owner_id": 20, "title": "deleted", "genre": "House", "is_delete": true},
	}
	saves := []map[string]any{}
	for _, u := range []int{11, 12, 13, 14} {
		saves = append(saves, map[string]any{"user_id": u, "save_item_id": 701, "save_type": "track"})
	}
	for _, s := range [][2]int{{11, 702}, {12, 702}, {13, 702}, {11, 703}, {12, 703}, {11, 704}, {11, 705}, {12, 705}, {11, 709}, {12, 709}} {
		saves = append(saves, map[string]any{"user_id": s[0], "save_item_id": s[1], "save_type": "track", "created_at": now.Add(-time.Hour)})
	}
	plays := []map[string]any{}
	for _, id := range []int{702, 703, 704, 706, 707, 708, 709} {
		plays = append(plays, map[string]any{"play_item_id": id, "count": 500})
	}
	plays = append(plays, map[string]any{"play_item_id": 705, "count": 10})
	return database.FixtureMap{
		"users":           relatedTestUsers(1, 10, 11, 12, 13, 14, 20, 21, 22, 23, 30, 31),
		"tracks":          tracks,
		"saves":           saves,
		"aggregate_plays": plays,
		"aggregate_track": []map[string]any{
			{"track_id": 702, "save_count": 3},
			{"track_id": 703, "save_count": 2},
		},
		"track_trending_scores": []map[string]any{
			{"track_id": 707, "genre": "House", "score": 100, "time_range": "week"},
			{"track_id": 708, "genre": "Rock", "score": 90, "time_range": "week"},
			{"track_id": 701, "genre": "House", "score": 80, "time_range": "week"},
		},
	}
}

func TestV1TrackRelated_RanksCoSavedFirst(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], relatedFixtures())

	ids := relatedTrackIDs(t, app, 701, "")
	assert.Equal(t, []int32{702, 703, 706, 707, 708}, ids)
}

func TestV1TrackRelated_SkipsExclusionsAndRecentPlays(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], relatedFixtures())
	// Seeded after the aggregates: a play insert bumps aggregate_plays.
	database.Seed(app.pool.Replicas[0], database.FixtureMap{"plays": {
		{"id": 1, "user_id": 1, "play_item_id": 703, "created_at": time.Now().Add(-time.Hour)},
		{"id": 2, "user_id": 1, "play_item_id": 706, "created_at": time.Now().Add(-30 * 24 * time.Hour)},
	}})

	query := fmt.Sprintf("&exclusion_list=%s&exclusion_list=%d&user_id=%s",
		trashid.MustEncodeHashID(702), 707, trashid.MustEncodeHashID(1))
	ids := relatedTrackIDs(t, app, 701, query)
	assert.Equal(t, []int32{706, 708}, ids, "702 and 707 excluded; 703 played this week; 706 played a month ago is fine")
}

func TestV1TrackRelated_CapsTracksPerArtist(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	fixtures := relatedFixtures()
	for i := 0; i < 4; i++ {
		id := 720 + i
		fixtures["tracks"] = append(fixtures["tracks"], map[string]any{"track_id": id, "owner_id": 10, "title": fmt.Sprintf("more %d", i), "genre": "House"})
		fixtures["aggregate_plays"] = append(fixtures["aggregate_plays"], map[string]any{"play_item_id": id, "count": 1000 + i})
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	ids := relatedTrackIDs(t, app, 701, "")
	n := 0
	for _, id := range ids {
		if id == 706 || (id >= 720 && id <= 723) {
			n++
		}
	}
	assert.Equal(t, 2, n, "the seed artist gets two tracks at most: %v", ids)
}

func TestV1TrackRelated_Paging(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], relatedFixtures())

	var resp struct {
		Data []struct {
			ID string `json:"id"`
		}
	}
	status, body := testGet(t, app, fmt.Sprintf("/v1/tracks/%s/related?limit=2&offset=2", trashid.MustEncodeHashID(701)), &resp)
	require.Equal(t, 200, status, string(body))
	require.Len(t, resp.Data, 2)
	assert.Equal(t, trashid.MustEncodeHashID(706), resp.Data[0].ID)
	assert.Equal(t, trashid.MustEncodeHashID(707), resp.Data[1].ID)
}

func TestV1TracksRecommended_HonorsExclusionList(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	database.Seed(app.pool.Replicas[0], relatedFixtures())

	var resp struct {
		Data []struct {
			ID string `json:"id"`
		}
	}
	path := fmt.Sprintf("/v1/tracks/recommended?genre=House&limit=10&exclusion_list=%d", 707)
	status, body := testGet(t, app, path, &resp)
	require.Equal(t, 200, status, string(body))
	require.Len(t, resp.Data, 1)
	assert.Equal(t, trashid.MustEncodeHashID(701), resp.Data[0].ID)
}

// Fans 11 and 12 saved the seed 701 and 740. Fans 15-18 also saved the
// seed, but they save everything, so their shared pick 741 comes after 740
// even though more of them saved it.
func TestV1TrackRelated_LightSaversOutweighHeavySavers(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	fixtures := relatedFixtures()
	fixtures["users"] = append(fixtures["users"], relatedTestUsers(15, 16, 17, 18, 40, 41)...)
	fixtures["tracks"] = append(fixtures["tracks"],
		map[string]any{"track_id": 740, "owner_id": 40, "title": "light savers", "genre": "Pop"},
		map[string]any{"track_id": 741, "owner_id": 41, "title": "heavy savers", "genre": "Pop"},
	)
	for _, u := range []int{11, 12} {
		fixtures["saves"] = append(fixtures["saves"], map[string]any{"user_id": u, "save_item_id": 740, "save_type": "track", "created_at": time.Now().Add(-time.Hour)})
	}
	for _, u := range []int{15, 16, 17, 18} {
		fixtures["saves"] = append(fixtures["saves"],
			map[string]any{"user_id": u, "save_item_id": 701, "save_type": "track"},
			map[string]any{"user_id": u, "save_item_id": 741, "save_type": "track", "created_at": time.Now().Add(-time.Hour)},
		)
	}
	fixtures["aggregate_plays"] = append(fixtures["aggregate_plays"],
		map[string]any{"play_item_id": 740, "count": 500},
		map[string]any{"play_item_id": 741, "count": 500},
	)
	database.Seed(app.pool.Replicas[0], fixtures)
	// The save triggers count each fan's saves; give 15-18 a big history.
	_, err := app.pool.Replicas[0].Exec(t.Context(), `UPDATE aggregate_user SET track_save_count = 5000 WHERE user_id IN (15, 16, 17, 18)`)
	require.NoError(t, err)

	ids := relatedTrackIDs(t, app, 701, "")
	require.Contains(t, ids, int32(740))
	require.Contains(t, ids, int32(741))
	assert.Less(t, slices.Index(ids, int32(740)), slices.Index(ids, int32(741)), "%v", ids)
}

// Fans who are flagged, new or save at farm volume aren't read at all, so
// what only they co-saved never shows up as co-saved.
func TestV1TrackRelated_SkipsUntrustedFans(t *testing.T) {
	for name, sql := range map[string]string{
		"flagged":     `UPDATE aggregate_user SET score = -1 WHERE user_id IN (15, 16)`,
		"new account": `UPDATE users SET created_at = NOW() - INTERVAL '3 days' WHERE user_id IN (15, 16)`,
		"farm volume": `UPDATE aggregate_user SET repost_count = 40000 WHERE user_id IN (15, 16)`,
	} {
		t.Run(name, func(t *testing.T) {
			app := emptyTestApp(t)
			app.skipAuthCheck = true
			fixtures := relatedFixtures()
			fixtures["users"] = append(fixtures["users"], relatedTestUsers(15, 16, 42)...)
			fixtures["tracks"] = append(fixtures["tracks"], map[string]any{"track_id": 742, "owner_id": 42, "title": "only untrusted fans", "genre": "Pop"})
			for _, u := range []int{15, 16} {
				fixtures["saves"] = append(fixtures["saves"],
					map[string]any{"user_id": u, "save_item_id": 701, "save_type": "track"},
					map[string]any{"user_id": u, "save_item_id": 742, "save_type": "track", "created_at": time.Now().Add(-time.Hour)},
				)
			}
			fixtures["aggregate_plays"] = append(fixtures["aggregate_plays"], map[string]any{"play_item_id": 742, "count": 500})
			database.Seed(app.pool.Replicas[0], fixtures)

			require.Equal(t, int32(742), relatedTrackIDs(t, app, 701, "")[0], "trusted, 742 is the top co-saved pick")

			_, err := app.pool.Replicas[0].Exec(t.Context(), sql)
			require.NoError(t, err)
			assert.Equal(t, []int32{702, 703, 706, 707, 708}, relatedTrackIDs(t, app, 701, ""))
		})
	}
}

// 743 (House, like the seed) and 744 (Pop) were co-saved by the same fans
// and are equally popular; the seed's genre goes first.
func TestV1TrackRelated_PrefersSeedGenre(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	fixtures := relatedFixtures()
	fixtures["users"] = append(fixtures["users"], relatedTestUsers(43, 44)...)
	fixtures["tracks"] = append(fixtures["tracks"],
		map[string]any{"track_id": 743, "owner_id": 43, "title": "house", "genre": "House"},
		map[string]any{"track_id": 744, "owner_id": 44, "title": "pop", "genre": "Pop"},
	)
	for _, u := range []int{13, 14} {
		for _, id := range []int{743, 744} {
			fixtures["saves"] = append(fixtures["saves"], map[string]any{"user_id": u, "save_item_id": id, "save_type": "track", "created_at": time.Now().Add(-time.Hour)})
		}
	}
	for _, id := range []int{743, 744} {
		fixtures["aggregate_plays"] = append(fixtures["aggregate_plays"], map[string]any{"play_item_id": id, "count": 500})
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	ids := relatedTrackIDs(t, app, 701, "")
	require.Contains(t, ids, int32(743))
	require.Contains(t, ids, int32(744))
	assert.Less(t, slices.Index(ids, int32(743)), slices.Index(ids, int32(744)), "%v", ids)
}

// 745 and 746 were co-saved by the same fans. 745 has 150 saves and reposts
// on 200 plays, the shape of a save-and-repost ring, so it's left out. 746
// has 60 on 80 plays, too few to judge, so it stays.
func TestV1TrackRelated_SkipsEngagementWithoutListening(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	fixtures := relatedFixtures()
	fixtures["users"] = append(fixtures["users"], relatedTestUsers(45, 46)...)
	fixtures["tracks"] = append(fixtures["tracks"],
		map[string]any{"track_id": 745, "owner_id": 45, "title": "ring", "genre": "Techno"},
		map[string]any{"track_id": 746, "owner_id": 46, "title": "small", "genre": "Techno"},
	)
	for _, u := range []int{13, 14} {
		for _, id := range []int{745, 746} {
			fixtures["saves"] = append(fixtures["saves"], map[string]any{"user_id": u, "save_item_id": id, "save_type": "track", "created_at": time.Now().Add(-time.Hour)})
		}
	}
	fixtures["aggregate_track"] = append(fixtures["aggregate_track"],
		map[string]any{"track_id": 745, "save_count": 150},
		map[string]any{"track_id": 746, "save_count": 60},
	)
	fixtures["aggregate_plays"] = append(fixtures["aggregate_plays"],
		map[string]any{"play_item_id": 745, "count": 200},
		map[string]any{"play_item_id": 746, "count": 80},
	)
	database.Seed(app.pool.Replicas[0], fixtures)

	ids := relatedTrackIDs(t, app, 701, "")
	assert.NotContains(t, ids, int32(745))
	assert.Contains(t, ids, int32(746))
}

// Fans 13 and 14 co-saved 750 and 751 with the seed. Each case makes those
// two picks look botted the way trending would judge them.
func TestV1TrackRelated_SkipsBottedPicks(t *testing.T) {
	engagers := func(fixtures database.FixtureMap, from, n int, created time.Time, ids ...int) {
		for u := from; u < from+n; u++ {
			fixtures["users"] = append(fixtures["users"], map[string]any{"user_id": u, "handle": fmt.Sprintf("u%d", u), "handle_lc": fmt.Sprintf("u%d", u), "wallet": fmt.Sprintf("0x%040d", u), "created_at": created})
			for _, id := range ids {
				fixtures["saves"] = append(fixtures["saves"], map[string]any{"user_id": u, "save_item_id": id, "save_type": "track", "created_at": time.Now().Add(-24 * time.Hour)})
			}
		}
	}
	yearAgo := time.Now().AddDate(-1, 0, 0)
	for name, tc := range map[string]struct {
		setup func(database.FixtureMap)
		sql   string
	}{
		"ring": {setup: func(f database.FixtureMap) {
			engagers(f, 2000, 160, yearAgo, 750, 751) // the same 160 accounts on both owners' tracks
		}},
		"new accounts": {setup: func(f database.FixtureMap) {
			engagers(f, 2000, 30, time.Now().AddDate(0, 0, -3), 750)
			engagers(f, 3000, 30, time.Now().AddDate(0, 0, -3), 751)
		}},
		"flagged owner": {sql: `UPDATE aggregate_user SET score = -1 WHERE user_id IN (50, 51)`},
	} {
		t.Run(name, func(t *testing.T) {
			app := emptyTestApp(t)
			app.skipAuthCheck = true
			fixtures := relatedFixtures()
			fixtures["users"] = append(fixtures["users"], relatedTestUsers(50, 51)...)
			fixtures["tracks"] = append(fixtures["tracks"],
				map[string]any{"track_id": 750, "owner_id": 50, "title": "a", "genre": "Techno"},
				map[string]any{"track_id": 751, "owner_id": 51, "title": "b", "genre": "Techno"},
			)
			for _, u := range []int{13, 14} {
				for _, id := range []int{750, 751} {
					fixtures["saves"] = append(fixtures["saves"], map[string]any{"user_id": u, "save_item_id": id, "save_type": "track", "created_at": time.Now().Add(-time.Hour)})
				}
			}
			for _, id := range []int{750, 751} {
				fixtures["aggregate_plays"] = append(fixtures["aggregate_plays"], map[string]any{"play_item_id": id, "count": 5000})
			}
			if tc.setup != nil {
				tc.setup(fixtures)
			}
			database.Seed(app.pool.Replicas[0], fixtures)
			if tc.sql != "" {
				_, err := app.pool.Replicas[0].Exec(t.Context(), tc.sql)
				require.NoError(t, err)
			}

			ids := relatedTrackIDs(t, app, 701, "")
			assert.NotContains(t, ids, int32(750))
			assert.NotContains(t, ids, int32(751))
		})
	}
}

// 160 established accounts saved 750 and only half of them also saved 751,
// so neither is a ring and both stay.
func TestV1TrackRelated_KeepsRealFans(t *testing.T) {
	app := emptyTestApp(t)
	app.skipAuthCheck = true
	fixtures := relatedFixtures()
	fixtures["users"] = append(fixtures["users"], relatedTestUsers(50, 51)...)
	fixtures["tracks"] = append(fixtures["tracks"],
		map[string]any{"track_id": 750, "owner_id": 50, "title": "a", "genre": "Techno"},
		map[string]any{"track_id": 751, "owner_id": 51, "title": "b", "genre": "Techno"},
	)
	for u := 2000; u < 2160; u++ {
		fixtures["users"] = append(fixtures["users"], relatedTestUsers(u)...)
		fixtures["saves"] = append(fixtures["saves"], map[string]any{"user_id": u, "save_item_id": 750, "save_type": "track", "created_at": time.Now().Add(-24 * time.Hour)})
		if u%2 == 0 {
			fixtures["saves"] = append(fixtures["saves"], map[string]any{"user_id": u, "save_item_id": 751, "save_type": "track", "created_at": time.Now().Add(-24 * time.Hour)})
		}
	}
	for _, u := range []int{13, 14} {
		for _, id := range []int{750, 751} {
			fixtures["saves"] = append(fixtures["saves"], map[string]any{"user_id": u, "save_item_id": id, "save_type": "track", "created_at": time.Now().Add(-time.Hour)})
		}
	}
	for _, id := range []int{750, 751} {
		fixtures["aggregate_plays"] = append(fixtures["aggregate_plays"], map[string]any{"play_item_id": id, "count": 5000})
	}
	database.Seed(app.pool.Replicas[0], fixtures)

	ids := relatedTrackIDs(t, app, 701, "")
	assert.Contains(t, ids, int32(750))
	assert.Contains(t, ids, int32(751))
}

// Fans 13 and 14 saved the seed 701 and also 760. Whether 760 counts
// depends on who they follow: a ring account's follows are mostly other
// accounts that signed up within days of each other.
func TestV1TrackRelated_SkipsRingFans(t *testing.T) {
	ringStart := time.Now().AddDate(-1, -2, 0)
	for name, tc := range map[string]struct {
		follows int
		created func(i int) time.Time
		want    bool
	}{
		"ring":               {follows: 60, created: func(i int) time.Time { return ringStart.Add(time.Duration(i%10) * 24 * time.Hour) }, want: false},
		"follows span years": {follows: 60, created: func(i int) time.Time { return ringStart.AddDate(0, 0, -14*i) }, want: true},
		"too few follows":    {follows: 40, created: func(i int) time.Time { return ringStart }, want: true},
		"a third from one cohort": {follows: 60, created: func(i int) time.Time {
			if i < 20 {
				return ringStart
			}
			return ringStart.AddDate(0, 0, -14*i)
		}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			app := emptyTestApp(t)
			app.skipAuthCheck = true
			fixtures := relatedFixtures()
			fixtures["users"] = append(fixtures["users"], relatedTestUsers(60)...)
			fixtures["tracks"] = append(fixtures["tracks"],
				map[string]any{"track_id": 760, "owner_id": 60, "title": "co-saved by ring", "genre": "Techno"},
			)
			fixtures["aggregate_plays"] = append(fixtures["aggregate_plays"], map[string]any{"play_item_id": 760, "count": 500})
			fixtures["follows"] = []map[string]any{}
			for i := 0; i < tc.follows; i++ {
				u := 3000 + i
				h := fmt.Sprintf("u%d", u)
				fixtures["users"] = append(fixtures["users"], map[string]any{"user_id": u, "handle": h, "handle_lc": h, "wallet": fmt.Sprintf("0x%040d", u), "created_at": tc.created(i)})
				for _, fan := range []int{13, 14} {
					fixtures["follows"] = append(fixtures["follows"], map[string]any{"follower_user_id": fan, "followee_user_id": u})
				}
			}
			for _, fan := range []int{13, 14} {
				fixtures["saves"] = append(fixtures["saves"], map[string]any{"user_id": fan, "save_item_id": 760, "save_type": "track", "created_at": time.Now().Add(-time.Hour)})
			}
			database.Seed(app.pool.Replicas[0], fixtures)

			ids := relatedTrackIDs(t, app, 701, "")
			if tc.want {
				assert.Contains(t, ids, int32(760))
			} else {
				assert.NotContains(t, ids, int32(760))
			}
			// 702 has three savers, so losing fan 13 still leaves it in.
			assert.Contains(t, ids, int32(702))
		})
	}
}
