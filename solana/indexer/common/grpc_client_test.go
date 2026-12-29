package common

import (
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestShouldReconnect(t *testing.T) {
	require.True(t, shouldReconnect(status.Error(codes.DataLoss, "stream fell behind")))
	require.True(t, shouldReconnect(status.Error(codes.Unavailable, "unavailable")))
	require.True(t, shouldReconnect(io.EOF))
	require.False(t, shouldReconnect(status.Error(codes.PermissionDenied, "denied")))
	require.False(t, shouldReconnect(errors.New("invalid response")))
}
