package api

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"api.audius.co/trashid"
	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedOAuthAppWithSecret registers an api_secret for the OAuth test client so
// that getApiSigner resolves the request through getSignerFromOAuthToken (the
// path used for writes by apps whose secret is stored on the API server).
func seedOAuthAppWithSecret(t *testing.T, app *ApiServer) string {
	t.Helper()
	clientID := seedOAuthTestData(t, app)
	const apiSecret = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	ensureApiKeysTables(t, app, context.Background())
	_, err := app.writePool.Exec(context.Background(), `
		INSERT INTO api_keys (api_key, api_secret, rps, rpm)
		VALUES ($1, $2, 10, 500000)
		ON CONFLICT (api_key) DO UPDATE SET api_secret = EXCLUDED.api_secret
	`, clientID, apiSecret)
	require.NoError(t, err)
	return clientID
}

// An OAuth access token issued to user 100 must not be usable to act as a
// different user by passing ?user_id=<other>, even when the developer app's
// api_secret is stored server-side (so a signer can be built). Before the fix,
// getSignerFromOAuthToken marked the request as OAuth-authed without checking
// the token's user against myId, which skipped the isAuthorizedRequest check.
func TestAuthMiddleware_OAuthSigner_UserIDMismatch(t *testing.T) {
	app := emptyTestApp(t)
	clientID := seedOAuthAppWithSecret(t, app)
	accessToken, _ := insertTestTokens(t, app, clientID, 100, "write", "family-signer-mismatch", time.Hour, 30*24*time.Hour)

	reached := false
	testApp := fiber.New()
	// Mirror the production order: the rate limiter calls getApiSigner before
	// resolveMyIdMiddleware runs.
	testApp.Use(func(c *fiber.Ctx) error {
		_, _ = app.getApiSigner(c)
		return c.Next()
	})
	testApp.Use(app.resolveMyIdMiddleware)
	testApp.Use(app.authMiddleware)
	testApp.Post("/test", app.requireAuthMiddleware, app.requireWriteScope, func(c *fiber.Ctx) error {
		reached = true
		return c.SendStatus(200)
	})

	req := httptest.NewRequest("POST", "/test?user_id="+trashid.MustEncodeHashID(200), nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	res, err := testApp.Test(req, -1)
	require.NoError(t, err)
	assert.Equal(t, 403, res.StatusCode)
	assert.False(t, reached, "write handler must not run for another user's id")

	// The handler-level signer lookup must also refuse the mismatched user.
	ctxApp := fiber.New()
	ctxApp.Use(app.resolveMyIdMiddleware)
	var signerNil bool
	ctxApp.Post("/s", func(c *fiber.Ctx) error {
		s, _ := app.getApiSigner(c)
		signerNil = s == nil
		return c.SendStatus(200)
	})
	req = httptest.NewRequest("POST", "/s?user_id="+trashid.MustEncodeHashID(200), nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	_, err = ctxApp.Test(req, -1)
	require.NoError(t, err)
	assert.True(t, signerNil)
}

// The token's own user still works on the signer path.
func TestAuthMiddleware_OAuthSigner_SameUser(t *testing.T) {
	app := emptyTestApp(t)
	clientID := seedOAuthAppWithSecret(t, app)
	accessToken, _ := insertTestTokens(t, app, clientID, 100, "write", "family-signer-same", time.Hour, 30*24*time.Hour)

	var authedWallet string
	testApp := fiber.New()
	testApp.Use(func(c *fiber.Ctx) error {
		_, _ = app.getApiSigner(c)
		return c.Next()
	})
	testApp.Use(app.resolveMyIdMiddleware)
	testApp.Use(app.authMiddleware)
	testApp.Post("/test", app.requireAuthMiddleware, app.requireWriteScope, func(c *fiber.Ctx) error {
		authedWallet, _ = c.Locals("authedWallet").(string)
		return c.SendStatus(200)
	})

	req := httptest.NewRequest("POST", "/test?user_id="+trashid.MustEncodeHashID(100), nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	res, err := testApp.Test(req, -1)
	require.NoError(t, err)
	assert.Equal(t, 200, res.StatusCode)
	assert.Equal(t, clientID, authedWallet)
}
