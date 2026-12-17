-- name: GetTracks :many
-- MATERIALIZED forces this CTE to compute once per call. Without it the
-- planner inlines and re-evaluates the follows JOIN aggregate_user + sort
-- once per row in the followee_reposts/favorites SubPlans, which dominates
-- runtime for users with many follows.
WITH my_follows AS MATERIALIZED (
  SELECT
    followee_user_id as user_id,
    follower_count
  FROM follows
  JOIN aggregate_user ON followee_user_id = user_id
  WHERE @my_id > 0
    AND follower_user_id = @my_id
    AND follows.is_delete = false
  ORDER BY follower_count DESC
  -- The two consumers (followee_reposts, followee_favorites) both
  -- emit at most 3 rows ordered by follower_count DESC. Caring about
  -- followees ranked >200 by follower_count is wasted work: they're
  -- ~always dominated by the top-200 in social-proof terms.
  LIMIT 200
)
SELECT
  t.track_id,
  description,
  genre,
  'hashid' as id,
  track_cid,
  preview_cid,
  orig_file_cid,
  orig_filename,
  is_original_available,
  mood,
  release_date,
  repost_count,
  save_count as favorite_count,
  -- Note: this comment count is not accurate as it is not contextual to the user or filtered for abuse
  comment_count,
  tags,
  title,
  track_routes.slug as slug,
  duration,
  is_downloadable,
  COALESCE(aggregate_plays.count, 0) as play_count,
  ddex_app,
  pinned_comment_id,
  playlists_containing_track,
  playlists_previously_containing_track,

  (
    SELECT json_build_object(
      'playlist_id', ab.playlist_id,
      'playlist_name', ab.playlist_name,
      'permalink', '/' || ab.handle || '/album/' || ab.slug
    )
    FROM (
      SELECT
        pt.track_id,
        p.playlist_id,
        p.playlist_name,
        u.handle,
        pr.slug
      FROM playlist_tracks pt
      JOIN playlists p ON p.playlist_id = pt.playlist_id
      JOIN users u ON u.user_id = p.playlist_owner_id AND u.is_current = true
      JOIN playlist_routes pr ON pr.playlist_id = p.playlist_id AND pr.is_current = true
      WHERE
        pt.track_id = t.track_id
        AND pt.is_removed = false
        AND p.is_album = true
        AND p.is_delete = false
        AND p.is_current = true
      ORDER BY pt.track_id, p.created_at DESC
      LIMIT 1
    ) ab
  )::jsonb AS album_backlink,

  t.blocknumber,
  create_date,
  t.created_at,
  cover_art_sizes,
  credits_splits,
  isrc,
  license,
  iswc,
  field_visibility,

  (
    SELECT EXISTS (
      SELECT 1
      FROM reposts
      WHERE @my_id > 0
        AND user_id = @my_id
        AND repost_type = 'track'
        AND repost_item_id = t.track_id
        AND is_delete = false
    )
  ) AS has_current_user_reposted,

  (
    SELECT EXISTS (
      SELECT 1
      FROM saves
      WHERE @my_id > 0
        AND user_id = @my_id
        AND save_type = 'track'
        AND save_item_id = t.track_id
        AND is_delete = false
    )
  ) AS has_current_user_saved,

  is_scheduled_release,
  is_unlisted,

  (
    SELECT json_agg(
      json_build_object(
        'user_id', r.user_id::text,
        'repost_item_id', r.repost_item_id::text, -- this is redundant
        'repost_type', 'RepostType.track', -- some sqlalchemy bs
        'created_at', r.created_at -- this is not actually present in python response?
      )
    )
    FROM (
      SELECT mf.user_id, lr.repost_item_id, lr.created_at, mf.follower_count
      FROM my_follows mf
      CROSS JOIN LATERAL (
        SELECT reposts.repost_item_id, reposts.created_at
        FROM reposts
        WHERE reposts.user_id = mf.user_id
          AND reposts.repost_item_id = t.track_id
          AND reposts.repost_type = 'track'
          AND reposts.is_delete = false
        LIMIT 1
      ) lr
      ORDER BY mf.follower_count DESC
      LIMIT 3
    ) r
  )::jsonb as followee_reposts,

  (
    SELECT json_agg(
      json_build_object(
        'user_id', r.user_id::text,
        'favorite_item_id', r.save_item_id::text, -- this is redundant
        'favorite_type', 'SaveType.track', -- some sqlalchemy bs
        'created_at', r.created_at -- this is not actually present in python response?
      )
    )
    FROM (
      SELECT mf.user_id, ls.save_item_id, ls.created_at, mf.follower_count
      FROM my_follows mf
      CROSS JOIN LATERAL (
        SELECT saves.save_item_id, saves.created_at
        FROM saves
        WHERE saves.user_id = mf.user_id
          AND saves.save_item_id = t.track_id
          AND saves.save_type = 'track'
          AND saves.is_delete = false
        LIMIT 1
      ) ls
      ORDER BY mf.follower_count DESC
      LIMIT 3
    ) r
  )::jsonb as followee_favorites,

  (
    SELECT json_build_object(
      'tracks', json_agg(
        json_build_object(
          'has_remix_author_reposted', repost_item_id is not null,
          'has_remix_author_saved', save_item_id is not null,
          'parent_track_id', r.parent_track_id,
          'parent_user_id', r.parent_owner_id
        )
      )
    )
    FROM (
      SELECT
        track_id as parent_track_id,
        owner_id as parent_owner_id,
        repost_item_id,
        save_item_id
      FROM remixes
      JOIN tracks parent_track ON parent_track_id = parent_track.track_id AND child_track_id = t.track_id
      LEFT JOIN reposts ON repost_type = 'track' AND repost_item_id = t.track_id AND reposts.user_id = parent_track.owner_id AND reposts.is_delete = false
      LEFT JOIN saves ON save_type = 'track' AND save_item_id = t.track_id AND saves.user_id = parent_track.owner_id AND saves.is_delete = false
      -- Don't reveal a hidden parent through a public remix.
      WHERE parent_track.is_unlisted = false OR parent_track.owner_id = @my_id
      LIMIT 10
    ) r
  )::jsonb as remix_of,

  stem_of,
  track_segments, -- todo: can we just get rid of this now?
  t.updated_at,
  t.owner_id as user_id,
  t.is_delete,
  cover_art,
  is_available,
  ai_attribution_user_id,
  allowed_api_keys,
  audio_upload_id,
  preview_start_seconds,
  bpm,
  is_custom_bpm,
  musical_key,
  is_custom_musical_key,
  audio_analysis_error_count,
  comments_disabled,
  ddex_release_ids,
  artists,
  resource_contributors,
  indirect_resource_contributors,
  rights_controller,
  copyright_line,
  producer_copyright_line,
  parental_warning_type,
  is_stream_gated,
  stream_conditions,
  is_download_gated,
  download_conditions,
  cover_original_song_title,
  cover_original_artist,
  is_owned_by_user,
  t.access_authorities,
  t.feedback_requested_at,
  (t.feedback_requested_at IS NOT NULL)::bool AS feedback_requested,
  t.is_ai_generated,
  (t.is_ai_generated OR EXISTS (
    SELECT 1 FROM track_ai_reviews air
    WHERE air.track_id = t.track_id AND air.status = 'confirmed'
  ))::bool AS is_ai_labeled,
  EXISTS (
    SELECT 1 FROM track_ai_flags af
    WHERE af.track_id = t.track_id AND af.user_id = @my_id
  )::bool AS has_current_user_flagged_ai,
  vsk.share_key

FROM tracks t
JOIN aggregate_track using (track_id)
LEFT JOIN aggregate_plays on play_item_id = t.track_id
LEFT JOIN track_routes on t.track_id = track_routes.track_id and track_routes.is_current = true
LEFT JOIN track_share_keys sk on sk.track_id = t.track_id
LEFT JOIN track_share_keys vsk on vsk.track_id = t.track_id
  AND (t.owner_id = @viewer_id::int
    OR vsk.share_key = @share_key::text
    OR EXISTS (SELECT 1 FROM track_collaborators tc
               WHERE tc.track_id = t.track_id
                 AND tc.collaborator_user_id = @viewer_id::int
                 AND tc.status IN ('pending', 'accepted')))
WHERE (is_unlisted = false OR t.owner_id = @viewer_id::int
    OR (@include_unlisted::bool = TRUE AND (sk.share_key IS NULL OR sk.share_key = @share_key::text))
    OR EXISTS (SELECT 1 FROM track_collaborators tc
               WHERE tc.track_id = t.track_id
                 AND tc.collaborator_user_id = @viewer_id::int
                 AND tc.status IN ('pending', 'accepted')))
  AND t.track_id = ANY(@ids::int[])
  AND (t.access_authorities IS NULL
    OR (COALESCE(@authed_wallet, '') <> ''
        AND EXISTS (SELECT 1 FROM unnest(t.access_authorities) aa WHERE lower(aa) = lower(@authed_wallet))))
ORDER BY t.track_id
;
