package api

import (
	"errors"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
	"slices"
)

type stationSeed struct {
	Kind string `json:"kind"`
	ID   int32  `json:"id"`
}
type stationLibrary struct {
	Recent []stationSeed `json:"recent"`
	Saved  []stationSeed `json:"saved"`
}

func (l *stationLibrary) apply(action string, seed stationSeed) error {
	if seed.ID <= 0 || (seed.Kind != "track" && seed.Kind != "artist") {
		return fiber.ErrBadRequest
	}
	switch action {
	case "play":
		l.Recent = append([]stationSeed{seed}, slices.DeleteFunc(l.Recent, func(s stationSeed) bool { return s == seed })...)
		l.Recent = l.Recent[:min(len(l.Recent), 30)]
	case "save":
		if !slices.Contains(l.Saved, seed) {
			if len(l.Saved) >= 200 {
				return fiber.NewError(409, "Station library full")
			}
			l.Saved = append([]stationSeed{seed}, l.Saved...)
		}
	case "unsave":
		l.Saved = slices.DeleteFunc(l.Saved, func(s stationSeed) bool { return s == seed })
	default:
		return fiber.ErrBadRequest
	}
	return nil
}

func (app *ApiServer) userStations(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	if app.writePool == nil {
		return fiber.ErrServiceUnavailable
	}
	ctx, id := c.Context(), app.getUserId(c)
	library := stationLibrary{[]stationSeed{}, []stationSeed{}}
	const read = "SELECT library FROM user_stations WHERE user_id=$1"
	if c.Method() == fiber.MethodGet {
		err := app.writePool.QueryRow(ctx, read, id).Scan(&library)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	} else {
		var body struct {
			Action string      `json:"action"`
			Seed   stationSeed `json:"seed"`
		}
		if len(c.Body()) > 1024 || c.BodyParser(&body) != nil {
			return fiber.ErrBadRequest
		}
		err := pgx.BeginFunc(ctx, app.writePool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "INSERT INTO user_stations(user_id) VALUES($1) ON CONFLICT DO NOTHING", id); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, read+" FOR UPDATE", id).Scan(&library); err != nil {
				return err
			}
			if err := library.apply(body.Action, body.Seed); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "UPDATE user_stations SET library=$2 WHERE user_id=$1", id, library)
			return err
		})
		if err != nil {
			return err
		}
	}
	return c.JSON(fiber.Map{"data": library})
}
