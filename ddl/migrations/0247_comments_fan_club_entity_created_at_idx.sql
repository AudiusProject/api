-- Supports artist post reads (profile Posts tab, fan club feed, home feed):
--
--   WHERE entity_id = ?
--     AND entity_type = 'FanClub'
--     AND is_delete = false
--   ORDER BY created_at DESC
--
-- Without it these reads scan the whole comments table. FanClub rows are a
-- small share of comments, so the partial index stays small.
CREATE INDEX CONCURRENTLY IF NOT EXISTS comments_fan_club_entity_created_at_idx
    ON public.comments USING btree (entity_id, created_at DESC)
    INCLUDE (comment_id, user_id)
    WHERE entity_type = 'FanClub'
      AND is_delete = false;
