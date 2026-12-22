-- How far into the track, in seconds, the listener was when they favorited it.
-- NULL when the track wasn't playing, and for every favorite made before this.
-- The indexer (go-openaudio pkg/etl) writes it from the favorite's metadata.
ALTER TABLE saves ADD COLUMN IF NOT EXISTS track_timestamp_s integer;

-- Serves /v1/tracks/:trackId/favorites/moments. No existing row has a
-- timestamp, so the partial index starts empty.
CREATE INDEX CONCURRENTLY IF NOT EXISTS saves_track_timestamp_idx
    ON public.saves USING btree (save_item_id, track_timestamp_s)
    INCLUDE (user_id)
    WHERE save_type = 'track'
      AND is_current = true
      AND is_delete = false
      AND track_timestamp_s IS NOT NULL;
