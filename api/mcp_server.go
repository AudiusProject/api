package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"api.audius.co/trashid"
	"api.audius.co/utils"
	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/adaptor"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

// mcpInternalHeader marks requests the MCP tools send to this server's own
// /v1 handlers. Its value is a random secret that never leaves the process,
// so outside callers can't use it to skip rate limits.
const mcpInternalHeader = "X-Audius-Mcp-Internal"

const (
	mcpMaxRequestBodyBytes = 1 << 20
	mcpReadTimeout         = 20 * time.Second
	mcpWriteTimeout        = 90 * time.Second
)

// mcpService serves the Audius MCP server at <publicURL>/mcp, along with the
// OAuth endpoints MCP clients sign in through (see mcp_oauth.go).
type mcpService struct {
	app            *ApiServer
	logger         *zap.Logger
	sealer         *mcpSealer
	publicURL      string
	clientID       string
	audiusAppURL   string
	internalSecret string
	httpHandler    http.Handler

	ipLimiter    *mcpKeyedLimiter
	userLimiter  *mcpKeyedLimiter
	writeLimiter *mcpKeyedLimiter
	uploads      *mcpUploader

	handlerOnce sync.Once
	handler     fasthttp.RequestHandler

	// dispatch sends an internal request to the /v1 API. Tests replace it to
	// stub write endpoints, which otherwise need a running chain.
	dispatch func(ctx context.Context, req *mcpAPIRequest) (*mcpAPIResponse, error)
}

type mcpAPIRequest struct {
	Method string
	Path   string
	Query  url.Values
	Body   any
	Token  string
	Write  bool
}

type mcpAPIResponse struct {
	Status int
	Body   []byte
}

// newMcpService returns nil when the MCP server isn't configured.
func newMcpService(app *ApiServer) (*mcpService, error) {
	cfg := app.config
	if cfg.MCPPublicURL == "" || cfg.MCPClientID == "" || cfg.MCPSigningSecret == "" {
		return nil, nil
	}
	if len(cfg.MCPSigningSecret) < 32 {
		return nil, errors.New("mcpSigningSecret must be at least 32 characters")
	}
	pub, err := url.Parse(cfg.MCPPublicURL)
	if err != nil || (pub.Scheme != "https" && !(pub.Scheme == "http" && isLoopbackHost(pub.Hostname()))) || pub.Host == "" {
		return nil, fmt.Errorf("mcpPublicUrl must be an https origin, got %q", cfg.MCPPublicURL)
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	audiusAppURL := cfg.AudiusAppUrl
	if audiusAppURL == "" {
		audiusAppURL = "https://audius.co"
	}

	m := &mcpService{
		app:            app,
		logger:         app.logger.With(zap.String("component", "mcp")),
		sealer:         newMcpSealer(cfg.MCPSigningSecret),
		publicURL:      strings.TrimSuffix(cfg.MCPPublicURL, "/"),
		clientID:       normalizeClientID(cfg.MCPClientID),
		audiusAppURL:   strings.TrimSuffix(audiusAppURL, "/"),
		internalSecret: hex.EncodeToString(secret),
		// Before sign-in checks, per client IP, to protect token lookups.
		ipLimiter: newMcpKeyedLimiter(rate.Limit(20), 60),
		// Per signed-in user, for every MCP request.
		userLimiter: newMcpKeyedLimiter(rate.Limit(5), 30),
		// Per signed-in user, for tools that change something.
		writeLimiter: newMcpKeyedLimiter(rate.Every(3*time.Second), 10),
		uploads:      newMcpUploader(cfg.UploadNodes),
	}
	m.dispatch = m.dispatchInProcess

	server := m.newServer()
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// This is a public server behind a load balancer, not a local one, so
		// the SDK's localhost DNS-rebinding check doesn't apply.
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        mcpMaxRequestBodyBytes,
	})
	m.httpHandler = auth.RequireBearerToken(m.verifyToken, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: m.publicURL + "/.well-known/oauth-protected-resource/mcp",
		// Expiry is enforced by the token lookup (expires_at > NOW()).
		AllowMissingExpiration: true,
	})(m.limitPerUser(streamable))
	return m, nil
}

func (m *mcpService) registerRoutes(app *fiber.App) {
	app.Get("/.well-known/oauth-protected-resource", m.protectedResourceMetadata)
	app.Get("/.well-known/oauth-protected-resource/mcp", m.protectedResourceMetadata)
	app.Get("/.well-known/oauth-authorization-server", m.authorizationServerMetadata)
	app.Get("/.well-known/oauth-authorization-server/mcp", m.authorizationServerMetadata)

	oauth := app.Group("/mcp/oauth", m.limitPerIP)
	oauth.Post("/register", m.register)
	oauth.Get("/authorize", m.authorizeGet)
	oauth.Post("/authorize", m.authorizePost)
	oauth.Get("/callback", m.callback)
	oauth.Post("/token", m.token)

	mcpHandler := adaptor.HTTPHandler(m.httpHandler)
	app.All("/mcp", m.limitPerIP, mcpHandler)
}

// skipsRateLimit reports whether the global rate limiter should let this
// request through: MCP traffic is limited per IP and per user here instead
// (otherwise every MCP user would share the MCP app's one limit), and the
// tools' internal calls have already been counted.
func (m *mcpService) skipsRateLimit(c *fiber.Ctx) bool {
	if v := c.Get(mcpInternalHeader); v != "" {
		return subtle.ConstantTimeCompare([]byte(v), []byte(m.internalSecret)) == 1
	}
	p := c.Path()
	return p == "/mcp" || strings.HasPrefix(p, "/mcp/oauth/") || strings.HasPrefix(p, "/.well-known/oauth-")
}

func (m *mcpService) limitPerIP(c *fiber.Ctx) error {
	if !m.ipLimiter.allow(utils.GetIP(c)) {
		c.Set(fiber.HeaderRetryAfter, "1")
		return c.Status(fiber.StatusTooManyRequests).SendString("Too many requests")
	}
	return c.Next()
}

func (m *mcpService) limitPerUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := auth.TokenInfoFromContext(r.Context())
		if info != nil && !m.userLimiter.allow(info.UserID) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Too many requests", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// verifyToken accepts only live Audius OAuth access tokens issued to the MCP
// app. Tokens for other developer apps don't work here, even though they're
// valid on the rest of the API.
func (m *mcpService) verifyToken(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	if len(token) == 0 || len(token) > 512 {
		return nil, auth.ErrInvalidToken
	}
	entry, ok := m.app.lookupOAuthAccessTokenCtx(ctx, token)
	if !ok || normalizeClientID(entry.ClientID) != m.clientID || entry.UserID <= 0 {
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{
		Scopes: []string{entry.Scope},
		UserID: strconv.FormatInt(int64(entry.UserID), 10),
		Extra:  map[string]any{"token": token},
	}, nil
}

// mcpCaller is the signed-in user a tool call acts for.
type mcpCaller struct {
	UserID   int32
	HashID   string
	Token    string
	CanWrite bool
}

func callerFromRequest(req *mcp.CallToolRequest) (*mcpCaller, error) {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return nil, errors.New("not signed in")
	}
	info := req.Extra.TokenInfo
	id, err := strconv.ParseInt(info.UserID, 10, 32)
	if err != nil || id <= 0 {
		return nil, errors.New("not signed in")
	}
	token, _ := info.Extra["token"].(string)
	if token == "" {
		return nil, errors.New("not signed in")
	}
	hashID, err := trashid.EncodeHashId(int(id))
	if err != nil {
		return nil, errors.New("not signed in")
	}
	canWrite := false
	for _, s := range info.Scopes {
		if s == "write" {
			canWrite = true
		}
	}
	return &mcpCaller{UserID: int32(id), HashID: hashID, Token: token, CanWrite: canWrite}, nil
}

// --- calling the /v1 API in-process ---

// callAPI runs a request against this server's own /v1 handlers as the
// caller. user_id always comes from the token, never from tool input, and
// the request carries the caller's own token, so the API's usual sign-in,
// grant and scope checks all apply.
func (m *mcpService) callAPI(ctx context.Context, caller *mcpCaller, method, path string, query url.Values, body any) (*mcpAPIResponse, error) {
	if !strings.HasPrefix(path, "/v1/") {
		return nil, errors.New("invalid path")
	}
	if query == nil {
		query = url.Values{}
	}
	query.Set("user_id", caller.HashID)
	return m.dispatch(ctx, &mcpAPIRequest{
		Method: method,
		Path:   path,
		Query:  query,
		Body:   body,
		Token:  caller.Token,
		Write:  method != http.MethodGet,
	})
}

func (m *mcpService) dispatchInProcess(ctx context.Context, r *mcpAPIRequest) (*mcpAPIResponse, error) {
	m.handlerOnce.Do(func() { m.handler = m.app.Handler() })

	var req fasthttp.Request
	req.Header.SetMethod(r.Method)
	req.SetRequestURI(r.Path + "?" + r.Query.Encode())
	req.Header.SetHost(hostOf(m.publicURL))
	req.Header.Set(fiber.HeaderAuthorization, "Bearer "+r.Token)
	req.Header.Set(mcpInternalHeader, m.internalSecret)
	req.Header.Set(fiber.HeaderUserAgent, "audius-mcp")
	if r.Body != nil {
		b, err := json.Marshal(r.Body)
		if err != nil {
			return nil, err
		}
		req.Header.SetContentType(fiber.MIMEApplicationJSON)
		req.SetBody(b)
	}

	var rctx fasthttp.RequestCtx
	rctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, nil)

	timeout := mcpReadTimeout
	if r.Write {
		timeout = mcpWriteTimeout
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.handler(&rctx)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		// The handler keeps running (a write may still land); report that we
		// don't know the outcome rather than guessing.
		return nil, errors.New("Audius took too long to respond; the change may still go through, so check before retrying")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &mcpAPIResponse{
		Status: rctx.Response.StatusCode(),
		Body:   append([]byte(nil), rctx.Response.Body()...),
	}, nil
}

// apiError turns a non-2xx response into a short error for the model.
func apiError(res *mcpAPIResponse) error {
	var body struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
	}
	msg := ""
	if json.Unmarshal(res.Body, &body) == nil {
		switch e := body.Error.(type) {
		case string:
			msg = e
		case map[string]any:
			if s, ok := e["message"].(string); ok {
				msg = s
			}
		}
		if msg == "" {
			msg = body.Message
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(bytes.ToValidUTF8(res.Body, nil)))
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	switch res.Status {
	case http.StatusNotFound:
		if msg == "" {
			msg = "not found"
		}
		return fmt.Errorf("not found: %s", msg)
	case http.StatusUnauthorized:
		return errors.New("your Audius sign-in has expired; reconnect Audius")
	case http.StatusForbidden:
		return fmt.Errorf("Audius refused this: %s", msg)
	}
	if msg == "" {
		msg = http.StatusText(res.Status)
	}
	return fmt.Errorf("Audius API error (%d): %s", res.Status, msg)
}

// --- rate limiting ---

type mcpKeyedLimiter struct {
	mu        sync.Mutex
	limit     rate.Limit
	burst     int
	entries   map[string]*mcpLimiterEntry
	lastSweep time.Time
}

type mcpLimiterEntry struct {
	lim  *rate.Limiter
	seen time.Time
}

func newMcpKeyedLimiter(limit rate.Limit, burst int) *mcpKeyedLimiter {
	return &mcpKeyedLimiter{limit: limit, burst: burst, entries: map[string]*mcpLimiterEntry{}, lastSweep: time.Now()}
}

func (k *mcpKeyedLimiter) allow(key string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := time.Now()
	if now.Sub(k.lastSweep) > time.Minute {
		for key, e := range k.entries {
			// Only forget a key once its bucket has refilled, so dropping it
			// can't hand anyone a fresh allowance early.
			if now.Sub(e.seen) > 10*time.Minute && e.lim.TokensAt(now) >= float64(k.burst) {
				delete(k.entries, key)
			}
		}
		k.lastSweep = now
	}
	e, ok := k.entries[key]
	if !ok {
		e = &mcpLimiterEntry{lim: rate.NewLimiter(k.limit, k.burst)}
		k.entries[key] = e
	}
	e.seen = now
	return e.lim.AllowN(now, 1)
}
