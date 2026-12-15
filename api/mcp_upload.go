package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/time/rate"
)

// Uploads through the MCP server.
//
// The model hands us a public https link to an audio file. We fetch it
// ourselves (with SSRF protections, since the link is attacker-controlled),
// push it to an upload node with the caller's user id, wait for the node to
// transcode it, and then publish the track through the regular
// POST /v1/tracks handler, which signs and submits it as the caller.

const (
	mcpUploadMaxBytes    = 200 << 20
	mcpUploadPollEvery   = 3 * time.Second
	mcpUploadWaitFor     = 4 * time.Minute
	mcpUploadTicketTTL   = 24 * time.Hour
	mcpUploadPurpose     = "upload-ticket"
	mcpUploadMaxRedirect = 3
)

var mcpAudioExtensions = map[string]bool{
	".mp3": true, ".wav": true, ".flac": true, ".aiff": true, ".aif": true,
	".m4a": true, ".ogg": true, ".oga": true, ".opus": true, ".aac": true,
}

type mcpUploader struct {
	nodes      []string
	fetch      *http.Client
	node       *http.Client
	global     chan struct{}
	mu         sync.Mutex
	active     map[int32]bool
	hourly     *mcpKeyedLimiter
	maxBytes   int64
	pollEvery  time.Duration
	waitFor    time.Duration
	tempDir    string
	allowLocal bool // tests only: lets the fetch reach loopback servers
}

func newMcpUploader(nodes []string) *mcpUploader {
	u := &mcpUploader{
		nodes:     append([]string(nil), nodes...),
		global:    make(chan struct{}, 4),
		active:    map[int32]bool{},
		hourly:    newMcpKeyedLimiter(rate.Every(6*time.Minute), 10),
		maxBytes:  mcpUploadMaxBytes,
		pollEvery: mcpUploadPollEvery,
		waitFor:   mcpUploadWaitFor,
	}
	u.fetch = u.newFetchClient()
	u.node = &http.Client{Timeout: 10 * time.Minute}
	return u
}

// newFetchClient returns a client that only talks to public addresses. The
// check runs on the resolved IP at connect time, so DNS rebinding can't slip
// a private address past it, and every redirect hop goes through it too.
func (u *mcpUploader) newFetchClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return errors.New("blocked address")
			}
			if u.allowLocal && ip.IsLoopback() {
				return nil
			}
			if !isPublicIP(ip) {
				return errors.New("blocked address")
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                 nil, // never route user links through an internal proxy
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   5 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= mcpUploadMaxRedirect {
				return errors.New("too many redirects")
			}
			return u.checkFetchURL(req.URL)
		},
	}
}

func isPublicIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		switch {
		case v4[0] == 0, // "this network"
			v4[0] == 100 && v4[1]&0xc0 == 64,             // 100.64.0.0/10 carrier-grade NAT
			v4[0] == 192 && v4[1] == 0 && v4[2] == 0,     // 192.0.0.0/24
			v4[0] == 198 && (v4[1] == 18 || v4[1] == 19), // benchmarking
			v4[0] >= 240: // reserved and broadcast
			return false
		}
		return true
	}
	// IPv6 (ULA and link-local are caught above). Also refuse ::/8 (unspecified,
	// loopback, IPv4-compatible), and the NAT64 and 6to4 prefixes that can
	// map back onto IPv4 addresses.
	switch {
	case ip[0] == 0x00,
		ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b,
		ip[0] == 0x20 && ip[1] == 0x02:
		return false
	}
	return true
}

func (u *mcpUploader) checkFetchURL(link *url.URL) error {
	if link.Scheme != "https" && !(u.allowLocal && link.Scheme == "http") {
		return errors.New("the audio link must start with https://")
	}
	if link.User != nil {
		return errors.New("the audio link can't contain a username or password")
	}
	host := link.Hostname()
	if host == "" {
		return errors.New("the audio link has no host")
	}
	if ip := net.ParseIP(host); ip != nil && !isPublicIP(ip) && !(u.allowLocal && ip.IsLoopback()) {
		return errors.New("the audio link must point to a public website")
	}
	lower := strings.ToLower(host)
	if !u.allowLocal && (lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".internal") || strings.HasSuffix(lower, ".local")) {
		return errors.New("the audio link must point to a public website")
	}
	if port := link.Port(); port != "" && port != "443" && !u.allowLocal {
		return errors.New("the audio link must use the standard https port")
	}
	return nil
}

// begin reserves the caller's single upload slot and a global slot.
func (u *mcpUploader) begin(ctx context.Context, userID int32) (func(), error) {
	u.mu.Lock()
	if u.active[userID] {
		u.mu.Unlock()
		return nil, errors.New("another upload is already in progress for this account; wait for it to finish")
	}
	u.active[userID] = true
	u.mu.Unlock()
	release := func() {
		u.mu.Lock()
		delete(u.active, userID)
		u.mu.Unlock()
	}
	select {
	case u.global <- struct{}{}:
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	case <-time.After(30 * time.Second):
		release()
		return nil, errors.New("Audius is busy with other uploads; try again in a minute")
	}
	return func() { <-u.global; release() }, nil
}

// download fetches the link into a temp file. The caller removes the file.
func (u *mcpUploader) download(ctx context.Context, raw string) (string, string, error) {
	link, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || len(raw) > 2048 {
		return "", "", errors.New("that isn't a valid link")
	}
	if err := u.checkFetchURL(link); err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.String(), nil)
	if err != nil {
		return "", "", errors.New("that isn't a valid link")
	}
	req.Header.Set("User-Agent", "audius-mcp-upload")
	res, err := u.fetch.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return "", "", fmt.Errorf("couldn't download the audio: %s", trunc(err.Error(), 120))
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("couldn't download the audio: the link answered %d", res.StatusCode)
	}
	if res.ContentLength > u.maxBytes {
		return "", "", errors.New("the audio file is larger than 200 MB")
	}

	name := path.Base(res.Request.URL.Path)
	if _, params, err := mime.ParseMediaType(res.Header.Get("Content-Disposition")); err == nil && params["filename"] != "" {
		name = path.Base(params["filename"])
	}
	ext := strings.ToLower(path.Ext(name))
	ctype, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if !mcpAudioExtensions[ext] && !strings.HasPrefix(ctype, "audio/") {
		return "", "", errors.New("the link doesn't look like an audio file (mp3, wav, flac, aiff, m4a or ogg)")
	}
	if !mcpAudioExtensions[ext] {
		ext = extForAudioType(ctype)
		name = "track" + ext
	}
	name = sanitizeUploadName(name)

	f, err := os.CreateTemp(u.tempDir, "mcp-upload-*"+ext)
	if err != nil {
		return "", "", errors.New("couldn't stage the upload")
	}
	n, err := io.Copy(f, io.LimitReader(res.Body, u.maxBytes+1))
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil || n == 0 || n > u.maxBytes {
		os.Remove(f.Name())
		if n > u.maxBytes {
			return "", "", errors.New("the audio file is larger than 200 MB")
		}
		return "", "", errors.New("couldn't download the audio")
	}
	return f.Name(), name, nil
}

func extForAudioType(ctype string) string {
	switch ctype {
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	case "audio/aiff", "audio/x-aiff":
		return ".aiff"
	case "audio/mp4", "audio/x-m4a", "audio/aac":
		return ".m4a"
	case "audio/ogg", "audio/opus":
		return ".ogg"
	}
	return ".mp3"
}

func sanitizeUploadName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 0x20 && r != 0x7f && r != '"' && r != '\\' && r != '/' {
			b.WriteRune(r)
		}
	}
	out := trunc(strings.TrimSpace(b.String()), 120)
	if out == "" {
		return "track.mp3"
	}
	return out
}

type mcpNodeUpload struct {
	ID           string            `json:"id"`
	Status       string            `json:"status"`
	Error        string            `json:"error"`
	OrigFileCID  string            `json:"orig_file_cid"`
	OrigFilename string            `json:"orig_filename"`
	Results      map[string]string `json:"results"`
	Probe        *struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	} `json:"probe"`
}

// send streams the file to an upload node and returns the node and upload.
func (u *mcpUploader) send(ctx context.Context, file, name string, userID int32) (string, *mcpNodeUpload, error) {
	var lastErr error
	for _, node := range u.nodes {
		up, err := u.sendTo(ctx, node, file, name, userID)
		if err == nil {
			return node, up, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no upload nodes configured")
	}
	return "", nil, lastErr
}

func (u *mcpUploader) sendTo(ctx context.Context, node, file, name string, userID int32) (*mcpNodeUpload, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		err := func() error {
			if err := mw.WriteField("template", "audio"); err != nil {
				return err
			}
			if err := mw.WriteField("userId", strconv.FormatInt(int64(userID), 10)); err != nil {
				return err
			}
			part, err := mw.CreateFormFile("files", name)
			if err != nil {
				return err
			}
			if _, err := io.Copy(part, f); err != nil {
				return err
			}
			return mw.Close()
		}()
		pw.CloseWithError(err)
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(node, "/")+"/uploads", pr)
	if err != nil {
		pr.CloseWithError(err)
		return nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	res, err := u.node.Do(req)
	if err != nil {
		return nil, errors.New("the upload node didn't answer")
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode/100 != 2 {
		return nil, fmt.Errorf("the upload node refused the file (%d)", res.StatusCode)
	}
	var ups []mcpNodeUpload
	if err := json.Unmarshal(body, &ups); err != nil || len(ups) == 0 || ups[0].ID == "" {
		return nil, errors.New("unexpected answer from the upload node")
	}
	return &ups[0], nil
}

func (u *mcpUploader) status(ctx context.Context, node, id string) (*mcpNodeUpload, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(node, "/")+"/uploads/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	res, err := u.node.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upload status %d", res.StatusCode)
	}
	var up mcpNodeUpload
	if err := json.Unmarshal(body, &up); err != nil {
		return nil, err
	}
	return &up, nil
}

// wait polls until the upload has a transcoded file, fails, or time runs out.
func (u *mcpUploader) wait(ctx context.Context, node string, up *mcpNodeUpload, d time.Duration) (*mcpNodeUpload, bool, error) {
	deadline := time.Now().Add(d)
	for {
		if up != nil {
			switch up.Status {
			case "error":
				msg := "the audio couldn't be processed"
				if up.Error != "" {
					msg += ": " + trunc(up.Error, 120)
				}
				return nil, false, errors.New(msg)
			}
			if up.Results["320"] != "" {
				return up, true, nil
			}
		}
		if time.Now().After(deadline) {
			return up, false, nil
		}
		select {
		case <-ctx.Done():
			return up, false, nil
		case <-time.After(u.pollEvery):
		}
		next, err := u.status(ctx, node, up.ID)
		if err == nil {
			up = next
		}
	}
}

// mcpUploadTicket lets finish_track_upload pick up an upload later. It is
// sealed so nobody can publish someone else's upload under their account.
type mcpUploadTicket struct {
	Node   string `json:"n"`
	ID     string `json:"i"`
	UserID int32  `json:"u"`
}

type mcpUploadInput struct {
	AudioURL    string `json:"audio_url" jsonschema:"public https link to the audio file"`
	Title       string `json:"title" jsonschema:"track title"`
	Genre       string `json:"genre" jsonschema:"an Audius genre, like Electronic, Hip-Hop/Rap or Lo-Fi"`
	Description string `json:"description,omitempty" jsonschema:"track description, up to 1000 characters"`
	Mood        string `json:"mood,omitempty" jsonschema:"mood, like Upbeat or Melancholy"`
	Tags        string `json:"tags,omitempty" jsonschema:"comma-separated tags"`
	Unlisted    bool   `json:"unlisted,omitempty" jsonschema:"true to publish as a hidden track only people with the link can find"`
}

type mcpFinishUploadInput struct {
	UploadID    string `json:"upload_id" jsonschema:"the upload_id that upload_track returned"`
	Title       string `json:"title" jsonschema:"track title"`
	Genre       string `json:"genre" jsonschema:"an Audius genre, like Electronic, Hip-Hop/Rap or Lo-Fi"`
	Description string `json:"description,omitempty" jsonschema:"track description, up to 1000 characters"`
	Mood        string `json:"mood,omitempty" jsonschema:"mood, like Upbeat or Melancholy"`
	Tags        string `json:"tags,omitempty" jsonschema:"comma-separated tags"`
	Unlisted    bool   `json:"unlisted,omitempty" jsonschema:"true to publish as a hidden track"`
}

type mcpTrackDetails struct {
	Title, Genre, Description, Mood, Tags string
	Unlisted                              bool
}

func (d *mcpTrackDetails) validate() error {
	d.Title = strings.TrimSpace(d.Title)
	if d.Title == "" || len(d.Title) > 200 {
		return errors.New("title must be 1 to 200 characters")
	}
	g, ok := canonical(mcpGenres, d.Genre)
	if !ok {
		return fmt.Errorf("unknown genre; use one of: %s", strings.Join(mcpGenres, ", "))
	}
	d.Genre = g
	if d.Mood != "" {
		m, ok := canonical(mcpMoods, d.Mood)
		if !ok {
			return fmt.Errorf("unknown mood; use one of: %s", strings.Join(mcpMoods, ", "))
		}
		d.Mood = m
	}
	if len(d.Description) > 1000 {
		return errors.New("description must be at most 1000 characters")
	}
	if len(d.Tags) > 500 {
		return errors.New("tags must be at most 500 characters")
	}
	return nil
}

func (m *mcpService) uploadTrack(ctx context.Context, c *mcpCaller, in mcpUploadInput) (any, error) {
	if m.uploads == nil || len(m.uploads.nodes) == 0 {
		return nil, errors.New("uploads aren't available right now")
	}
	d := mcpTrackDetails{Title: in.Title, Genre: in.Genre, Description: in.Description, Mood: in.Mood, Tags: in.Tags, Unlisted: in.Unlisted}
	if err := d.validate(); err != nil {
		return nil, err
	}
	key := strconv.FormatInt(int64(c.UserID), 10)
	if !m.uploads.hourly.allow(key) {
		return nil, errors.New("upload limit reached; try again later")
	}
	done, err := m.uploads.begin(ctx, c.UserID)
	if err != nil {
		return nil, err
	}
	defer done()

	file, name, err := m.uploads.download(ctx, in.AudioURL)
	if err != nil {
		return nil, err
	}
	defer os.Remove(file)

	node, up, err := m.uploads.send(ctx, file, name, c.UserID)
	if err != nil {
		return nil, err
	}
	m.logger.Info("mcp upload started")

	up, ready, err := m.uploads.wait(ctx, node, up, m.uploads.waitFor)
	if err != nil {
		return nil, err
	}
	if !ready {
		ticket, err := m.sealer.seal(mcpUploadPurpose, mcpUploadTicket{Node: node, ID: up.ID, UserID: c.UserID}, mcpUploadTicketTTL)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"published": false,
			"result":    "the audio is uploaded and still processing; call finish_track_upload with this upload_id in a minute or two",
			"upload_id": ticket,
		}, nil
	}
	return m.publishTrack(ctx, c, up, d)
}

func (m *mcpService) finishTrackUpload(ctx context.Context, c *mcpCaller, in mcpFinishUploadInput) (any, error) {
	if m.uploads == nil {
		return nil, errors.New("uploads aren't available right now")
	}
	var t mcpUploadTicket
	if err := m.sealer.open(mcpUploadPurpose, strings.TrimSpace(in.UploadID), &t); err != nil || t.UserID != c.UserID {
		return nil, errors.New("that upload_id isn't valid for this account or has expired")
	}
	known := false
	for _, n := range m.uploads.nodes {
		if n == t.Node {
			known = true
		}
	}
	if !known {
		return nil, errors.New("that upload_id isn't valid for this account or has expired")
	}
	d := mcpTrackDetails{Title: in.Title, Genre: in.Genre, Description: in.Description, Mood: in.Mood, Tags: in.Tags, Unlisted: in.Unlisted}
	if err := d.validate(); err != nil {
		return nil, err
	}
	up, err := m.uploads.status(ctx, t.Node, t.ID)
	if err != nil {
		return nil, errors.New("couldn't check the upload; try again shortly")
	}
	up, ready, err := m.uploads.wait(ctx, t.Node, up, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if !ready {
		return map[string]any{"published": false, "result": "still processing; try again in a minute", "upload_id": in.UploadID}, nil
	}
	return m.publishTrack(ctx, c, up, d)
}

func (m *mcpService) publishTrack(ctx context.Context, c *mcpCaller, up *mcpNodeUpload, d mcpTrackDetails) (any, error) {
	body := map[string]any{
		"title":           d.Title,
		"genre":           d.Genre,
		"track_cid":       up.Results["320"],
		"audio_upload_id": up.ID,
		"is_unlisted":     d.Unlisted,
	}
	if up.OrigFileCID != "" {
		body["orig_file_cid"] = up.OrigFileCID
	}
	if up.OrigFilename != "" {
		body["orig_filename"] = up.OrigFilename
	}
	if up.Probe != nil {
		if secs, err := strconv.ParseFloat(up.Probe.Format.Duration, 64); err == nil && secs > 0 {
			body["duration"] = secs
		}
	}
	if d.Description != "" {
		body["description"] = d.Description
	}
	if d.Mood != "" {
		body["mood"] = d.Mood
	}
	if d.Tags != "" {
		body["tags"] = d.Tags
	}
	res, err := m.callAPI(ctx, c, http.MethodPost, "/v1/tracks", nil, body)
	if err != nil {
		return nil, err
	}
	if res.Status/100 != 2 {
		return nil, apiError(res)
	}
	var out struct {
		TrackID string `json:"track_id"`
	}
	_ = json.Unmarshal(res.Body, &out)
	result := map[string]any{"published": true, "track_id": out.TrackID, "title": d.Title}
	if d.Unlisted {
		result["unlisted"] = true
	}
	return result, nil
}
