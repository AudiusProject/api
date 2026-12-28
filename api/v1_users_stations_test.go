package api

import (
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestStationLibrary(t *testing.T) {
	l := stationLibrary{}
	a, b := stationSeed{"artist", 1}, stationSeed{"track", 1}
	for _, s := range []stationSeed{a, b, a} {
		require.NoError(t, l.apply("play", s))
		require.NoError(t, l.apply("save", s))
	}
	require.Equal(t, []stationSeed{a, b}, l.Recent)
	require.Equal(t, []stationSeed{b, a}, l.Saved)
	require.NoError(t, l.apply("unsave", a))
	require.Equal(t, []stationSeed{b}, l.Saved)
	require.Error(t, l.apply("play", stationSeed{"artist", 0}))
	for i := int32(2); i < 55; i++ {
		require.NoError(t, l.apply("play", stationSeed{"track", i}))
	}
	require.Len(t, l.Recent, 30)
}

func TestUserStationsPrivate(t *testing.T) {
	app := playbackStateApp(t)
	path := strings.Replace(playbackStatePath(1), "playback-state", "stations", 1)
	for _, action := range []string{"play", "save", "play"} {
		status, _ := testPutWithWallet(t, app, path, playbackWallet1, `{"action":"`+action+`","seed":{"kind":"artist","id":7}}`)
		require.Equal(t, 200, status)
	}
	status, body := testGetWithWallet(t, app, path, playbackWallet1)
	require.Equal(t, 200, status)
	require.JSONEq(t, `{"data":{"recent":[{"kind":"artist","id":7}],"saved":[{"kind":"artist","id":7}]}}`, string(body))
	status, _ = testGetWithWallet(t, app, path, playbackWallet2)
	require.NotEqual(t, 200, status)
	status, body = testGetWithWallet(t, app, strings.Replace(playbackStatePath(2), "playback-state", "stations", 1), playbackWallet2)
	require.Equal(t, 200, status)
	require.JSONEq(t, `{"data":{"recent":[],"saved":[]}}`, string(body))
}
