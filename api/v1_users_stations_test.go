package api

import (
	"github.com/stretchr/testify/require"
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
