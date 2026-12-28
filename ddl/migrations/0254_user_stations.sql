-- Private station references only. Updates serialize on the listener's row.
CREATE TABLE IF NOT EXISTS user_stations (
  user_id integer PRIMARY KEY,
  library jsonb NOT NULL DEFAULT '{"recent":[],"saved":[]}'::jsonb
);
