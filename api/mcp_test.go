package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"api.audius.co/config"
	"api.audius.co/database"
	"api.audius.co/trashid"
	"github.com/gagliardetto/solana-go"
	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	mcpTestPublicURL      = "http://localhost:1323"
	mcpTestClientID       = "0xaabb000000000000000000000000000000000001" // seedOAuthTestData's app
	mcpTestClientRedirect = "https://claude.ai/api/mcp/auth_callback"
	mcpTestVerifier       = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
)

func mcpTestChallenge() string {
	h := sha256.Sum256([]byte(mcpTestVerifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// mcpTestApp is emptyTestApp with the MCP server switched on for the app
// seedOAuthTestData creates, and that app's callback registered.
func mcpTestApp(t *testing.T, uploadNodes ...string) *ApiServer {
	t.Helper()
	pool := database.CreateTestDatabase(t, "test_api")
	app := NewApiServer(config.Config{
		Env:                "test",
		LogLevel:           "fatal",
		ReadDbUrl:          pool.Config().ConnString(),
		WriteDbUrl:         pool.Config().ConnString(),
		EsUrl:              "http://localhost:21401",
		DelegatePrivateKey: "0633fddb74e32b3cbc64382e405146319c11a1a52dc96598e557c5dbe2f31468",
		SolanaConfig:       config.SolanaConfig{RpcProviders: []string{""}, StakingBridgeUsdcTokenAccount: solana.MustPublicKeyFromBase58(config.DevStakingBridgeUsdcTokenAccount)},
		AudiusAppUrl:       "http://localhost:1323",
		ChainId:            "audius-devnet",
		UploadNodes:        uploadNodes,
		MCPPublicURL:       mcpTestPublicURL,
		MCPClientID:        mcpTestClientID,
		MCPSigningSecret:   "test-signing-secret-that-is-at-least-32-bytes",
	})
	t.Cleanup(func() {
		app.commsRpcProcessor.Shutdown()
		app.pool.Close()
		if app.writePool != nil {
			app.writePool.Close()
		}
	})
	require.NotNil(t, app.mcp)
	clientID := seedOAuthTestData(t, app)
	require.Equal(t, mcpTestClientID, clientID)
	database.SeedTable(app.pool.Replicas[0], "oauth_redirect_uris", []map[string]any{
		{"client_id": clientID, "redirect_uri": mcpTestPublicURL + "/mcp/oauth/callback"},
	})
	return app
}

func mcpDo(t *testing.T, app *ApiServer, req *http.Request) (*http.Response, []byte) {
	t.Helper()
	res, err := app.Test(req, -1)
	require.NoError(t, err)
	body, _ := io.ReadAll(res.Body)
	return res, body
}

func mcpRegister(t *testing.T, app *ApiServer, redirects ...string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"client_name": "Claude", "redirect_uris": redirects})
	req := httptest.NewRequest("POST", "/mcp/oauth/register", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	res, body := mcpDo(t, app, req)
	require.Equal(t, 201, res.StatusCode, string(body))
	id := gjson.GetBytes(body, "client_id").String()
	require.NotEmpty(t, id)
	return id
}

var mcpHiddenRequest = regexp.MustCompile(`name="request" value="([^"]+)"`)

// mcpSignIn runs the whole browser flow for user 100 and returns the client's
// token response.
func mcpSignIn(t *testing.T, app *ApiServer, clientID, scope string) (access, refresh string) {
	t.Helper()
	code := mcpAuthorizeCode(t, app, clientID, scope)
	res, body := mcpToken(t, app, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"redirect_uri":  {mcpTestClientRedirect},
		"code_verifier": {mcpTestVerifier},
	})
	require.Equal(t, 200, res.StatusCode, string(body))
	assert.Equal(t, "no-store", res.Header.Get("Cache-Control"))
	access = gjson.GetBytes(body, "access_token").String()
	refresh = gjson.GetBytes(body, "refresh_token").String()
	require.NotEmpty(t, access)
	require.NotEmpty(t, refresh)
	assert.Equal(t, scope, gjson.GetBytes(body, "scope").String())
	return
}

func mcpAuthorizeCode(t *testing.T, app *ApiServer, clientID, scope string) string {
	t.Helper()
	q := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {mcpTestClientRedirect},
		"response_type":         {"code"},
		"code_challenge":        {mcpTestChallenge()},
		"code_challenge_method": {"S256"},
		"state":                 {"client-state-123"},
		"scope":                 {scope},
		"resource":              {mcpTestPublicURL + "/mcp"},
	}
	res, page := mcpDo(t, app, httptest.NewRequest("GET", "/mcp/oauth/authorize?"+q.Encode(), nil))
	require.Equal(t, 200, res.StatusCode, string(page))
	m := mcpHiddenRequest.FindSubmatch(page)
	require.NotNil(t, m, "consent form not found")
	var cookie *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == "mcp_consent" {
			cookie = c
		}
	}
	require.NotNil(t, cookie)

	form := url.Values{"request": {string(m[1])}, "decision": {"approve"}}
	req := httptest.NewRequest("POST", "/mcp/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", mcpTestPublicURL)
	req.AddCookie(cookie)
	res, body := mcpDo(t, app, req)
	require.Equal(t, 302, res.StatusCode, string(body))
	upstream, err := url.Parse(res.Header.Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "/oauth/auth", upstream.Path)
	uq := upstream.Query()
	require.Equal(t, strings.TrimPrefix(mcpTestClientID, "0x"), uq.Get("client_id"))
	require.Equal(t, mcpTestPublicURL+"/mcp/oauth/callback", uq.Get("redirect_uri"))
	require.Equal(t, mcpTestChallenge(), uq.Get("code_challenge"))
	require.Equal(t, scope, uq.Get("scope"))

	// What audius.co's sign-in page does once the user approves.
	status, authBody := oauthPostJSON(t, app, "/v1/oauth/authorize", map[string]string{
		"token":                 makeOAuthJWT(t, 100, oauthTestPrivKeyHex),
		"client_id":             mcpTestClientID,
		"redirect_uri":          uq.Get("redirect_uri"),
		"code_challenge":        uq.Get("code_challenge"),
		"code_challenge_method": "S256",
		"scope":                 scope,
	})
	require.Equal(t, 200, status, string(authBody))
	audiusCode := gjson.GetBytes(authBody, "code").String()

	cb := url.Values{"code": {audiusCode}, "state": {uq.Get("state")}}
	res, body = mcpDo(t, app, httptest.NewRequest("GET", "/mcp/oauth/callback?"+cb.Encode(), nil))
	require.Equal(t, 302, res.StatusCode, string(body))
	back, err := url.Parse(res.Header.Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "claude.ai", back.Host)
	require.Equal(t, "client-state-123", back.Query().Get("state"))
	require.Equal(t, mcpTestPublicURL, back.Query().Get("iss"))
	code := back.Query().Get("code")
	require.NotEmpty(t, code)
	require.NotEqual(t, audiusCode, code, "the raw audius.co code must never reach the client")
	return code
}

func mcpToken(t *testing.T, app *ApiServer, form url.Values) (*http.Response, []byte) {
	t.Helper()
	req := httptest.NewRequest("POST", "/mcp/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return mcpDo(t, app, req)
}

var mcpRPCID int

func mcpRPC(t *testing.T, app *ApiServer, token, method string, params any) (*http.Response, gjson.Result) {
	t.Helper()
	mcpRPCID++
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": mcpRPCID, "method": method, "params": params})
	req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, body := mcpDo(t, app, req)
	return res, gjson.ParseBytes(body)
}

// mcpCall calls a tool and returns its JSON text result, or the error text.
func mcpCall(t *testing.T, app *ApiServer, token, tool string, args map[string]any) (gjson.Result, bool) {
	t.Helper()
	res, out := mcpRPC(t, app, token, "tools/call", map[string]any{"name": tool, "arguments": args})
	require.Equal(t, 200, res.StatusCode, out.Raw)
	require.False(t, out.Get("error").Exists(), out.Raw)
	text := out.Get("result.content.0.text").String()
	if out.Get("result.isError").Bool() {
		return gjson.Result{Type: gjson.String, Str: text}, false
	}
	return gjson.Parse(text), true
}

func TestMcp_DisabledByDefault(t *testing.T) {
	app := emptyTestApp(t)
	assert.Nil(t, app.mcp)
	res, _ := mcpDo(t, app, httptest.NewRequest("GET", "/.well-known/oauth-protected-resource/mcp", nil))
	assert.NotEqual(t, 200, res.StatusCode)
}

func TestMcp_Metadata(t *testing.T) {
	app := mcpTestApp(t)
	res, body := mcpDo(t, app, httptest.NewRequest("GET", "/.well-known/oauth-protected-resource/mcp", nil))
	require.Equal(t, 200, res.StatusCode)
	assert.Equal(t, mcpTestPublicURL+"/mcp", gjson.GetBytes(body, "resource").String())
	assert.Equal(t, mcpTestPublicURL, gjson.GetBytes(body, "authorization_servers.0").String())

	res, body = mcpDo(t, app, httptest.NewRequest("GET", "/.well-known/oauth-authorization-server", nil))
	require.Equal(t, 200, res.StatusCode)
	assert.Equal(t, mcpTestPublicURL+"/mcp/oauth/token", gjson.GetBytes(body, "token_endpoint").String())
	assert.Equal(t, mcpTestPublicURL+"/mcp/oauth/register", gjson.GetBytes(body, "registration_endpoint").String())
	assert.Equal(t, `["S256"]`, gjson.GetBytes(body, "code_challenge_methods_supported").Raw)
}

func TestMcp_RegisterValidatesRedirects(t *testing.T) {
	app := mcpTestApp(t)
	mcpRegister(t, app, "https://claude.ai/api/mcp/auth_callback")
	mcpRegister(t, app, "http://127.0.0.1:33418/callback", "http://localhost:6274/oauth/callback")
	mcpRegister(t, app, "cursor://anysphere.cursor-retrieval/oauth/callback")

	for _, bad := range [][]string{
		{},
		{"http://evil.example.com/cb"},
		{"javascript:alert(1)"},
		{"data:text/html,hi"},
		{"https://claude.ai/cb#frag"},
		{"https://user:pass@claude.ai/cb"},
		{"https:///nohost"},
		{"a", "b", "c", "d", "e", "f"},
	} {
		b, _ := json.Marshal(map[string]any{"client_name": "x", "redirect_uris": bad})
		req := httptest.NewRequest("POST", "/mcp/oauth/register", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		res, body := mcpDo(t, app, req)
		assert.Equal(t, 400, res.StatusCode, "%v: %s", bad, body)
	}

	// Confidential clients aren't supported.
	b, _ := json.Marshal(map[string]any{"redirect_uris": []string{mcpTestClientRedirect}, "token_endpoint_auth_method": "client_secret_basic"})
	req := httptest.NewRequest("POST", "/mcp/oauth/register", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	res, _ := mcpDo(t, app, req)
	assert.Equal(t, 400, res.StatusCode)
}

func TestMcp_AuthorizeRejectsBadRequests(t *testing.T) {
	app := mcpTestApp(t)
	clientID := mcpRegister(t, app, mcpTestClientRedirect)

	base := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {mcpTestClientRedirect},
		"response_type":         {"code"},
		"code_challenge":        {mcpTestChallenge()},
		"code_challenge_method": {"S256"},
		"state":                 {"s"},
	}
	with := func(k, v string) string {
		q := url.Values{}
		for kk, vv := range base {
			q[kk] = vv
		}
		if v == "" {
			q.Del(k)
		} else {
			q.Set(k, v)
		}
		return "/mcp/oauth/authorize?" + q.Encode()
	}

	// Unknown client or redirect: a plain error page, never a redirect.
	for _, path := range []string{
		with("client_id", "made-up"),
		with("redirect_uri", "https://evil.example.com/cb"),
	} {
		res, _ := mcpDo(t, app, httptest.NewRequest("GET", path, nil))
		assert.Equal(t, 400, res.StatusCode, path)
		assert.Empty(t, res.Header.Get("Location"))
	}
	// A tampered client_id fails the seal check.
	mid := len(clientID) / 2
	swapped := byte('A')
	if clientID[mid] == swapped {
		swapped = 'B'
	}
	tampered := clientID[:mid] + string(swapped) + clientID[mid+1:]
	res, _ := mcpDo(t, app, httptest.NewRequest("GET", with("client_id", tampered), nil))
	assert.Equal(t, 400, res.StatusCode)

	// Known client, bad PKCE or response type: error back to the client.
	for _, path := range []string{
		with("code_challenge_method", "plain"),
		with("code_challenge", ""),
		with("response_type", "token"),
		with("resource", "https://other.example.com/mcp"),
	} {
		res, _ := mcpDo(t, app, httptest.NewRequest("GET", path, nil))
		assert.Equal(t, 302, res.StatusCode, path)
		loc, _ := url.Parse(res.Header.Get("Location"))
		assert.Equal(t, "claude.ai", loc.Host)
		assert.NotEmpty(t, loc.Query().Get("error"))
	}

	// The consent page is not frameable and escapes the client's name.
	b, _ := json.Marshal(map[string]any{"client_name": `<script>alert(1)</script>`, "redirect_uris": []string{mcpTestClientRedirect}})
	req := httptest.NewRequest("POST", "/mcp/oauth/register", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	_, regBody := mcpDo(t, app, req)
	base.Set("client_id", gjson.GetBytes(regBody, "client_id").String())
	res, page := mcpDo(t, app, httptest.NewRequest("GET", with("state", "s"), nil))
	require.Equal(t, 200, res.StatusCode)
	assert.Equal(t, "DENY", res.Header.Get("X-Frame-Options"))
	assert.Contains(t, res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'")
	assert.NotContains(t, string(page), "<script>alert(1)</script>")
}

func TestMcp_ConsentNeedsCookieAndOrigin(t *testing.T) {
	app := mcpTestApp(t)
	clientID := mcpRegister(t, app, mcpTestClientRedirect)
	q := url.Values{
		"client_id": {clientID}, "redirect_uri": {mcpTestClientRedirect}, "response_type": {"code"},
		"code_challenge": {mcpTestChallenge()}, "code_challenge_method": {"S256"}, "state": {"s"},
	}
	res, page := mcpDo(t, app, httptest.NewRequest("GET", "/mcp/oauth/authorize?"+q.Encode(), nil))
	require.Equal(t, 200, res.StatusCode)
	sealed := string(mcpHiddenRequest.FindSubmatch(page)[1])
	cookie := res.Cookies()[0]

	post := func(origin, fetchSite string, c *http.Cookie, decision string) *http.Response {
		form := url.Values{"request": {sealed}, "decision": {decision}}
		req := httptest.NewRequest("POST", "/mcp/oauth/authorize", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if fetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", fetchSite)
		}
		if c != nil {
			req.AddCookie(c)
		}
		res, _ := mcpDo(t, app, req)
		return res
	}
	wrong := &http.Cookie{Name: cookie.Name, Value: "wrong"}

	// Anything a browser marks as coming from another site is refused,
	// even with the right cookie.
	assert.Equal(t, 403, post("https://evil.example.com", "", cookie, "approve").StatusCode, "foreign origin")
	assert.Equal(t, 403, post("", "cross-site", cookie, "approve").StatusCode, "cross-site fetch")
	assert.Equal(t, 403, post("null", "cross-site", cookie, "approve").StatusCode, "sandboxed frame elsewhere")
	assert.Equal(t, 403, post("", "same-site", cookie, "approve").StatusCode, "sibling subdomain")

	// With no positive proof that the post came from our page, it's refused.
	assert.Equal(t, 403, post("", "", nil, "approve").StatusCode, "no proof at all")
	assert.Equal(t, 403, post("null", "", nil, "approve").StatusCode, "null origin, no cookie")
	assert.Equal(t, 403, post("", "", wrong, "approve").StatusCode, "wrong cookie only")

	// Any one proof is enough. Phone in-app browsers often lose the cookie
	// but still name our origin or mark the post same-origin.
	assert.Equal(t, 302, post(mcpTestPublicURL, "", nil, "approve").StatusCode, "our origin, no cookie")
	assert.Equal(t, 302, post("null", "same-origin", nil, "approve").StatusCode, "same-origin fetch, no cookie")
	assert.Equal(t, 302, post(mcpTestPublicURL, "same-origin", wrong, "approve").StatusCode, "stale cookie from another load")
	assert.Equal(t, 302, post("", "", cookie, "approve").StatusCode, "cookie only")
	assert.Equal(t, "same-origin", res.Header.Get("Referrer-Policy"), "consent page must let the browser send its Origin")

	res = post(mcpTestPublicURL, "same-origin", nil, "deny")
	require.Equal(t, 302, res.StatusCode)
	loc, _ := url.Parse(res.Header.Get("Location"))
	assert.Equal(t, "access_denied", loc.Query().Get("error"))
	assert.Equal(t, "s", loc.Query().Get("state"))

	res = post(mcpTestPublicURL, "same-origin", nil, "approve")
	require.Equal(t, 302, res.StatusCode)
	assert.True(t, strings.HasPrefix(res.Header.Get("Location"), "http://localhost:1323/oauth/auth?"), res.Header.Get("Location"))
}

func TestMcp_FullSignInAndReadTools(t *testing.T) {
	app := mcpTestApp(t)
	clientID := mcpRegister(t, app, mcpTestClientRedirect)
	access, refresh := mcpSignIn(t, app, clientID, "write")

	res, out := mcpRPC(t, app, access, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "1"},
	})
	require.Equal(t, 200, res.StatusCode, out.Raw)
	assert.Equal(t, "audius", strings.ToLower(out.Get("result.serverInfo.name").String()))

	res, out = mcpRPC(t, app, access, "tools/list", map[string]any{})
	require.Equal(t, 200, res.StatusCode, out.Raw)
	names := map[string]bool{}
	for _, tool := range out.Get("result.tools").Array() {
		names[tool.Get("name").String()] = true
	}
	for _, want := range []string{"get_me", "search_tracks", "get_trending_tracks", "favorite_track", "create_playlist", "upload_track"} {
		assert.True(t, names[want], want)
	}
	for name := range names {
		assert.NotContains(t, name, "message", "no DM tools")
	}

	me, ok := mcpCall(t, app, access, "get_me", map[string]any{})
	require.True(t, ok, me.String())
	assert.Equal(t, "oauthuser", me.Get("handle").String())
	assert.Equal(t, trashid.MustEncodeHashID(100), me.Get("id").String())

	u, ok := mcpCall(t, app, access, "get_user", map[string]any{"handle": "@oauthuser"})
	require.True(t, ok, u.String())
	assert.Equal(t, "OAuth User", u.Get("name").String())

	bad, ok := mcpCall(t, app, access, "get_user", map[string]any{"user_id": "../../v1/x"})
	assert.False(t, ok)
	assert.NotEmpty(t, bad.String())

	// Refresh works and rotates.
	r2, body := mcpToken(t, app, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}})
	require.Equal(t, 200, r2.StatusCode, string(body))
	assert.NotEqual(t, access, gjson.GetBytes(body, "access_token").String())
}

func TestMcp_TokenEndpointChecks(t *testing.T) {
	app := mcpTestApp(t)
	clientID := mcpRegister(t, app, mcpTestClientRedirect)
	otherClient := mcpRegister(t, app, mcpTestClientRedirect)

	code := mcpAuthorizeCode(t, app, clientID, "read")
	for name, form := range map[string]url.Values{
		"wrong client":   {"grant_type": {"authorization_code"}, "code": {code}, "client_id": {otherClient}, "redirect_uri": {mcpTestClientRedirect}, "code_verifier": {mcpTestVerifier}},
		"wrong redirect": {"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {"https://claude.ai/other"}, "code_verifier": {mcpTestVerifier}},
		"no verifier":    {"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {mcpTestClientRedirect}},
		"unknown client": {"grant_type": {"authorization_code"}, "code": {code}, "client_id": {"nope"}, "redirect_uri": {mcpTestClientRedirect}, "code_verifier": {mcpTestVerifier}},
		"forged code":    {"grant_type": {"authorization_code"}, "code": {"x.y"}, "client_id": {clientID}, "redirect_uri": {mcpTestClientRedirect}, "code_verifier": {mcpTestVerifier}},
	} {
		res, body := mcpToken(t, app, form)
		assert.GreaterOrEqual(t, res.StatusCode, 400, "%s: %s", name, body)
		assert.False(t, gjson.GetBytes(body, "access_token").Exists(), name)
	}

	// A wrong verifier fails at the audius.co code, which is then used up.
	res, body := mcpToken(t, app, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {mcpTestClientRedirect}, "code_verifier": {"wrong-verifier-wrong-verifier-wrong-verifier-1"}})
	assert.Equal(t, 400, res.StatusCode, string(body))

	// Codes are single use.
	code = mcpAuthorizeCode(t, app, clientID, "read")
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {mcpTestClientRedirect}, "code_verifier": {mcpTestVerifier}}
	res, body = mcpToken(t, app, form)
	require.Equal(t, 200, res.StatusCode, string(body))
	res, _ = mcpToken(t, app, form)
	assert.Equal(t, 400, res.StatusCode)
}

func TestMcp_RejectsMissingAndForeignTokens(t *testing.T) {
	app := mcpTestApp(t)

	res, _ := mcpRPC(t, app, "", "tools/list", map[string]any{})
	assert.Equal(t, 401, res.StatusCode)
	assert.Contains(t, res.Header.Get("WWW-Authenticate"), "resource_metadata=")

	res, _ = mcpRPC(t, app, "not-a-token", "tools/list", map[string]any{})
	assert.Equal(t, 401, res.StatusCode)

	// A real token for a different developer app is not accepted here.
	otherApp := "0xaabb000000000000000000000000000000000002"
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"developer_apps": {{"address": otherApp, "user_id": 100, "name": "Other", "is_delete": false}},
	})
	foreign, _ := insertTestTokens(t, app, otherApp, 100, "write", "family-foreign", time.Hour, time.Hour)
	res, _ = mcpRPC(t, app, foreign, "tools/list", map[string]any{})
	assert.Equal(t, 401, res.StatusCode)

	// An expired MCP token isn't either.
	expired, _ := insertTestTokens(t, app, mcpTestClientID, 100, "write", "family-expired", -time.Minute, time.Hour)
	res, _ = mcpRPC(t, app, expired, "tools/list", map[string]any{})
	assert.Equal(t, 401, res.StatusCode)
}

// stubDispatch records the tools' internal API calls and answers them.
type mcpStub struct {
	mu    sync.Mutex
	calls []*mcpAPIRequest
	reply func(req *mcpAPIRequest) (int, any)
}

func (s *mcpStub) install(m *mcpService) {
	m.dispatch = func(_ context.Context, req *mcpAPIRequest) (*mcpAPIResponse, error) {
		s.mu.Lock()
		s.calls = append(s.calls, req)
		s.mu.Unlock()
		status, body := s.reply(req)
		b, _ := json.Marshal(body)
		return &mcpAPIResponse{Status: status, Body: b}, nil
	}
}

func TestMcp_WriteToolsActOnlyForTheCaller(t *testing.T) {
	app := mcpTestApp(t)
	me := trashid.MustEncodeHashID(100)
	someoneElse := trashid.MustEncodeHashID(200)
	access, _ := insertTestTokens(t, app, mcpTestClientID, 100, "write", "family-w", time.Hour, time.Hour)
	readOnly, _ := insertTestTokens(t, app, mcpTestClientID, 100, "read", "family-r", time.Hour, time.Hour)

	stub := &mcpStub{reply: func(req *mcpAPIRequest) (int, any) {
		switch {
		case req.Method == "GET" && req.Path == "/v1/playlists/mine1":
			return 200, map[string]any{"data": []any{map[string]any{"id": "mine1", "playlist_name": "Mine", "user": map[string]any{"id": me},
				"playlist_contents": []any{map[string]any{"track_id": "t1", "timestamp": 1}, map[string]any{"track_id": "", "timestamp": 2}}}}}
		case req.Method == "GET" && req.Path == "/v1/playlists/theirs":
			return 200, map[string]any{"data": []any{map[string]any{"id": "theirs", "playlist_name": "Theirs", "user": map[string]any{"id": someoneElse}}}}
		case req.Method == "GET" && strings.HasPrefix(req.Path, "/v1/tracks/"):
			id := strings.TrimPrefix(req.Path, "/v1/tracks/")
			owner := me
			if id == "notmine" {
				owner = someoneElse
			}
			return 200, map[string]any{"data": map[string]any{"id": id, "title": "T", "user": map[string]any{"id": owner}}}
		case req.Method == "POST" && req.Path == "/v1/playlists":
			return 200, map[string]any{"playlist_id": "newpl", "transaction_hash": "0x1"}
		default:
			return 200, map[string]any{"success": true}
		}
	}}
	stub.install(app.mcp)

	res, ok := mcpCall(t, app, access, "favorite_track", map[string]any{"track_id": "abc12"})
	require.True(t, ok, res.String())
	_, ok = mcpCall(t, app, access, "follow_user", map[string]any{"user_id": someoneElse})
	require.True(t, ok)
	_, ok = mcpCall(t, app, access, "follow_user", map[string]any{"user_id": me})
	assert.False(t, ok, "can't follow yourself")
	res, ok = mcpCall(t, app, access, "create_playlist", map[string]any{"name": "Road trip", "track_ids": []string{"t1", "t2"}})
	require.True(t, ok, res.String())
	assert.Equal(t, "newpl", res.Get("playlist_id").String())

	res, ok = mcpCall(t, app, access, "add_track_to_playlist", map[string]any{"playlist_id": "mine1", "track_id": "t9"})
	require.True(t, ok, res.String())
	assert.Equal(t, "added", res.Get("result").String())
	res, ok = mcpCall(t, app, access, "add_track_to_playlist", map[string]any{"playlist_id": "theirs", "track_id": "t9"})
	assert.False(t, ok)
	assert.Contains(t, res.String(), "your own")
	res, ok = mcpCall(t, app, access, "update_track", map[string]any{"track_id": "notmine", "title": "pwned"})
	assert.False(t, ok)
	assert.Contains(t, res.String(), "your own")
	res, ok = mcpCall(t, app, access, "update_track", map[string]any{"track_id": "mytrack", "genre": "lo-fi"})
	require.True(t, ok, res.String())

	// Every internal call was made as user 100, with that user's token.
	require.NotEmpty(t, stub.calls)
	var playlistPut *mcpAPIRequest
	for _, c := range stub.calls {
		assert.Equal(t, me, c.Query.Get("user_id"), "%s %s", c.Method, c.Path)
		assert.Equal(t, access, c.Token)
		if c.Method == "PUT" && c.Path == "/v1/playlists/mine1" {
			playlistPut = c
		}
		if c.Method == "PUT" && strings.HasPrefix(c.Path, "/v1/tracks/") {
			assert.Equal(t, "Lo-Fi", c.Body.(map[string]any)["genre"])
		}
		assert.False(t, c.Method == "PUT" && c.Path == "/v1/tracks/notmine", "never edits someone else's track")
	}
	require.NotNil(t, playlistPut)
	contents := playlistPut.Body.(map[string]any)["playlist_contents"].([]map[string]any)
	require.Len(t, contents, 2, "drops the dangling entry, keeps t1, adds t9")
	assert.Equal(t, "t1", contents[0]["track_id"])
	assert.Equal(t, "t9", contents[1]["track_id"])

	// A read-only sign-in can't change anything.
	before := len(stub.calls)
	res, ok = mcpCall(t, app, readOnly, "favorite_track", map[string]any{"track_id": "abc12"})
	assert.False(t, ok)
	assert.Contains(t, res.String(), "read-only")
	assert.Equal(t, before, len(stub.calls))
}

func TestMcp_InProcessDispatchUsesTheRealAPI(t *testing.T) {
	// Not stubbed: the write goes through the real /v1 handler and its auth.
	// Without a chain it can't land, but it must get past auth as user 100 and
	// must not be able to act as anyone else.
	app := mcpTestApp(t)
	access, _ := insertTestTokens(t, app, mcpTestClientID, 100, "write", "family-real", time.Hour, time.Hour)
	caller := &mcpCaller{UserID: 100, HashID: trashid.MustEncodeHashID(100), Token: access, CanWrite: true}
	res, err := app.mcp.callAPI(context.Background(), caller, "GET", "/v1/users/"+caller.HashID, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 200, res.Status, string(res.Body))
	assert.Equal(t, "oauthuser", gjson.GetBytes(res.Body, "data.handle").String())

	_, err = app.mcp.callAPI(context.Background(), caller, "GET", "/debug/es", nil, nil)
	assert.Error(t, err, "only /v1 paths")
}

func TestMcp_RateLimitSkip(t *testing.T) {
	app := mcpTestApp(t)
	m := app.mcp
	probe := fiber.New()
	probe.All("/*", func(c *fiber.Ctx) error {
		return c.SendString(fmt.Sprint(m.skipsRateLimit(c)))
	})
	check := func(path, header string) string {
		req := httptest.NewRequest("GET", path, nil)
		if header != "" {
			req.Header.Set(mcpInternalHeader, header)
		}
		res, err := probe.Test(req)
		require.NoError(t, err)
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	assert.Equal(t, "true", check("/mcp", ""))
	assert.Equal(t, "true", check("/mcp/oauth/token", ""))
	assert.Equal(t, "false", check("/v1/tracks", ""))
	assert.Equal(t, "false", check("/v1/tracks", "guess"))
	assert.Equal(t, "false", check("/mcp", "guess"), "a wrong internal header never skips")
	assert.Equal(t, "true", check("/v1/tracks", m.internalSecret))
}

func TestMcp_UploadLinkGuards(t *testing.T) {
	u := newMcpUploader(nil)
	for _, bad := range []string{
		"http://example.com/a.mp3",
		"https://user:pw@example.com/a.mp3",
		"https://127.0.0.1/a.mp3",
		"https://10.0.0.5/a.mp3",
		"https://169.254.169.254/latest/meta-data",
		"https://[::1]/a.mp3",
		"https://localhost/a.mp3",
		"https://metadata.google.internal/a.mp3",
		"https://example.com:8443/a.mp3",
		"file:///etc/passwd",
	} {
		link, err := url.Parse(bad)
		require.NoError(t, err)
		assert.Error(t, u.checkFetchURL(link), bad)
	}
	link, _ := url.Parse("https://cdn.example.com/song.mp3")
	assert.NoError(t, u.checkFetchURL(link))

	for _, ip := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "::1", "fe80::1", "fc00::1", "64:ff9b::a00:1", "2002:a00:1::", "::ffff:10.0.0.1", "255.255.255.255"} {
		assert.False(t, isPublicIP(net.ParseIP(ip)), ip)
	}
	for _, ip := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		assert.True(t, isPublicIP(net.ParseIP(ip)), ip)
	}

	// The dial-time check catches names that resolve to private addresses,
	// and redirects into private space.
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3"))
	}))
	defer local.Close()
	_, _, err := u.download(context.Background(), local.URL+"/a.mp3")
	assert.Error(t, err, "plain http to loopback")
	assert.Contains(t, err.Error(), "https")

	// With loopback allowed (as in the other tests), a redirect from an
	// allowed server into private space is still refused.
	lu := newMcpUploader(nil)
	lu.allowLocal = true
	lu.fetch = lu.newFetchClient()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://169.254.169.254/latest/meta-data", http.StatusFound)
	}))
	defer redirector.Close()
	_, _, err = lu.download(context.Background(), redirector.URL+"/a.mp3")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "public website")

	// The dial-time check holds even when the URL check is skipped, which is
	// what protects against names that resolve to private addresses.
	_, err = u.fetch.Get("https://169.254.169.254/latest/meta-data")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "blocked address")
	_, err = u.fetch.Get("https://10.0.0.1/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "blocked address")
}

// fakeUploadNode is a stand-in upload node: it accepts a file and reports it
// transcoded after `readyAfter` status checks.
type fakeUploadNode struct {
	mu         sync.Mutex
	srv        *httptest.Server
	userIDs    []string
	checks     int
	readyAfter int
	got        []byte
}

func newFakeUploadNode(t *testing.T, readyAfter int) *fakeUploadNode {
	n := &fakeUploadNode{readyAfter: readyAfter}
	n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()
		up := map[string]any{"id": "up1", "status": "busy", "orig_file_cid": "baeorig", "orig_filename": "song.mp3",
			"probe": map[string]any{"format": map[string]any{"duration": "187.5"}}}
		ready := func() {
			up["status"] = "done"
			up["results"] = map[string]string{"320": "baeaudio320"}
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/uploads":
			require.NoError(t, r.ParseMultipartForm(1<<20))
			n.userIDs = append(n.userIDs, r.FormValue("userId"))
			assert.Equal(t, "audio", r.FormValue("template"))
			f, _, err := r.FormFile("files")
			require.NoError(t, err)
			n.got, _ = io.ReadAll(f)
			if n.readyAfter == 0 {
				ready()
			}
			_ = json.NewEncoder(w).Encode([]any{up})
		case r.Method == "GET" && r.URL.Path == "/uploads/up1":
			n.checks++
			if n.checks >= n.readyAfter {
				ready()
			}
			_ = json.NewEncoder(w).Encode(up)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(n.srv.Close)
	return n
}

func TestMcp_UploadAndPublish(t *testing.T) {
	audio := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/notes.txt" {
			w.Header().Set("Content-Type", "text/plain")
		} else {
			w.Header().Set("Content-Type", "audio/mpeg")
		}
		_, _ = w.Write([]byte("ID3-fake-audio"))
	}))
	defer audio.Close()

	node := newFakeUploadNode(t, 0)
	app := mcpTestApp(t, node.srv.URL)
	app.mcp.uploads.allowLocal = true
	app.mcp.uploads.fetch = app.mcp.uploads.newFetchClient()
	app.mcp.uploads.pollEvery = 10 * time.Millisecond
	app.mcp.uploads.tempDir = t.TempDir()
	access, _ := insertTestTokens(t, app, mcpTestClientID, 100, "write", "family-up", time.Hour, time.Hour)

	stub := &mcpStub{reply: func(req *mcpAPIRequest) (int, any) {
		return 200, map[string]any{"track_id": "newtrack", "transaction_hash": "0x1"}
	}}
	stub.install(app.mcp)

	res, ok := mcpCall(t, app, access, "upload_track", map[string]any{"audio_url": audio.URL + "/notes.txt", "title": "x", "genre": "Electronic"})
	assert.False(t, ok)
	assert.Contains(t, res.String(), "audio")

	res, ok = mcpCall(t, app, access, "upload_track", map[string]any{"audio_url": audio.URL + "/song.mp3", "title": "x", "genre": "not a genre"})
	assert.False(t, ok)
	assert.Contains(t, res.String(), "genre")

	res, ok = mcpCall(t, app, access, "upload_track", map[string]any{
		"audio_url": audio.URL + "/song.mp3", "title": "Night Drive", "genre": "electronic", "mood": "upbeat", "tags": "synth,night",
	})
	require.True(t, ok, res.String())
	assert.True(t, res.Get("published").Bool())
	assert.Equal(t, "newtrack", res.Get("track_id").String())
	assert.Equal(t, []string{"100"}, node.userIDs)
	assert.Equal(t, "ID3-fake-audio", string(node.got))

	require.Len(t, stub.calls, 1)
	pub := stub.calls[0]
	assert.Equal(t, "POST", pub.Method)
	assert.Equal(t, "/v1/tracks", pub.Path)
	assert.Equal(t, trashid.MustEncodeHashID(100), pub.Query.Get("user_id"))
	body := pub.Body.(map[string]any)
	assert.Equal(t, "baeaudio320", body["track_cid"])
	assert.Equal(t, "Electronic", body["genre"])
	assert.Equal(t, "Upbeat", body["mood"])
	assert.Equal(t, 187.5, body["duration"])
	assert.Equal(t, "up1", body["audio_upload_id"])

	entries, _ := os.ReadDir(app.mcp.uploads.tempDir)
	assert.Empty(t, entries, "temp file removed")
}

func TestMcp_SlowUploadTicketIsBoundToTheUser(t *testing.T) {
	audio := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3"))
	}))
	defer audio.Close()
	node := newFakeUploadNode(t, 1000)
	app := mcpTestApp(t, node.srv.URL)
	up := app.mcp.uploads
	up.allowLocal = true
	up.fetch = up.newFetchClient()
	up.pollEvery = 5 * time.Millisecond
	up.waitFor = 30 * time.Millisecond
	up.tempDir = t.TempDir()
	mine, _ := insertTestTokens(t, app, mcpTestClientID, 100, "write", "family-a", time.Hour, time.Hour)
	database.Seed(app.pool.Replicas[0], database.FixtureMap{
		"users":  {{"user_id": 200, "handle": "other", "handle_lc": "other", "wallet": "0x00000000000000000000000000000000000000c8"}},
		"grants": {{"user_id": 200, "grantee_address": mcpTestClientID, "is_approved": true}},
	})
	theirs, _ := insertTestTokens(t, app, mcpTestClientID, 200, "write", "family-b", time.Hour, time.Hour)
	stub := &mcpStub{reply: func(req *mcpAPIRequest) (int, any) { return 200, map[string]any{"track_id": "late"} }}
	stub.install(app.mcp)

	res, ok := mcpCall(t, app, mine, "upload_track", map[string]any{"audio_url": audio.URL + "/a.mp3", "title": "Slow", "genre": "Ambient"})
	require.True(t, ok, res.String())
	assert.False(t, res.Get("published").Bool())
	ticket := res.Get("upload_id").String()
	require.NotEmpty(t, ticket)

	node.mu.Lock()
	node.readyAfter = 0
	node.mu.Unlock()

	res, ok = mcpCall(t, app, theirs, "finish_track_upload", map[string]any{"upload_id": ticket, "title": "Stolen", "genre": "Ambient"})
	assert.False(t, ok, "another user can't publish my upload")
	_, ok = mcpCall(t, app, mine, "finish_track_upload", map[string]any{"upload_id": "up1", "title": "Raw id", "genre": "Ambient"})
	assert.False(t, ok, "raw upload ids aren't accepted")
	assert.Empty(t, stub.calls)

	res, ok = mcpCall(t, app, mine, "finish_track_upload", map[string]any{"upload_id": ticket, "title": "Slow", "genre": "Ambient"})
	require.True(t, ok, res.String())
	assert.Equal(t, "late", res.Get("track_id").String())
	require.Len(t, stub.calls, 1)
	assert.Equal(t, trashid.MustEncodeHashID(100), stub.calls[0].Query.Get("user_id"))
}

func TestMcp_Sealer(t *testing.T) {
	s := newMcpSealer("test-signing-secret-that-is-at-least-32-bytes")
	other := newMcpSealer("another-signing-secret-that-is-32-bytes-long")
	v := map[string]string{"a": "secret-code-123"}
	sealed, err := s.seal("code", v, time.Minute)
	require.NoError(t, err)
	assert.NotContains(t, sealed, "secret")
	raw, _ := base64.RawURLEncoding.DecodeString(sealed)
	assert.NotContains(t, string(raw), "secret-code-123", "contents are encrypted")

	var out map[string]string
	require.NoError(t, s.open("code", sealed, &out))
	assert.Equal(t, v, out)
	assert.Error(t, s.open("client", sealed, &out), "wrong purpose")
	assert.Error(t, other.open("code", sealed, &out), "wrong key")
	assert.Error(t, s.open("code", sealed[:len(sealed)-2]+"AA", &out), "tampered")

	expired, _ := s.seal("code", v, -time.Second)
	assert.Error(t, s.open("code", expired, &out))
	forever, _ := s.seal("client", v, 0)
	assert.NoError(t, s.open("client", forever, &out))
}

// The Claude connector directory rejects tools without a title and a
// readOnlyHint or destructiveHint, and needs destructiveHint on every write.
func TestMcp_ToolAnnotationsMeetDirectoryRules(t *testing.T) {
	app := mcpTestApp(t)
	clientID := mcpRegister(t, app, mcpTestClientRedirect)
	access, _ := mcpSignIn(t, app, clientID, "write")

	res, out := mcpRPC(t, app, access, "tools/list", map[string]any{})
	require.Equal(t, 200, res.StatusCode, out.Raw)
	tools := out.Get("result.tools").Array()
	require.NotEmpty(t, tools)
	for _, tool := range tools {
		name := tool.Get("name").String()
		ann := tool.Get("annotations")
		assert.LessOrEqual(t, len(name), 64, name)
		assert.NotEmpty(t, ann.Get("title").String(), "%s has no title", name)
		readOnly := ann.Get("readOnlyHint").Bool()
		destructive := ann.Get("destructiveHint").Bool()
		assert.True(t, readOnly != destructive, "%s must be read-only or destructive, not both or neither", name)
		desc := strings.ToLower(tool.Get("description").String())
		assert.NotContains(t, desc, "ask the user", name)
	}
}
