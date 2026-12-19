package api

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"api.audius.co/api/dbv1"
	"api.audius.co/api/searchv1"
	"github.com/gofiber/fiber/v2"
	"golang.org/x/sync/errgroup"
)

func (app *ApiServer) v1SearchFull(c *fiber.Ctx) error {
	kind := c.Query("kind", "all")

	timings := &searchTimings{}
	c.Locals(searchTimingsKey, timings)

	g := errgroup.Group{}
	var users = []dbv1.User{}
	var tracks = []dbv1.Track{}
	var playlists = []dbv1.Playlist{}
	var albums = []dbv1.Playlist{}

	// users
	g.Go(func() (err error) {
		if kind != "all" && kind != "users" {
			return nil
		}

		users, err = app.searchUsers(c)
		return err
	})

	// tracks
	g.Go(func() (err error) {
		if kind != "all" && kind != "tracks" {
			return nil
		}

		tracks, err = app.searchTracks(c)
		return err
	})

	// playlists
	g.Go(func() (err error) {
		if kind != "all" && kind != "playlists" {
			return nil
		}

		playlists, err = app.searchPlaylists(c)
		return err
	})

	// albums
	g.Go(func() (err error) {
		if kind != "all" && kind != "albums" {
			return nil
		}

		albums, err = app.searchAlbums(c)
		return err
	})

	err := g.Wait()
	c.Set("Server-Timing", timings.header())
	if err != nil {
		return err
	}

	return c.JSON(fiber.Map{
		"data": fiber.Map{
			"users":     users,
			"tracks":    tracks,
			"playlists": playlists,
			"albums":    albums,

			// todos
			"saved_albums":    []any{},
			"saved_users":     []any{},
			"saved_tracks":    []any{},
			"saved_playlists": []any{},
		},
	})
}

func (app *ApiServer) searchUsers(c *fiber.Ctx) ([]dbv1.User, error) {
	isTagSearch := strings.Contains(c.Route().Path, "search/tags")
	isFullSearch := strings.Contains(c.Route().Path, "search/full")
	limit := c.QueryInt("limit", 10)
	offset := c.QueryInt("offset", 0)
	myId := app.getMyId(c)
	timings := searchTimingsFrom(c)

	q := searchv1.UserSearchQuery{
		Query:       c.Query("query"),
		IsVerified:  c.QueryBool("is_verified"),
		IsTagSearch: isTagSearch,
		Genres:      queryMulti(c, "genre"),
		MyID:        myId,
		SortMethod:  c.Query("sort_method"),
	}

	if c.QueryBool("debug") {
		c.Set("x-user-dsl", q.DSL())
	}

	esStart := time.Now()
	userIds, err := searchv1.SearchAndPluck(app.esClient, "users", q.DSL(), limit, offset)
	timings.add("es-users", esStart)
	if err != nil {
		return nil, err
	}

	// savings: only personalize results for "full" endpoint
	if !isFullSearch {
		myId = 0
	}

	dbStart := time.Now()
	users, err := app.queries.Users(c.Context(), dbv1.GetUsersParams{
		Ids:  userIds,
		MyID: myId,
	})
	timings.add("db-users", dbStart)
	return users, err
}

func (app *ApiServer) searchTracks(c *fiber.Ctx) ([]dbv1.Track, error) {
	isTagSearch := strings.Contains(c.Route().Path, "search/tags")
	isFullSearch := strings.Contains(c.Route().Path, "search/full")
	limit := c.QueryInt("limit", 10)
	offset := c.QueryInt("offset", 0)
	myId := app.getMyId(c)
	timings := searchTimingsFrom(c)

	// bpm range
	minBpm := c.QueryFloat("bpm_min")
	maxBpm := c.QueryFloat("bpm_max")
	if bpmRange := c.Query("bpm"); bpmRange != "" {
		parts := strings.Split(bpmRange, "-")
		if len(parts) == 2 {
			if min, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64); err == nil {
				minBpm = min
			}
			if max, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64); err == nil {
				maxBpm = max
			}
		}
	}

	q := searchv1.TrackSearchQuery{
		MyID:           myId,
		IsTagSearch:    isTagSearch,
		Query:          c.Query("query"),
		Genres:         queryMulti(c, "genre"),
		Moods:          queryMulti(c, "mood"),
		MinBPM:         minBpm,
		MaxBPM:         maxBpm,
		MusicalKeys:    queryMulti(c, "key"),
		IsDownloadable: c.QueryBool("is_downloadable"),
		HasDownloads:   c.QueryBool("has_downloads"),
		IsPurchaseable: c.QueryBool("is_purchaseable"),
		OnlyVerified:   c.QueryBool("is_verified"),
		SortMethod:     c.Query("sort_method"),
	}

	if c.QueryBool("debug") {
		c.Set("x-track-dsl", q.DSL())
	}

	esStart := time.Now()
	tracksIds, err := searchv1.SearchAndPluck(app.esClient, "tracks", q.DSL(), limit, offset)
	timings.add("es-tracks", esStart)
	if err != nil {
		return nil, err
	}

	// savings: only personalize results for "full" endpoint
	if !isFullSearch {
		myId = 0
	}

	dbStart := time.Now()
	tracks, err := app.queries.Tracks(c.Context(), dbv1.TracksParams{
		GetTracksParams: dbv1.GetTracksParams{
			Ids:          tracksIds,
			MyID:         myId,
			AuthedWallet: app.tryGetAuthedWallet(c),
		},
	})
	timings.add("db-tracks", dbStart)
	return tracks, err
}

func (app *ApiServer) searchPlaylists(c *fiber.Ctx) ([]dbv1.Playlist, error) {
	isTagSearch := strings.Contains(c.Route().Path, "search/tags")
	isFullSearch := strings.Contains(c.Route().Path, "search/full")
	limit := c.QueryInt("limit", 10)
	offset := c.QueryInt("offset", 0)
	myId := app.getMyId(c)
	timings := searchTimingsFrom(c)

	q := searchv1.PlaylistSearchQuery{
		MyID:         myId,
		IsTagSearch:  isTagSearch,
		Query:        c.Query("query"),
		Genres:       queryMulti(c, "genre"),
		Moods:        queryMulti(c, "mood"),
		OnlyVerified: c.QueryBool("is_verified"),
		SortMethod:   c.Query("sort_method"),
	}

	if c.QueryBool("debug") {
		c.Set("x-playlist-dsl", q.DSL())
	}

	esStart := time.Now()
	playlistsIds, err := searchv1.SearchAndPluck(app.esClient, "playlists", q.DSL(), limit, offset)
	timings.add("es-playlists", esStart)
	if err != nil {
		return nil, err
	}

	// savings: only personalize results for "full" endpoint
	if !isFullSearch {
		myId = 0
	}

	dbStart := time.Now()
	playlists, err := app.queries.Playlists(c.Context(), dbv1.PlaylistsParams{
		GetPlaylistsParams: dbv1.GetPlaylistsParams{
			Ids:  playlistsIds,
			MyID: myId,
		},
		OmitTracks:   true,
		AuthedWallet: app.tryGetAuthedWallet(c),
	})
	timings.add("db-playlists", dbStart)
	return playlists, err
}

func (app *ApiServer) searchAlbums(c *fiber.Ctx) ([]dbv1.Playlist, error) {
	isTagSearch := strings.Contains(c.Route().Path, "search/tags")
	isFullSearch := strings.Contains(c.Route().Path, "search/full")
	limit := c.QueryInt("limit", 10)
	offset := c.QueryInt("offset", 0)
	myId := app.getMyId(c)
	timings := searchTimingsFrom(c)

	q := searchv1.PlaylistSearchQuery{
		MyID:         myId,
		IsTagSearch:  isTagSearch,
		Query:        c.Query("query"),
		Genres:       queryMulti(c, "genre"),
		Moods:        queryMulti(c, "mood"),
		OnlyVerified: c.QueryBool("is_verified"),
		SortMethod:   c.Query("sort_method"),
		IsAlbum:      true,
	}

	if c.QueryBool("debug") {
		c.Set("x-album-dsl", q.DSL())
	}

	esStart := time.Now()
	playlistsIds, err := searchv1.SearchAndPluck(app.esClient, "playlists", q.DSL(), limit, offset)
	timings.add("es-albums", esStart)
	if err != nil {
		return nil, err
	}

	// savings: only personalize results for "full" endpoint
	if !isFullSearch {
		myId = 0
	}

	dbStart := time.Now()
	playlists, err := app.queries.Playlists(c.Context(), dbv1.PlaylistsParams{
		GetPlaylistsParams: dbv1.GetPlaylistsParams{
			Ids:  playlistsIds,
			MyID: myId,
		},
		OmitTracks:   true,
		AuthedWallet: app.tryGetAuthedWallet(c),
	})
	timings.add("db-albums", dbStart)
	return playlists, err
}

const searchTimingsKey = "searchTimings"

type searchTimings struct {
	mu      sync.Mutex
	entries []string
}

func searchTimingsFrom(c *fiber.Ctx) *searchTimings {
	timings, _ := c.Locals(searchTimingsKey).(*searchTimings)
	return timings
}

func (t *searchTimings) add(name string, start time.Time) {
	if t == nil {
		return
	}
	ms := float64(time.Since(start).Microseconds()) / 1000
	t.mu.Lock()
	t.entries = append(t.entries, fmt.Sprintf("%s;dur=%.1f", name, ms))
	t.mu.Unlock()
}

func (t *searchTimings) header() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.entries, ", ")
}
