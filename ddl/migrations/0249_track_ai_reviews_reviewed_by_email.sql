-- Reviewers work in the admin control panel, which signs staff in with their
-- Audius Google account rather than an Audius user, so record who decided by email.
ALTER TABLE track_ai_reviews ADD COLUMN IF NOT EXISTS reviewed_by_email text;
COMMENT ON COLUMN track_ai_reviews.reviewed_by_email IS 'Staff email of the reviewer when the decision was made in the admin control panel.';
