package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Audius ids in tool input are the public hash ids (e.g. "eYZmn").
var mcpIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{1,16}$`)
var mcpHandlePattern = regexp.MustCompile(`^[A-Za-z0-9_.]{1,40}$`)

// mcpGenres are the genres Audius accepts for tracks.
var mcpGenres = []string{
	"Electronic", "Rock", "Metal", "Alternative", "Hip-Hop/Rap", "Experimental", "Punk", "Folk", "Pop",
	"Ambient", "Soundtrack", "World", "Jazz", "Acoustic", "Funk", "R&B/Soul", "Devotional", "Classical",
	"Reggae", "Podcasts", "Country", "Spoken Word", "Comedy", "Blues", "Kids", "Audiobooks", "Latin",
	"Lo-Fi", "Hyperpop", "Dancehall", "Techno", "Trap", "House", "Tech House", "Deep House", "Disco",
	"Electro", "Jungle", "Progressive House", "Hardstyle", "Glitch Hop", "Trance", "Future Bass",
	"Future House", "Tropical House", "Downtempo", "Drum & Bass", "Dubstep", "Jersey Club", "Vaporwave",
	"Moombahton",
}

var mcpMoods = []string{
	"Peaceful", "Romantic", "Sentimental", "Tender", "Easygoing", "Yearning", "Sophisticated", "Sensual",
	"Cool", "Gritty", "Melancholy", "Serious", "Brooding", "Fiery", "Defiant", "Aggressive", "Rowdy",
	"Excited", "Energizing", "Empowering", "Stirring", "Upbeat", "Other",
}

func canonical(list []string, v string) (string, bool) {
	for _, g := range list {
		if strings.EqualFold(g, strings.TrimSpace(v)) {
			return g, true
		}
	}
	return "", false
}

func checkID(kind, id string) error {
	if !mcpIDPattern.MatchString(id) {
		return fmt.Errorf("%s must be an Audius id like \"eYZmn\" (from a search or get tool)", kind)
	}
	return nil
}

func clampLimit(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func boolPtr(b bool) *bool { return &b }

const mcpServerInstructions = `Audius is a music streaming platform. These tools act as the signed-in Audius user.
Ids are Audius hash ids (like "eYZmn"); get them from search or get_* tools, never guess them.
Before a tool that changes something (playlists, favorites, reposts, follows, track details, uploads), make sure the user asked for it.
Direct messages are not available.`

func (m *mcpService) newServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "audius", Title: "Audius", Version: "1.0.0"}, &mcp.ServerOptions{
		Instructions: mcpServerInstructions,
	})

	readOnly := func(title string) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, OpenWorldHint: boolPtr(false)}
	}
	// Every write is marked destructive: the connector directory asks for
	// destructiveHint on any tool that changes data, and it makes Claude ask
	// before each one.
	write := func(title string, idempotent bool) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{Title: title, DestructiveHint: boolPtr(true), IdempotentHint: idempotent, OpenWorldHint: boolPtr(false)}
	}

	// upload_track fetches the audio from a link anywhere on the web.
	uploadAnnotations := func() *mcp.ToolAnnotations {
		a := write("Upload a track", false)
		a.OpenWorldHint = boolPtr(true)
		return a
	}

	// --- reads ---

	mcp.AddTool(s, &mcp.Tool{Name: "get_me", Description: "Get the signed-in Audius user's profile.", Annotations: readOnly("Get my profile")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, _ struct{}) (any, error) {
			return m.getUser(ctx, c, c.HashID, "")
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "search_tracks", Description: "Search Audius for tracks by title, artist or keyword.", Annotations: readOnly("Search tracks")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpSearchInput) (any, error) {
			return m.search(ctx, c, "/v1/tracks/search", in, fmtTrack)
		}))
	mcp.AddTool(s, &mcp.Tool{Name: "search_users", Description: "Search Audius for artists and users by name or handle.", Annotations: readOnly("Search artists")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpSearchInput) (any, error) {
			return m.search(ctx, c, "/v1/users/search", in, fmtUser)
		}))
	mcp.AddTool(s, &mcp.Tool{Name: "search_playlists", Description: "Search Audius for playlists and albums.", Annotations: readOnly("Search playlists")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpSearchInput) (any, error) {
			return m.search(ctx, c, "/v1/playlists/search", in, fmtPlaylist)
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "get_trending_tracks", Description: "Get trending tracks on Audius, optionally for one genre and time range.", Annotations: readOnly("Trending tracks")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpTrendingInput) (any, error) {
			q := url.Values{}
			q.Set("limit", strconv.Itoa(clampLimit(in.Limit, 10, 50)))
			if in.Genre != "" {
				g, ok := canonical(mcpGenres, in.Genre)
				if !ok {
					return nil, fmt.Errorf("unknown genre %q; use one of: %s", in.Genre, strings.Join(mcpGenres, ", "))
				}
				q.Set("genre", g)
			}
			if in.Time != "" {
				switch in.Time {
				case "week", "month", "year", "allTime":
					q.Set("time", in.Time)
				default:
					return nil, errors.New("time must be week, month, year or allTime")
				}
			}
			return m.list(ctx, c, "/v1/tracks/trending", q, fmtTrack)
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "get_track", Description: "Get one track's details, including play, favorite and repost counts.", Annotations: readOnly("Get track")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpTrackIDInput) (any, error) {
			if err := checkID("track_id", in.TrackID); err != nil {
				return nil, err
			}
			t, err := m.getObject(ctx, c, "/v1/tracks/"+in.TrackID, nil)
			if err != nil {
				return nil, err
			}
			return m.fmtTrack(t), nil
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "get_user", Description: "Get an Audius user's profile by id or handle.", Annotations: readOnly("Get user")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpUserLookupInput) (any, error) {
			if in.UserID == "" && in.Handle == "" {
				return nil, errors.New("give user_id or handle")
			}
			return m.getUser(ctx, c, in.UserID, in.Handle)
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "get_user_tracks", Description: "List a user's tracks. Leave user_id empty for the signed-in user's own tracks.", Annotations: readOnly("List a user's tracks")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpUserPageInput) (any, error) {
			id, err := m.userOrMe(c, in.UserID)
			if err != nil {
				return nil, err
			}
			return m.list(ctx, c, "/v1/users/"+id+"/tracks", pageQuery(in.Limit, in.Offset, 20, 100), fmtTrack)
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "get_playlist", Description: "Get a playlist or album and its tracks.", Annotations: readOnly("Get playlist")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpPlaylistIDInput) (any, error) {
			if err := checkID("playlist_id", in.PlaylistID); err != nil {
				return nil, err
			}
			p, err := m.getPlaylist(ctx, c, in.PlaylistID)
			if err != nil {
				return nil, err
			}
			out := m.fmtPlaylist(p)
			res, err := m.callAPI(ctx, c, http.MethodGet, "/v1/playlists/"+in.PlaylistID+"/tracks", nil, nil)
			if err == nil && res.Status == http.StatusOK {
				if tracks, err := dataArray(res.Body); err == nil {
					list := make([]any, 0, len(tracks))
					for _, t := range tracks {
						list = append(list, m.fmtTrack(t))
					}
					out["tracks"] = list
				}
			}
			return out, nil
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "get_my_favorites", Description: "List tracks the signed-in user has favorited, newest first.", Annotations: readOnly("My favorites")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpPageInput) (any, error) {
			q := pageQuery(in.Limit, in.Offset, 20, 100)
			q.Set("type", "favorite")
			q.Set("sort_method", "added_date")
			q.Set("sort_direction", "desc")
			return m.listItems(ctx, c, "/v1/users/"+c.HashID+"/library/tracks", q)
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "get_my_reposts", Description: "List what the signed-in user has reposted, newest first.", Annotations: readOnly("My reposts")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpPageInput) (any, error) {
			return m.listItems(ctx, c, "/v1/users/"+c.HashID+"/reposts", pageQuery(in.Limit, in.Offset, 20, 100))
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "get_followers", Description: "List a user's followers. Leave user_id empty for the signed-in user.", Annotations: readOnly("Followers")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpUserPageInput) (any, error) {
			id, err := m.userOrMe(c, in.UserID)
			if err != nil {
				return nil, err
			}
			return m.list(ctx, c, "/v1/users/"+id+"/followers", pageQuery(in.Limit, in.Offset, 20, 100), fmtUser)
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "get_track_top_listeners", Description: "List the listeners who have played a track the most.", Annotations: readOnly("Top listeners")},
		mcpTool(m, func(ctx context.Context, c *mcpCaller, in mcpTrackIDInput) (any, error) {
			if err := checkID("track_id", in.TrackID); err != nil {
				return nil, err
			}
			res, err := m.callAPI(ctx, c, http.MethodGet, "/v1/tracks/"+in.TrackID+"/top_listeners", url.Values{"limit": {"20"}}, nil)
			if err != nil {
				return nil, err
			}
			if res.Status != http.StatusOK {
				return nil, apiError(res)
			}
			items, err := dataArray(res.Body)
			if err != nil {
				return nil, err
			}
			out := make([]any, 0, len(items))
			for _, it := range items {
				entry := map[string]any{"play_count": it["count"]}
				if u, ok := it["user"].(map[string]any); ok {
					entry["user"] = m.fmtUser(u)
				}
				out = append(out, entry)
			}
			return out, nil
		}))

	// --- writes ---

	mcp.AddTool(s, &mcp.Tool{Name: "favorite_track", Description: "Favorite a track as the signed-in user, or remove the favorite with undo=true.", Annotations: write("Favorite a track", true)},
		mcpWriteTool(m, func(ctx context.Context, c *mcpCaller, in mcpTrackToggleInput) (any, error) {
			return m.toggle(ctx, c, "/v1/tracks/", in.TrackID, "/favorites", in.Undo, "favorited", "unfavorited")
		}))
	mcp.AddTool(s, &mcp.Tool{Name: "repost_track", Description: "Repost a track to the signed-in user's followers, or remove the repost with undo=true.", Annotations: write("Repost a track", true)},
		mcpWriteTool(m, func(ctx context.Context, c *mcpCaller, in mcpTrackToggleInput) (any, error) {
			return m.toggle(ctx, c, "/v1/tracks/", in.TrackID, "/reposts", in.Undo, "reposted", "repost removed")
		}))
	mcp.AddTool(s, &mcp.Tool{Name: "follow_user", Description: "Follow a user as the signed-in user, or unfollow with undo=true.", Annotations: write("Follow a user", true)},
		mcpWriteTool(m, func(ctx context.Context, c *mcpCaller, in mcpFollowInput) (any, error) {
			if in.UserID == c.HashID {
				return nil, errors.New("you can't follow yourself")
			}
			return m.toggle(ctx, c, "/v1/users/", in.UserID, "/follow", in.Undo, "followed", "unfollowed")
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "create_playlist", Description: "Create a playlist owned by the signed-in user, optionally with tracks.", Annotations: write("Create a playlist", false)},
		mcpWriteTool(m, func(ctx context.Context, c *mcpCaller, in mcpCreatePlaylistInput) (any, error) {
			name := strings.TrimSpace(in.Name)
			if name == "" || len(name) > 200 {
				return nil, errors.New("name must be 1 to 200 characters")
			}
			if len(in.Description) > 1000 {
				return nil, errors.New("description must be at most 1000 characters")
			}
			if len(in.TrackIDs) > 200 {
				return nil, errors.New("at most 200 tracks at once")
			}
			body := map[string]any{"playlist_name": name, "is_private": in.Private}
			if in.Description != "" {
				body["description"] = in.Description
			}
			if len(in.TrackIDs) > 0 {
				now := time.Now().Unix()
				contents := make([]map[string]any, 0, len(in.TrackIDs))
				for _, id := range in.TrackIDs {
					if err := checkID("track_ids", id); err != nil {
						return nil, err
					}
					contents = append(contents, map[string]any{"track_id": id, "timestamp": now})
				}
				body["playlist_contents"] = contents
			}
			res, err := m.callAPI(ctx, c, http.MethodPost, "/v1/playlists", nil, body)
			if err != nil {
				return nil, err
			}
			if res.Status/100 != 2 {
				return nil, apiError(res)
			}
			var out struct {
				PlaylistID string `json:"playlist_id"`
			}
			_ = json.Unmarshal(res.Body, &out)
			return map[string]any{"created": true, "playlist_id": out.PlaylistID, "name": name, "track_count": len(in.TrackIDs)}, nil
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "add_track_to_playlist", Description: "Add a track to the end of one of the signed-in user's playlists.", Annotations: write("Add to playlist", true)},
		mcpWriteTool(m, func(ctx context.Context, c *mcpCaller, in mcpPlaylistTrackInput) (any, error) {
			return m.editPlaylist(ctx, c, in, true)
		}))
	mcp.AddTool(s, &mcp.Tool{Name: "remove_track_from_playlist", Description: "Remove a track from one of the signed-in user's playlists.", Annotations: write("Remove from playlist", true)},
		mcpWriteTool(m, func(ctx context.Context, c *mcpCaller, in mcpPlaylistTrackInput) (any, error) {
			return m.editPlaylist(ctx, c, in, false)
		}))

	mcp.AddTool(s, &mcp.Tool{Name: "update_track", Description: "Change the title, description, genre, mood or tags of one of the signed-in user's tracks. Only the fields given change.", Annotations: write("Edit track details", true)},
		mcpWriteTool(m, m.updateTrack))

	mcp.AddTool(s, &mcp.Tool{Name: "upload_track", Description: "Upload a new track for the signed-in user from a public https link to an audio file (mp3, wav, flac, aiff, m4a or ogg; up to 200 MB) and publish it. If processing takes a while, the result says so and gives an upload_id for finish_track_upload.", Annotations: uploadAnnotations()},
		mcpWriteTool(m, m.uploadTrack))
	mcp.AddTool(s, &mcp.Tool{Name: "finish_track_upload", Description: "Publish a track whose upload was still processing when upload_track returned. Pass the upload_id it gave and the same details.", Annotations: write("Finish an upload", false)},
		mcpWriteTool(m, m.finishTrackUpload))

	return s
}

// --- tool inputs ---

type mcpSearchInput struct {
	Query string `json:"query" jsonschema:"what to search for"`
	Limit int    `json:"limit,omitempty" jsonschema:"how many results, 1 to 25 (default 10)"`
}

type mcpTrendingInput struct {
	Genre string `json:"genre,omitempty" jsonschema:"an Audius genre, like Electronic or Hip-Hop/Rap"`
	Time  string `json:"time,omitempty" jsonschema:"week, month, year or allTime (default week)"`
	Limit int    `json:"limit,omitempty" jsonschema:"how many tracks, 1 to 50 (default 10)"`
}

type mcpTrackIDInput struct {
	TrackID string `json:"track_id" jsonschema:"the track's Audius id"`
}

type mcpPlaylistIDInput struct {
	PlaylistID string `json:"playlist_id" jsonschema:"the playlist's Audius id"`
}

type mcpUserLookupInput struct {
	UserID string `json:"user_id,omitempty" jsonschema:"the user's Audius id"`
	Handle string `json:"handle,omitempty" jsonschema:"the user's handle, without @"`
}

type mcpPageInput struct {
	Limit  int `json:"limit,omitempty" jsonschema:"how many, 1 to 100 (default 20)"`
	Offset int `json:"offset,omitempty" jsonschema:"how many to skip, for paging"`
}

type mcpUserPageInput struct {
	UserID string `json:"user_id,omitempty" jsonschema:"the user's Audius id; empty for the signed-in user"`
	Limit  int    `json:"limit,omitempty" jsonschema:"how many, 1 to 100 (default 20)"`
	Offset int    `json:"offset,omitempty" jsonschema:"how many to skip, for paging"`
}

type mcpTrackToggleInput struct {
	TrackID string `json:"track_id" jsonschema:"the track's Audius id"`
	Undo    bool   `json:"undo,omitempty" jsonschema:"true to undo instead"`
}

type mcpFollowInput struct {
	UserID string `json:"user_id" jsonschema:"the Audius id of the user to follow"`
	Undo   bool   `json:"undo,omitempty" jsonschema:"true to unfollow"`
}

type mcpCreatePlaylistInput struct {
	Name        string   `json:"name" jsonschema:"the playlist's name"`
	Description string   `json:"description,omitempty" jsonschema:"a description, up to 1000 characters"`
	Private     bool     `json:"private,omitempty" jsonschema:"true to keep the playlist private"`
	TrackIDs    []string `json:"track_ids,omitempty" jsonschema:"Audius ids of tracks to add, in order"`
}

type mcpPlaylistTrackInput struct {
	PlaylistID string `json:"playlist_id" jsonschema:"the playlist's Audius id"`
	TrackID    string `json:"track_id" jsonschema:"the track's Audius id"`
}

// --- tool plumbing ---

// mcpTool wraps a handler with the signed-in caller and returns its result
// as JSON text content.
func mcpTool[In any](m *mcpService, h func(context.Context, *mcpCaller, In) (any, error)) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		caller, err := callerFromRequest(req)
		if err != nil {
			return nil, nil, err
		}
		out, err := h(ctx, caller, in)
		if err != nil {
			return nil, nil, err
		}
		text, err := json.Marshal(out)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(text)}}}, nil, nil
	}
}

// mcpWriteTool is mcpTool for tools that change something: they need a
// write-scope sign-in and have their own, tighter per-user limit.
func mcpWriteTool[In any](m *mcpService, h func(context.Context, *mcpCaller, In) (any, error)) mcp.ToolHandlerFor[In, any] {
	return mcpTool(m, func(ctx context.Context, c *mcpCaller, in In) (any, error) {
		if !c.CanWrite {
			return nil, errors.New("this Audius connection is read-only; reconnect Audius and allow changes to do this")
		}
		if !m.writeLimiter.allow(strconv.FormatInt(int64(c.UserID), 10)) {
			return nil, errors.New("too many changes in a short time; wait a minute and try again")
		}
		return h(ctx, c, in)
	})
}

// --- API helpers ---

func dataObject(body []byte) (map[string]any, error) {
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, errors.New("unexpected response from Audius")
	}
	var obj map[string]any
	if err := json.Unmarshal(env.Data, &obj); err == nil && obj != nil {
		return obj, nil
	}
	// Some single-item endpoints return a one-element array.
	var arr []map[string]any
	if err := json.Unmarshal(env.Data, &arr); err == nil && len(arr) > 0 {
		return arr[0], nil
	}
	return nil, errors.New("not found")
}

func dataArray(body []byte) ([]map[string]any, error) {
	var env struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, errors.New("unexpected response from Audius")
	}
	return env.Data, nil
}

func pageQuery(limit, offset, def, max int) url.Values {
	q := url.Values{}
	q.Set("limit", strconv.Itoa(clampLimit(limit, def, max)))
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	return q
}

func (m *mcpService) userOrMe(c *mcpCaller, id string) (string, error) {
	if id == "" {
		return c.HashID, nil
	}
	if err := checkID("user_id", id); err != nil {
		return "", err
	}
	return id, nil
}

func (m *mcpService) getObject(ctx context.Context, c *mcpCaller, path string, q url.Values) (map[string]any, error) {
	res, err := m.callAPI(ctx, c, http.MethodGet, path, q, nil)
	if err != nil {
		return nil, err
	}
	if res.Status != http.StatusOK {
		return nil, apiError(res)
	}
	return dataObject(res.Body)
}

func (m *mcpService) getUser(ctx context.Context, c *mcpCaller, id, handle string) (any, error) {
	var path string
	if handle != "" {
		handle = strings.TrimPrefix(strings.TrimSpace(handle), "@")
		if !mcpHandlePattern.MatchString(handle) {
			return nil, errors.New("handle must be letters, numbers, dots or underscores")
		}
		path = "/v1/users/handle/" + handle
	} else {
		if err := checkID("user_id", id); err != nil {
			return nil, err
		}
		path = "/v1/users/" + id
	}
	u, err := m.getObject(ctx, c, path, nil)
	if err != nil {
		return nil, err
	}
	return m.fmtUser(u), nil
}

func (m *mcpService) getPlaylist(ctx context.Context, c *mcpCaller, id string) (map[string]any, error) {
	return m.getObject(ctx, c, "/v1/playlists/"+id, nil)
}

type mcpFormatter func(m *mcpService, v map[string]any) map[string]any

func fmtTrack(m *mcpService, v map[string]any) map[string]any    { return m.fmtTrack(v) }
func fmtUser(m *mcpService, v map[string]any) map[string]any     { return m.fmtUser(v) }
func fmtPlaylist(m *mcpService, v map[string]any) map[string]any { return m.fmtPlaylist(v) }

func (m *mcpService) search(ctx context.Context, c *mcpCaller, path string, in mcpSearchInput, f mcpFormatter) (any, error) {
	query := strings.TrimSpace(in.Query)
	if query == "" || len(query) > 200 {
		return nil, errors.New("query must be 1 to 200 characters")
	}
	q := url.Values{}
	q.Set("query", query)
	q.Set("limit", strconv.Itoa(clampLimit(in.Limit, 10, 25)))
	return m.list(ctx, c, path, q, f)
}

func (m *mcpService) list(ctx context.Context, c *mcpCaller, path string, q url.Values, f mcpFormatter) (any, error) {
	res, err := m.callAPI(ctx, c, http.MethodGet, path, q, nil)
	if err != nil {
		return nil, err
	}
	if res.Status != http.StatusOK {
		return nil, apiError(res)
	}
	items, err := dataArray(res.Body)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(items))
	for _, it := range items {
		out = append(out, f(m, it))
	}
	return out, nil
}

// listItems formats library and repost feeds, whose items wrap a track or a
// playlist.
func (m *mcpService) listItems(ctx context.Context, c *mcpCaller, path string, q url.Values) (any, error) {
	res, err := m.callAPI(ctx, c, http.MethodGet, path, q, nil)
	if err != nil {
		return nil, err
	}
	if res.Status != http.StatusOK {
		return nil, apiError(res)
	}
	items, err := dataArray(res.Body)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(items))
	for _, it := range items {
		item, _ := it["item"].(map[string]any)
		if item == nil {
			continue
		}
		entry := map[string]any{"at": it["timestamp"]}
		kind, _ := it["item_type"].(string)
		if _, isPlaylist := item["playlist_name"]; isPlaylist || kind == "playlist" {
			entry["playlist"] = m.fmtPlaylist(item)
		} else {
			entry["track"] = m.fmtTrack(item)
		}
		out = append(out, entry)
	}
	return out, nil
}

func (m *mcpService) toggle(ctx context.Context, c *mcpCaller, prefix, id, suffix string, undo bool, did, undid string) (any, error) {
	if err := checkID("id", id); err != nil {
		return nil, err
	}
	method, word := http.MethodPost, did
	if undo {
		method, word = http.MethodDelete, undid
	}
	res, err := m.callAPI(ctx, c, method, prefix+id+suffix, nil, nil)
	if err != nil {
		return nil, err
	}
	if res.Status/100 != 2 {
		return nil, apiError(res)
	}
	return map[string]any{"ok": true, "result": word, "id": id}, nil
}

func ownerID(v map[string]any) string {
	if u, ok := v["user"].(map[string]any); ok {
		if id, ok := u["id"].(string); ok {
			return id
		}
	}
	return ""
}

func (m *mcpService) editPlaylist(ctx context.Context, c *mcpCaller, in mcpPlaylistTrackInput, add bool) (any, error) {
	if err := checkID("playlist_id", in.PlaylistID); err != nil {
		return nil, err
	}
	if err := checkID("track_id", in.TrackID); err != nil {
		return nil, err
	}
	p, err := m.getPlaylist(ctx, c, in.PlaylistID)
	if err != nil {
		return nil, err
	}
	if ownerID(p) != c.HashID {
		return nil, errors.New("you can only change your own playlists")
	}

	// Keep the existing entries as they are, minus any pointing at tracks that
	// no longer exist (they come back with an empty id and would fail
	// validation).
	var contents []map[string]any
	raw, _ := p["playlist_contents"].([]any)
	found := false
	for _, e := range raw {
		entry, ok := e.(map[string]any)
		if !ok {
			continue
		}
		id, _ := entry["track_id"].(string)
		if id == "" {
			continue
		}
		if id == in.TrackID {
			found = true
			if !add {
				continue
			}
		}
		keep := map[string]any{"track_id": id, "timestamp": entry["timestamp"]}
		if mt, ok := entry["metadata_timestamp"]; ok && mt != nil {
			keep["metadata_timestamp"] = mt
		}
		contents = append(contents, keep)
	}
	name, _ := p["playlist_name"].(string)
	if add {
		if found {
			return map[string]any{"ok": true, "result": "already in the playlist", "playlist": name}, nil
		}
		if _, err := m.getObject(ctx, c, "/v1/tracks/"+in.TrackID, nil); err != nil {
			return nil, fmt.Errorf("track %s: %w", in.TrackID, err)
		}
		contents = append(contents, map[string]any{"track_id": in.TrackID, "timestamp": time.Now().Unix()})
	} else if !found {
		return map[string]any{"ok": true, "result": "not in the playlist", "playlist": name}, nil
	}
	if contents == nil {
		contents = []map[string]any{}
	}

	res, err := m.callAPI(ctx, c, http.MethodPut, "/v1/playlists/"+in.PlaylistID, nil, map[string]any{"playlist_contents": contents})
	if err != nil {
		return nil, err
	}
	if res.Status/100 != 2 {
		return nil, apiError(res)
	}
	result := "added"
	if !add {
		result = "removed"
	}
	return map[string]any{"ok": true, "result": result, "playlist": name, "track_count": len(contents)}, nil
}

type mcpUpdateTrackInput struct {
	TrackID     string  `json:"track_id" jsonschema:"the track's Audius id"`
	Title       *string `json:"title,omitempty" jsonschema:"new title"`
	Description *string `json:"description,omitempty" jsonschema:"new description, up to 1000 characters"`
	Genre       *string `json:"genre,omitempty" jsonschema:"new genre, an Audius genre like Electronic"`
	Mood        *string `json:"mood,omitempty" jsonschema:"new mood, like Upbeat or Melancholy"`
	Tags        *string `json:"tags,omitempty" jsonschema:"comma-separated tags"`
}

func (m *mcpService) updateTrack(ctx context.Context, c *mcpCaller, in mcpUpdateTrackInput) (any, error) {
	if err := checkID("track_id", in.TrackID); err != nil {
		return nil, err
	}
	body := map[string]any{}
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" || len(t) > 200 {
			return nil, errors.New("title must be 1 to 200 characters")
		}
		body["title"] = t
	}
	if in.Description != nil {
		if len(*in.Description) > 1000 {
			return nil, errors.New("description must be at most 1000 characters")
		}
		body["description"] = *in.Description
	}
	if in.Genre != nil {
		g, ok := canonical(mcpGenres, *in.Genre)
		if !ok {
			return nil, fmt.Errorf("unknown genre; use one of: %s", strings.Join(mcpGenres, ", "))
		}
		body["genre"] = g
	}
	if in.Mood != nil {
		mood, ok := canonical(mcpMoods, *in.Mood)
		if !ok {
			return nil, fmt.Errorf("unknown mood; use one of: %s", strings.Join(mcpMoods, ", "))
		}
		body["mood"] = mood
	}
	if in.Tags != nil {
		if len(*in.Tags) > 500 {
			return nil, errors.New("tags must be at most 500 characters")
		}
		body["tags"] = *in.Tags
	}
	if len(body) == 0 {
		return nil, errors.New("give at least one field to change")
	}
	t, err := m.getObject(ctx, c, "/v1/tracks/"+in.TrackID, nil)
	if err != nil {
		return nil, err
	}
	if ownerID(t) != c.HashID {
		return nil, errors.New("you can only edit your own tracks")
	}
	res, err := m.callAPI(ctx, c, http.MethodPut, "/v1/tracks/"+in.TrackID, nil, body)
	if err != nil {
		return nil, err
	}
	if res.Status/100 != 2 {
		return nil, apiError(res)
	}
	changed := make([]string, 0, len(body))
	for k := range body {
		changed = append(changed, k)
	}
	return map[string]any{"ok": true, "track_id": in.TrackID, "changed": changed}, nil
}

// --- formatting ---

func str(v map[string]any, k string) string {
	s, _ := v[k].(string)
	return s
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

func (m *mcpService) link(permalink string) string {
	if permalink == "" {
		return ""
	}
	return m.audiusAppURL + permalink
}

func setIf(out map[string]any, k string, v any) {
	switch x := v.(type) {
	case nil:
		return
	case string:
		if x == "" {
			return
		}
	}
	out[k] = v
}

func (m *mcpService) fmtUserBrief(v map[string]any) map[string]any {
	if v == nil {
		return nil
	}
	return map[string]any{"id": v["id"], "handle": v["handle"], "name": v["name"]}
}

func (m *mcpService) fmtTrack(v map[string]any) map[string]any {
	out := map[string]any{"id": v["id"], "title": v["title"]}
	if u, ok := v["user"].(map[string]any); ok {
		out["artist"] = m.fmtUserBrief(u)
	}
	setIf(out, "genre", v["genre"])
	setIf(out, "mood", v["mood"])
	setIf(out, "tags", v["tags"])
	if d := str(v, "description"); d != "" {
		out["description"] = trunc(d, 300)
	}
	setIf(out, "duration_seconds", v["duration"])
	setIf(out, "release_date", v["release_date"])
	for _, k := range []string{"play_count", "favorite_count", "repost_count", "comment_count"} {
		setIf(out, k, v[k])
	}
	if b, _ := v["is_unlisted"].(bool); b {
		out["unlisted"] = true
	}
	if b, _ := v["is_stream_gated"].(bool); b {
		out["gated"] = true
	}
	setIf(out, "url", m.link(str(v, "permalink")))
	return out
}

func (m *mcpService) fmtUser(v map[string]any) map[string]any {
	out := map[string]any{"id": v["id"], "handle": v["handle"], "name": v["name"]}
	if b, _ := v["is_verified"].(bool); b {
		out["verified"] = true
	}
	if bio := str(v, "bio"); bio != "" {
		out["bio"] = trunc(bio, 300)
	}
	setIf(out, "location", v["location"])
	setIf(out, "followers", v["follower_count"])
	setIf(out, "following", v["followee_count"])
	setIf(out, "tracks", v["track_count"])
	setIf(out, "playlists", v["playlist_count"])
	if h := str(v, "handle"); h != "" {
		out["url"] = m.audiusAppURL + "/" + h
	}
	return out
}

func (m *mcpService) fmtPlaylist(v map[string]any) map[string]any {
	out := map[string]any{"id": v["id"], "name": v["playlist_name"]}
	if b, _ := v["is_album"].(bool); b {
		out["album"] = true
	}
	if b, _ := v["is_private"].(bool); b {
		out["private"] = true
	}
	if u, ok := v["user"].(map[string]any); ok {
		out["owner"] = m.fmtUserBrief(u)
	}
	if d := str(v, "description"); d != "" {
		out["description"] = trunc(d, 300)
	}
	for _, k := range []string{"track_count", "favorite_count", "repost_count", "total_play_count"} {
		setIf(out, k, v[k])
	}
	setIf(out, "url", m.link(str(v, "permalink")))
	return out
}
