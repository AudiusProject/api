-- Bounded, ephemeral command mailbox and presence per listener.
CREATE TABLE IF NOT EXISTS playback_control (
 user_id integer PRIMARY KEY,
 room jsonb NOT NULL DEFAULT '{}'
);
