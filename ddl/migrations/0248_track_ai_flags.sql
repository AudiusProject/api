-- AI-generated tracks stay up and playable, carry a label, and stay out of
-- trending. Artists can mark their own tracks; listeners can flag others.

-- The artist marked the track as AI-generated at upload or edit.
-- The indexer (go-openaudio pkg/etl) writes it from track metadata.
ALTER TABLE tracks ADD COLUMN IF NOT EXISTS is_ai_generated boolean NOT NULL DEFAULT false;

-- One "Flag as AI" per listener per track. Written directly by the api.
CREATE TABLE IF NOT EXISTS track_ai_flags (
    track_id integer NOT NULL,
    user_id integer NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    PRIMARY KEY (track_id, user_id)
);
COMMENT ON TABLE track_ai_flags IS 'Listener reports that a track is AI-generated, one per account per track. Only flags from established accounts count toward review.';

CREATE INDEX IF NOT EXISTS track_ai_flags_created_at_idx ON track_ai_flags (created_at);

-- Tracks that crossed the flag threshold, and what a reviewer decided.
CREATE TABLE IF NOT EXISTS track_ai_reviews (
    track_id integer PRIMARY KEY,
    status text NOT NULL DEFAULT 'pending',
    queued_at timestamp with time zone NOT NULL DEFAULT now(),
    reviewed_by integer,
    reviewed_at timestamp with time zone,
    appealed_at timestamp with time zone,
    CONSTRAINT track_ai_reviews_status_check CHECK (status IN ('pending', 'confirmed', 'dismissed'))
);
COMMENT ON TABLE track_ai_reviews IS 'AI review queue. pending: waiting for a reviewer (kept out of trending). confirmed: labeled AI-generated. dismissed: flags overturned. appealed_at: the artist asked for a second look at a confirmed track.';

CREATE INDEX IF NOT EXISTS track_ai_reviews_status_idx ON track_ai_reviews (status, queued_at);
