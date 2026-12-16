package api

import (
	"errors"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
)

const artistPostsSQL = `
WITH
coin AS (
	SELECT @artistId::integer AS owner_id
),

` + fanClubTextPostCTEsSQL + `

SELECT kind, comment_id, track_id, created_at FROM eligible_comments AS merged
`

func (app *ApiServer) viewerCanRevealArtistPosts(c *fiber.Ctx, artistUserID int32, myID int32) (bool, error) {
	if myID != 0 && myID == artistUserID {
		return true, nil
	}

	var mint string
	err := app.pool.QueryRow(c.Context(), `
		SELECT mint FROM artist_coins WHERE user_id = $1 ORDER BY created_at ASC LIMIT 1
	`, artistUserID).Scan(&mint)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	solWallet, _ := c.Context().Value(SolanaWalletCtxKey).(string)
	return app.viewerCanRevealFanClubText(c.Context(), artistUserID, mint, myID, solWallet)
}

func (app *ApiServer) v1UsersPosts(c *fiber.Ctx) error {
	artistUserID := app.getUserId(c)

	var params GetCommentsParams
	if err := app.ParseAndValidateQueryParams(c, &params); err != nil {
		return err
	}

	myID := app.getMyId(c)

	revealText, err := app.viewerCanRevealArtistPosts(c, artistUserID, myID)
	if err != nil {
		return err
	}

	args := pgx.NamedArgs{
		"myId":                       myID,
		"artistId":                   artistUserID,
		"karmaCommentCountThreshold": karmaCommentCountThreshold,
		"limit":                      params.Limit,
		"offset":                     params.Offset,
	}

	return app.respondWithFanClubFeed(c, artistPostsSQL, args, params, myID, revealText)
}
