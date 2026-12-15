package searchv1

import (
	"testing"

	"github.com/test-go/testify/require"
)

func TestCleanQuery(t *testing.T) {
	for input, want := range map[string]string{
		"  as was  ":                               "as was",
		"@aswascreates":                            "aswascreates",
		"https://audius.co/zugmusic":               "zugmusic",
		"audius.co/skrillex/kliptown-empyrean":     "skrillex kliptown empyrean",
		"https://www.audius.co/skrillex?ref=share": "skrillex",
		"audius.co/":                               "",
		"is audius.co/skrillex real":               "is audius.co/skrillex real",
		"@":                                        "",
	} {
		require.Equal(t, want, cleanQuery(input), input)
	}
	require.False(t, hasQuery("@"))
	require.False(t, hasQuery("   "))
	require.True(t, hasQuery("a"))
}

func TestSquash(t *testing.T) {
	require.Equal(t, "katoonthetrack", squash("Kato On The Track"))
	require.Equal(t, "sckck", squash("S!CK!CK"))
	require.Equal(t, "gunkysuprising", squash("Gunky's Uprising"))
	require.Equal(t, "", squash("!!!"))
}

func TestWithoutFillerWords(t *testing.T) {
	require.Equal(t, "stay justin bieber", withoutFillerWords("stay by justin bieber"))
	require.Equal(t, "run bella renee", withoutFillerWords("run ft. bella renee"))
	// nothing to drop
	require.Equal(t, "", withoutFillerWords("skrillex bangarang"))
	// dropping would leave a single word
	require.Equal(t, "", withoutFillerWords("stand by"))
}

func TestNgramsCoverQuery(t *testing.T) {
	require.True(t, ngramsCoverQuery("stereo sun"))
	require.False(t, ngramsCoverQuery("as was"))
}
