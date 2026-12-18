package api

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"html/template"
	"net"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"
)

// The MCP OAuth layer.
//
// MCP clients (Claude, Claude Code, ...) expect an OAuth 2.1 authorization
// server with dynamic client registration. Audius sign-in already issues
// OAuth tokens through audius.co/oauth/auth and /v1/oauth/*, but only to
// developer apps registered on chain. So this layer sits in front of it:
//
//   - Every MCP client registers here (stateless: the client id is a signed
//     record of its name and redirect URIs).
//   - Sign-in shows a short consent page naming the client and where it will
//     send the user back to, then hands off to the normal audius.co sign-in
//     for one Audius-owned developer app (config MCPClientID). For write
//     access, that sign-in creates the user's grant to the app: the one-time
//     approval.
//   - audius.co returns the code to our callback, which wraps it and returns
//     it to the MCP client. The token endpoint unwraps it and redeems it with
//     the client's own PKCE verifier.
//
// The tokens MCP clients end up with are ordinary Audius OAuth tokens for the
// MCP app. The /mcp endpoint only accepts tokens for that app.
//
// The consent page matters: dynamic registration lets anyone register any
// redirect URI, so without it a link could send a user through a familiar
// Audius sign-in and deliver their code to an attacker. See
// https://modelcontextprotocol.io/specification/2025-11-25/basic/security_best_practices#confused-deputy-problem

const (
	mcpSealClient        = "client"
	mcpSealAuthorizeForm = "authorize-form"
	mcpSealUpstreamState = "upstream-state"
	mcpSealCode          = "code"

	mcpAuthorizeFormTTL = 10 * time.Minute
	mcpUpstreamStateTTL = 15 * time.Minute
	mcpCodeTTL          = 5 * time.Minute

	mcpMaxRedirectURIs      = 5
	mcpMaxRedirectURILen    = 512
	mcpMaxClientNameRunes   = 80
	mcpMaxStateLen          = 1024
	mcpMaxCodeChallengeLen  = 128
	mcpMinCodeChallengeLen  = 43
	mcpMaxRegisterBodyBytes = 16 * 1024
)

type mcpClient struct {
	Name         string   `json:"n"`
	RedirectURIs []string `json:"r"`
	IssuedAt     int64    `json:"iat"`
	// Nonce makes every registration a distinct client, so a code issued to
	// one registration can't be redeemed by another with the same details.
	Nonce string `json:"x"`
}

type mcpAuthorizeForm struct {
	ClientDigest  string `json:"c"`
	ClientName    string `json:"cn"`
	RedirectURI   string `json:"r"`
	State         string `json:"s"`
	CodeChallenge string `json:"cc"`
	Scope         string `json:"sc"`
	NonceHash     string `json:"nh"`
}

type mcpUpstreamState struct {
	ClientDigest string `json:"c"`
	RedirectURI  string `json:"r"`
	State        string `json:"s"`
}

type mcpWrappedCode struct {
	AudiusCode   string `json:"a"`
	ClientDigest string `json:"c"`
	RedirectURI  string `json:"r"`
}

func (m *mcpService) callbackURL() string {
	return m.publicURL + "/mcp/oauth/callback"
}

func (m *mcpService) resourceURL() string {
	return m.publicURL + "/mcp"
}

// --- metadata ---

func (m *mcpService) protectedResourceMetadata(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "public, max-age=300")
	return c.JSON(fiber.Map{
		"resource":                 m.resourceURL(),
		"authorization_servers":    []string{m.publicURL},
		"scopes_supported":         []string{"read", "write"},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Audius",
		"resource_documentation":   "https://docs.audius.co",
	})
}

func (m *mcpService) authorizationServerMetadata(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "public, max-age=300")
	return c.JSON(fiber.Map{
		"issuer":                                         m.publicURL,
		"authorization_endpoint":                         m.publicURL + "/mcp/oauth/authorize",
		"token_endpoint":                                 m.publicURL + "/mcp/oauth/token",
		"registration_endpoint":                          m.publicURL + "/mcp/oauth/register",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"scopes_supported":                               []string{"read", "write"},
		"authorization_response_iss_parameter_supported": true,
	})
}

// --- dynamic client registration (RFC 7591) ---

func (m *mcpService) register(c *fiber.Ctx) error {
	if len(c.Body()) > mcpMaxRegisterBodyBytes {
		return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_client_metadata", "Request too large")
	}
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(c.Body(), &req); err != nil {
		return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_client_metadata", "Body must be JSON")
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > mcpMaxRedirectURIs {
		return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_redirect_uri", "Provide between 1 and 5 redirect_uris")
	}
	for _, u := range req.RedirectURIs {
		if err := validateMcpRedirectURI(u); err != "" {
			return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_redirect_uri", err)
		}
	}
	for _, g := range req.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_client_metadata", "Unsupported grant_type")
		}
	}
	for _, r := range req.ResponseTypes {
		if r != "code" {
			return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_client_metadata", "Unsupported response_type")
		}
	}
	// Only public clients: secrets would add nothing, since anyone can register.
	if req.TokenEndpointAuthMethod != "" && req.TokenEndpointAuthMethod != "none" {
		return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_client_metadata", "Only token_endpoint_auth_method none is supported")
	}

	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return mcpOAuthError(c, fiber.StatusInternalServerError, "server_error", "Could not register client")
	}
	client := mcpClient{
		Name:         sanitizeMcpClientName(req.ClientName),
		RedirectURIs: req.RedirectURIs,
		IssuedAt:     time.Now().Unix(),
		Nonce:        base64.RawURLEncoding.EncodeToString(nonce),
	}
	clientID, err := m.sealer.seal(mcpSealClient, client, 0)
	if err != nil {
		return mcpOAuthError(c, fiber.StatusInternalServerError, "server_error", "Could not register client")
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{
		"client_id":                  clientID,
		"client_id_issued_at":        client.IssuedAt,
		"client_name":                client.Name,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// validateMcpRedirectURI returns a message when u is not an acceptable
// redirect URI, or "" when it is.
func validateMcpRedirectURI(u string) string {
	if len(u) == 0 || len(u) > mcpMaxRedirectURILen {
		return "redirect_uri must be between 1 and 512 characters"
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme == "" {
		return "redirect_uri must be an absolute URI"
	}
	if parsed.Fragment != "" || strings.Contains(u, "#") {
		return "redirect_uri must not contain a fragment"
	}
	if parsed.User != nil {
		return "redirect_uri must not contain credentials"
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "https":
		if parsed.Hostname() == "" {
			return "redirect_uri must have a host"
		}
	case "http":
		// Plain http only for apps listening on this machine (RFC 8252 7.3).
		if !isLoopbackHost(parsed.Hostname()) {
			return "http redirect_uris must use localhost, 127.0.0.1 or [::1]"
		}
	case "javascript", "data", "file", "vbscript", "blob", "about", "ftp", "ws", "wss":
		return "redirect_uri scheme is not allowed"
	default:
		// Private-use schemes for native apps (RFC 8252 7.1), e.g. com.example.app:/cb
		for _, r := range scheme {
			if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '.' && r != '+' && r != '-' {
				return "redirect_uri scheme is not allowed"
			}
		}
	}
	return ""
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func sanitizeMcpClientName(name string) string {
	var b strings.Builder
	n := 0
	for _, r := range strings.TrimSpace(name) {
		if n >= mcpMaxClientNameRunes {
			break
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "An app"
	}
	return out
}

// redirectDisplay is what the consent page shows as the place the user will
// be sent back to.
func redirectDisplay(u string) string {
	parsed, err := url.Parse(u)
	if err != nil {
		return u
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		return parsed.Host
	default:
		return parsed.Scheme + ":"
	}
}

func (m *mcpService) openClient(clientID string) (*mcpClient, bool) {
	var client mcpClient
	if err := m.sealer.open(mcpSealClient, clientID, &client); err != nil {
		return nil, false
	}
	return &client, true
}

func (cl *mcpClient) hasRedirectURI(u string) bool {
	for _, r := range cl.RedirectURIs {
		if r == u {
			return true
		}
	}
	return false
}

// --- authorization endpoint ---

var mcpConsentTemplate = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Connect to Audius</title>
<style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Helvetica,Arial,sans-serif;background:#f6f5f7;color:#1f1d24;margin:0;display:flex;min-height:100vh;align-items:center;justify-content:center}
main{background:#fff;border-radius:16px;box-shadow:0 2px 12px rgba(0,0,0,.08);max-width:420px;width:100%;margin:16px;padding:32px}
h1{font-size:20px;margin:0 0 16px}
p{line-height:1.5;margin:0 0 12px}
.where{background:#f6f5f7;border-radius:8px;padding:8px 12px;font-family:ui-monospace,Menlo,monospace;word-break:break-all}
.muted{color:#6d6a73;font-size:14px}
.actions{display:flex;gap:12px;margin-top:24px}
button{flex:1;border:0;border-radius:8px;padding:12px;font-size:16px;cursor:pointer}
.go{background:#7e1bcc;color:#fff}.no{background:#e7e6ea;color:#1f1d24}
</style></head>
<body><main>
<h1>Connect {{.ClientName}} to Audius</h1>
<p><strong>{{.ClientName}}</strong> wants to use your Audius account{{if .Write}}, including uploading tracks, creating playlists, and favoriting or reposting for you{{else}} to read your library{{end}}.</p>
<p>After you sign in, Audius will send you back to:</p>
<p class="where">{{.Where}}</p>
<p class="muted">Only continue if you started this from {{.ClientName}} just now. You can remove access at any time in your Audius settings.</p>
<form method="post" action="{{.Action}}">
<input type="hidden" name="request" value="{{.Request}}">
<div class="actions">
<button class="no" type="submit" name="decision" value="deny">Cancel</button>
<button class="go" type="submit" name="decision" value="approve">Continue to Audius</button>
</div>
</form>
</main></body></html>`))

func (m *mcpService) setConsentPageHeaders(c *fiber.Ctx) {
	c.Set(fiber.HeaderCacheControl, "no-store")
	c.Set(fiber.HeaderXFrameOptions, "DENY")
	// "same-origin", not "no-referrer": with no-referrer, browsers send
	// "Origin: null" on the consent form's own POST, which the Origin check
	// below then rejected. same-origin still sends nothing cross-site.
	c.Set(fiber.HeaderReferrerPolicy, "same-origin")
	c.Set(fiber.HeaderXContentTypeOptions, "nosniff")
	c.Set(fiber.HeaderContentSecurityPolicy, "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
}

func (m *mcpService) consentCookieName() string {
	if strings.HasPrefix(m.publicURL, "https://") {
		return "__Host-mcp_consent"
	}
	return "mcp_consent"
}

func (m *mcpService) authorizeGet(c *fiber.Ctx) error {
	m.setConsentPageHeaders(c)

	clientID := c.Query("client_id")
	client, ok := m.openClient(clientID)
	if !ok {
		// Never redirect to an unverified redirect_uri.
		return c.Status(fiber.StatusBadRequest).SendString("Unknown client. Ask the app to connect to Audius again.")
	}
	redirectURI := c.Query("redirect_uri")
	if redirectURI == "" && len(client.RedirectURIs) == 1 {
		redirectURI = client.RedirectURIs[0]
	}
	if !client.hasRedirectURI(redirectURI) {
		return c.Status(fiber.StatusBadRequest).SendString("redirect_uri does not match the registered client.")
	}

	// From here on errors go back to the (verified) client redirect.
	state := c.Query("state")
	if len(state) > mcpMaxStateLen {
		return c.Status(fiber.StatusBadRequest).SendString("state is too long.")
	}
	fail := func(code, desc string) error {
		return c.Redirect(mcpRedirectWithParams(redirectURI, map[string]string{
			"error": code, "error_description": desc, "state": state, "iss": m.publicURL,
		}), fiber.StatusFound)
	}
	if c.Query("response_type") != "code" {
		return fail("unsupported_response_type", "response_type must be code")
	}
	challenge := c.Query("code_challenge")
	if c.Query("code_challenge_method") != "S256" || !isValidCodeChallenge(challenge) {
		return fail("invalid_request", "PKCE with code_challenge_method S256 is required")
	}
	if res := c.Query("resource"); res != "" && !m.isOurResource(res) {
		return fail("invalid_target", "Unknown resource")
	}
	scope := mcpScopeFromRequest(c.Query("scope"))

	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return c.Status(fiber.StatusInternalServerError).SendString("Something went wrong. Try again.")
	}
	nonceStr := base64.RawURLEncoding.EncodeToString(nonce)
	form := mcpAuthorizeForm{
		ClientDigest:  m.sealer.digest(mcpSealClient, clientID),
		ClientName:    client.Name,
		RedirectURI:   redirectURI,
		State:         state,
		CodeChallenge: challenge,
		Scope:         scope,
		NonceHash:     hashString(nonceStr),
	}
	sealedForm, err := m.sealer.seal(mcpSealAuthorizeForm, form, mcpAuthorizeFormTTL)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).SendString("Something went wrong. Try again.")
	}

	c.Cookie(&fiber.Cookie{
		Name:     m.consentCookieName(),
		Value:    nonceStr,
		Path:     "/",
		MaxAge:   int(mcpAuthorizeFormTTL.Seconds()),
		Secure:   strings.HasPrefix(m.publicURL, "https://"),
		HTTPOnly: true,
		SameSite: fiber.CookieSameSiteStrictMode,
	})

	var page strings.Builder
	if err := mcpConsentTemplate.Execute(&page, map[string]any{
		"ClientName": client.Name,
		"Where":      redirectDisplay(redirectURI),
		"Write":      scope == "write",
		"Action":     m.publicURL + "/mcp/oauth/authorize",
		"Request":    sealedForm,
	}); err != nil {
		return c.Status(fiber.StatusInternalServerError).SendString("Something went wrong. Try again.")
	}
	c.Type("html", "utf-8")
	return c.SendString(page.String())
}

func (m *mcpService) authorizePost(c *fiber.Ctx) error {
	m.setConsentPageHeaders(c)

	// The form only ever posts from our own page. Refuse anything a browser
	// says came from another site. "Origin: null" is not refused here: some
	// browsers send it for privacy, and a sandboxed frame elsewhere would
	// also be caught by Sec-Fetch-Site below.
	origin := c.Get(fiber.HeaderOrigin)
	fetchSite := c.Get("Sec-Fetch-Site")
	if (origin != "" && origin != "null" && origin != m.publicOrigin()) ||
		fetchSite == "cross-site" || fetchSite == "same-site" {
		return c.Status(fiber.StatusForbidden).SendString("Request blocked.")
	}
	var form mcpAuthorizeForm
	if err := m.sealer.open(mcpSealAuthorizeForm, c.FormValue("request"), &form); err != nil {
		return c.Status(fiber.StatusBadRequest).SendString("This sign-in link expired. Go back to the app and connect again.")
	}

	// Then require positive proof that the post came from our consent page.
	// Any one is enough: the browser names our origin, the browser says the
	// request is same-origin, or it returns the consent cookie set for this
	// exact form. In-app browsers on phones often drop or isolate the cookie,
	// so the cookie alone can't be the only proof.
	cookie := c.Cookies(m.consentCookieName())
	cookieOK := cookie != "" && subtle.ConstantTimeCompare([]byte(hashString(cookie)), []byte(form.NonceHash)) == 1
	if !cookieOK && origin != m.publicOrigin() && fetchSite != "same-origin" {
		m.logger.Info("mcp consent post not confirmed",
			zap.String("origin", origin),
			zap.String("sec_fetch_site", fetchSite),
			zap.Bool("has_cookie", cookie != ""),
			zap.String("user_agent", c.Get(fiber.HeaderUserAgent)))
		return c.Status(fiber.StatusForbidden).SendString("This sign-in can't be confirmed from here. Go back to the app and connect again.")
	}
	c.ClearCookie(m.consentCookieName())

	if c.FormValue("decision") != "approve" {
		return c.Redirect(mcpRedirectWithParams(form.RedirectURI, map[string]string{
			"error": "access_denied", "error_description": "The user cancelled", "state": form.State, "iss": m.publicURL,
		}), fiber.StatusFound)
	}

	upstream, err := m.sealer.seal(mcpSealUpstreamState, mcpUpstreamState{
		ClientDigest: form.ClientDigest,
		RedirectURI:  form.RedirectURI,
		State:        form.State,
	}, mcpUpstreamStateTTL)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).SendString("Something went wrong. Try again.")
	}

	q := url.Values{}
	q.Set("client_id", strings.TrimPrefix(m.clientID, "0x"))
	q.Set("redirect_uri", m.callbackURL())
	q.Set("response_type", "code")
	q.Set("response_mode", "query")
	q.Set("display", "fullScreen")
	q.Set("scope", form.Scope)
	q.Set("code_challenge", form.CodeChallenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", upstream)
	return c.Redirect(m.audiusAppURL+"/oauth/auth?"+q.Encode(), fiber.StatusFound)
}

// --- callback from audius.co ---

func (m *mcpService) callback(c *fiber.Ctx) error {
	m.setConsentPageHeaders(c)

	var st mcpUpstreamState
	if err := m.sealer.open(mcpSealUpstreamState, c.Query("state"), &st); err != nil {
		return c.Status(fiber.StatusBadRequest).SendString("This sign-in expired. Go back to the app and connect again.")
	}
	if errCode := c.Query("error"); errCode != "" {
		switch errCode {
		case "access_denied", "invalid_scope", "server_error", "temporarily_unavailable":
		default:
			errCode = "access_denied"
		}
		return c.Redirect(mcpRedirectWithParams(st.RedirectURI, map[string]string{
			"error": errCode, "state": st.State, "iss": m.publicURL,
		}), fiber.StatusFound)
	}
	code := c.Query("code")
	if code == "" || len(code) > 512 {
		return c.Redirect(mcpRedirectWithParams(st.RedirectURI, map[string]string{
			"error": "server_error", "state": st.State, "iss": m.publicURL,
		}), fiber.StatusFound)
	}
	wrapped, err := m.sealer.seal(mcpSealCode, mcpWrappedCode{
		AudiusCode:   code,
		ClientDigest: st.ClientDigest,
		RedirectURI:  st.RedirectURI,
	}, mcpCodeTTL)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).SendString("Something went wrong. Try again.")
	}
	return c.Redirect(mcpRedirectWithParams(st.RedirectURI, map[string]string{
		"code": wrapped, "state": st.State, "iss": m.publicURL,
	}), fiber.StatusFound)
}

// --- token endpoint ---

func (m *mcpService) token(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	c.Set(fiber.HeaderPragma, "no-cache")

	grantType := c.FormValue("grant_type")
	clientID := c.FormValue("client_id")
	if _, ok := m.openClient(clientID); !ok {
		return mcpOAuthError(c, fiber.StatusUnauthorized, "invalid_client", "Unknown client")
	}
	if res := c.FormValue("resource"); res != "" && !m.isOurResource(res) {
		return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_target", "Unknown resource")
	}

	switch grantType {
	case "authorization_code":
		var wc mcpWrappedCode
		if err := m.sealer.open(mcpSealCode, c.FormValue("code"), &wc); err != nil {
			return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_grant", "Authorization code is invalid or expired")
		}
		if subtle.ConstantTimeCompare([]byte(wc.ClientDigest), []byte(m.sealer.digest(mcpSealClient, clientID))) != 1 {
			return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_grant", "Authorization code was issued to another client")
		}
		if c.FormValue("redirect_uri") != wc.RedirectURI {
			return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
		}
		verifier := c.FormValue("code_verifier")
		if verifier == "" {
			return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_request", "code_verifier is required")
		}
		// Redeem the audius.co code for the MCP app. The code was bound to the
		// client's own code_challenge, so only the client's verifier works.
		return m.app.oauthTokenAuthorizationCode(c, &oauthTokenBody{
			GrantType:    "authorization_code",
			Code:         wc.AudiusCode,
			CodeVerifier: verifier,
			ClientID:     m.clientID,
			RedirectURI:  m.callbackURL(),
		})
	case "refresh_token":
		refresh := c.FormValue("refresh_token")
		if refresh == "" {
			return mcpOAuthError(c, fiber.StatusBadRequest, "invalid_request", "refresh_token is required")
		}
		// Only refresh tokens issued to the MCP app are accepted.
		return m.app.oauthTokenRefreshToken(c, &oauthTokenBody{
			GrantType:    "refresh_token",
			RefreshToken: refresh,
			ClientID:     m.clientID,
		})
	default:
		return mcpOAuthError(c, fiber.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
	}
}

// --- helpers ---

func mcpOAuthError(c *fiber.Ctx, status int, code, description string) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Status(status).JSON(fiber.Map{"error": code, "error_description": description})
}

func mcpRedirectWithParams(base string, params map[string]string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (m *mcpService) publicOrigin() string {
	u, err := url.Parse(m.publicURL)
	if err != nil {
		return m.publicURL
	}
	return u.Scheme + "://" + u.Host
}

func (m *mcpService) isOurResource(res string) bool {
	res = strings.TrimSuffix(res, "/")
	return res == m.resourceURL() || res == m.publicURL
}

// mcpScopeFromRequest maps the requested scope to an Audius scope. Clients
// that don't ask for anything get write, since most tools need it.
func mcpScopeFromRequest(scope string) string {
	fields := strings.Fields(scope)
	if len(fields) == 0 {
		return "write"
	}
	for _, f := range fields {
		if f == "write" {
			return "write"
		}
	}
	for _, f := range fields {
		if f == "read" {
			return "read"
		}
	}
	return "write"
}

func isValidCodeChallenge(s string) bool {
	if len(s) < mcpMinCodeChallengeLen || len(s) > mcpMaxCodeChallengeLen {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z') && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
