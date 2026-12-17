-- A hidden track's link can carry a share key. Once an artist resets the
-- link, only the newest key opens the track: older links stop working.
-- Tracks with no row here keep today's behavior, where anyone with the
-- track's address can open it.
CREATE TABLE IF NOT EXISTS track_share_keys (
    track_id integer PRIMARY KEY,
    share_key text NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now()
);
COMMENT ON TABLE track_share_keys IS 'Current share key for a hidden track. Written by the api when the artist resets the link. The key is returned only to the owner, collaborators and requests that already carry it.';
