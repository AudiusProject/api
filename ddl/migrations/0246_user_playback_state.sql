-- Cross-device playback state ("pick up where you left off").
--
-- One row per user holding the most recent playback snapshot any of their
-- devices published: what was playing, where in the track, the queue, and
-- shuffle/repeat. Another device reads it on launch/foreground so the same
-- track is cued up and ready to resume.
--
-- The snapshot itself is an opaque client-defined JSON object in `state`;
-- the API only validates that it is an object and bounds its size. The
-- columns alongside it are the parts the server reasons about:
--
--   device_id    client-generated stable id of the device that wrote the
--                snapshot, so a reader can tell "this is my own write".
--   device_name  human label for that device ("Chrome on macOS", "iPhone").
--   device_type  coarse platform bucket used for the "playing on ..." icon.
--   version      bumped by the server on every write. Ordering is by server
--                arrival (last write wins) rather than by client clock, so a
--                device with a skewed clock can neither win nor lose unfairly.
--                Readers use it to drop a snapshot they have already applied.
--   updated_at   server time of the write, used to judge staleness.
--
-- Private to the user: only read/written through endpoints that require
-- auth for the user id.

BEGIN;

CREATE TABLE IF NOT EXISTS user_playback_state (
    user_id     INTEGER PRIMARY KEY,
    device_id   TEXT    NOT NULL,
    device_name TEXT,
    device_type TEXT,
    state       JSONB   NOT NULL,
    version     BIGINT  NOT NULL DEFAULT 1,
    updated_at  TIMESTAMP WITHOUT TIME ZONE NOT NULL DEFAULT now()
);

COMMENT ON TABLE user_playback_state IS
    'Latest playback snapshot (track, position, queue, shuffle/repeat) published by any of a user''s devices, for cross-device resume. Last write wins; version increments per write.';

COMMIT;
