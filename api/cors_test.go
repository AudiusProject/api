package api

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Signed-in web clients send signature headers, which makes every request a
// CORS preflight. The preflight response must be cacheable so browsers don't
// pay an extra round trip before each API call.
func TestCorsPreflightIsCacheable(t *testing.T) {
	app := emptyTestApp(t)

	req := httptest.NewRequest("OPTIONS", "/v1/tracks/trending", nil)
	req.Header.Set("Origin", "https://audius.co")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "encoded-data-message,encoded-data-signature")
	res, err := app.Test(req, -1)
	assert.NoError(t, err)

	assert.Equal(t, 204, res.StatusCode)
	assert.Equal(t, "*", res.Header.Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "86400", res.Header.Get("Access-Control-Max-Age"))
}
