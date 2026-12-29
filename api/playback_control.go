package api

import (
	"encoding/json"
	"errors"
	"time"

	"api.audius.co/api/comms"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
)

const (
	playbackSeenForMs = 120000
	maxPlaybackSeen   = 32
)

type presence struct {
	Name    string `json:"name"`
	Expires int64  `json:"expires"`
}
type command struct {
	ID          string          `json:"id"`
	From        string          `json:"from"`
	Target      string          `json:"target"`
	Version     int64           `json:"version"`
	Action      string          `json:"action"`
	Destination string          `json:"destination,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Expires     int64           `json:"expires"`
	Status      string          `json:"status"`
}
type room struct {
	Devices map[string]presence `json:"devices"`
	Command *command            `json:"command"`
	Recent  map[string]int64    `json:"recent,omitempty"`
	Seen    map[string]int64    `json:"seen,omitempty"`
}
type controlInput struct {
	Start    bool            `json:"start"`
	V        int             `json:"v"`
	Device   string          `json:"device"`
	Name     string          `json:"name"`
	Send     *command        `json:"send"`
	Ack      string          `json:"ack"`
	Status   string          `json:"status"`
	State    json.RawMessage `json:"state"`
	Position int64           `json:"position"`
}

// arrive records a device's poll and reports whether the account's other
// devices should hear about it. A device that polls slowly drops out of
// Devices between polls, so coming back only counts when someone is there to
// see it. Otherwise every idle device would wake the account on every poll.
func (r *room) arrive(device string, now int64) bool {
	if r.Seen == nil {
		r.Seen = map[string]int64{}
	}
	for id, until := range r.Seen {
		if until <= now {
			delete(r.Seen, id)
		}
	}
	_, seen := r.Seen[device]
	if !seen && len(r.Seen) >= maxPlaybackSeen {
		return false
	}
	r.Seen[device] = now + playbackSeenForMs
	if r.Devices[device].Expires > now {
		return false
	}
	if !seen {
		return true
	}
	for id, p := range r.Devices {
		if id != device && p.Expires > now {
			return true
		}
	}
	return false
}

func (r *room) commandState() string {
	if r.Command == nil {
		return ""
	}
	return r.Command.ID + ":" + r.Command.Status
}

func (r *room) update(in controlInput, owner string, version, now int64) (bool, error) {
	if r.Devices == nil {
		r.Devices = map[string]presence{}
	}
	if r.Recent == nil {
		r.Recent = map[string]int64{}
	}
	for id, p := range r.Devices {
		if p.Expires <= now {
			delete(r.Devices, id)
		}
	}
	for id, t := range r.Recent {
		if t <= now {
			delete(r.Recent, id)
		}
	}
	if _, ok := r.Devices[in.Device]; !ok && len(r.Devices) >= 16 {
		return false, fiber.ErrTooManyRequests
	}
	r.Devices[in.Device] = presence{in.Name, now + 15000}
	c := r.Command
	if c != nil && c.Expires <= now {
		r.Command = nil
		c = nil
	}
	if c != nil && c.Status == "pending" && (c.Target != owner || c.Version != version) {
		c.Status = "stale"
	}
	if c != nil && c.Status == "starting" {
		if c.Destination != owner || version != c.Version+1 {
			c.Status = "stale"
		} else if in.Device == owner && in.Ack == c.ID {
			c.Status = "blocked"
			if in.Status == "done" {
				c.Status = "started"
			}
			c.Expires = now + 15000
		} else if in.Send != nil {
			return false, fiber.ErrConflict
		}
		return false, nil
	}
	if s := in.Send; s != nil {
		if s.ID == "" || len(s.ID) > 96 || len(s.Payload) > 16384 || len(s.Destination) > 128 {
			return false, fiber.ErrBadRequest
		}
		if r.Recent[s.ID] != 0 {
			return false, nil
		}
		if len(r.Recent) >= 120 {
			return false, fiber.ErrTooManyRequests
		}
		if (c != nil && c.Status == "pending") || s.Target != owner || s.Version != version || r.Devices[owner].Expires <= now {
			return false, fiber.ErrConflict
		}
		switch s.Action {
		case "transfer":
			if s.Destination == owner || r.Devices[s.Destination].Expires <= now {
				return false, fiber.ErrConflict
			}
		case "play", "pause", "next", "previous", "seekTo", "addToQueue", "playNext", "removeFromQueue", "clearUpcoming", "reorder":
			if in.Device == owner {
				return false, fiber.ErrConflict
			}
		default:
			return false, fiber.ErrBadRequest
		}
		if s.Action != "transfer" {
			s.Destination = ""
		}
		s.From = in.Device
		s.Status = "pending"
		s.Expires = now + 10000
		r.Command = s
		r.Recent[s.ID] = now + 60000
	} else if c != nil && c.Status == "pending" && in.Ack == c.ID && in.Device == owner {
		c.Status = "blocked"
		if in.Status == "done" {
			if c.Action == "transfer" {
				if r.Devices[c.Destination].Expires <= now || in.Position < 0 || in.Position > 864000000 {
					return false, nil
				}
				c.Status = "ready"
				if in.Start {
					c.Status = "starting"
					c.Expires = now + 10000
				}
				return true, nil
			}
			c.Status = "done"
		}
	}
	return false, nil
}

// Serialize polls against the same snapshot row used for legacy PUTs.
// A transfer can only commit after the current owner confirms pause.
func (app *ApiServer) playbackControl(ctx *fiber.Ctx) error {
	ctx.Set("Cache-Control", "no-store")
	var in controlInput
	if len(ctx.Body()) > maxPlaybackStateBytes+20000 || json.Unmarshal(ctx.Body(), &in) != nil || in.V != 1 || in.Device == "" || len(in.Device) > 128 || len(in.Name) > 128 {
		return fiber.ErrBadRequest
	}
	if app.writePool == nil {
		return fiber.ErrServiceUnavailable
	}
	uid := app.getUserId(ctx)
	bg := ctx.Context()
	tx, err := app.writePool.Begin(bg)
	if err != nil {
		return err
	}
	defer tx.Rollback(bg)
	_, err = tx.Exec(bg, "INSERT INTO playback_control(user_id) VALUES($1) ON CONFLICT DO NOTHING", uid)
	if err != nil {
		return err
	}
	var r room
	if err = tx.QueryRow(bg, "SELECT room FROM playback_control WHERE user_id=$1 FOR UPDATE", uid).Scan(&r); err != nil {
		return err
	}
	var owner string
	var version int64
	err = tx.QueryRow(bg, "SELECT device_id,version FROM user_playback_state WHERE user_id=$1 FOR UPDATE", uid).Scan(&owner, &version)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	now := time.Now().UnixMilli()
	arrived := r.arrive(in.Device, now)
	before := r.commandState()
	transfer, err := r.update(in, owner, version, now)
	if err != nil {
		return err
	}
	after := r.commandState()
	if transfer {
		var snapshot map[string]json.RawMessage
		if len(in.State) > maxPlaybackStateBytes || json.Unmarshal(in.State, &snapshot) != nil || snapshot == nil {
			return fiber.ErrBadRequest
		}
		owner = r.Command.Destination
		_, err = tx.Exec(bg, `UPDATE user_playback_state SET device_id=$2,device_name=$3,device_type=NULL,
 state=$5::jsonb || jsonb_build_object('is_playing',false,'position_ms',$4::bigint),version=version+1,updated_at=now()
 WHERE user_id=$1`, uid, owner, r.Devices[owner].Name, in.Position, string(in.State))
		if err != nil {
			return err
		}
		version++
	}
	// The websocket push wakes the user's other devices, so they can wait for
	// it instead of polling fast. Clients that predate it ignore a version they
	// already have.
	if arrived || (after != "" && after != before) {
		_, err = tx.Exec(bg, "SELECT pg_notify($1,json_build_object('user_id',$2::int)::text)", comms.UserPlaybackStateChangedChannel, uid)
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec(bg, "UPDATE playback_control SET room=$2 WHERE user_id=$1", uid, r); err != nil {
		return err
	}
	if err = tx.Commit(bg); err != nil {
		return err
	}
	return ctx.JSON(fiber.Map{"data": fiber.Map{"owner": owner, "version": version, "devices": r.Devices, "command": r.Command, "now": now, "wakes": true}})
}
