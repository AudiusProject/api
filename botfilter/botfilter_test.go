package botfilter

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestArgs(t *testing.T) {
	asOf := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	since := asOf.AddDate(0, 0, -7)
	args := Args(asOf, since)
	assert.Equal(t, time.Date(2026, time.November, 3, 0, 0, 0, 0, time.UTC), args["botfilterEstablishedBefore"])
	assert.Equal(t, since, args["botfilterEngagedSince"])
	assert.Equal(t, MinEngagers, args["botfilterMinEngagers"])
	assert.Equal(t, MinEstablishedShare, args["botfilterMinEstablishedShare"])
}

func TestSQLUsesAliases(t *testing.T) {
	assert.Contains(t, EngagementSQL("cands"), "JOIN cands c ON c.track_id = s.save_item_id")
	assert.Contains(t, EngagementSQL("cands"), "JOIN cands c ON c.track_id = r.repost_item_id")
	assert.Contains(t, EngagementOKSQL("x"), "x.established_engagers::float8 / x.engagers")
	assert.Equal(t, "COALESCE(o.score, 0) >= 0", OwnerOKSQL("o"))
	assert.Contains(t, CoordinatedSQL("cands"), "JOIN cands c USING (track_id)")
	assert.Contains(t, CoordinatedSQL("cands"), "JOIN cands c ON c.track_id = s.save_item_id")
}
