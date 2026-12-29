package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"api.audius.co/api/comms"
	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"
)

func TestControlExpiry(t *testing.T) {
	var r room
	_, err := r.update(controlInput{Device: "A"}, "A", 1, 1)
	require.NoError(t, err)
	_, err = r.update(controlInput{Device: "B", Send: &command{ID: "1", Target: "A", Version: 1, Action: "pause"}}, "A", 1, 15002)
	require.ErrorIs(t, err, fiber.ErrConflict)
	require.NotContains(t, r.Devices, "A")
}

func TestPlaybackControlAuth(t *testing.T) {
	app := playbackStateApp(t)
	path := strings.Replace(playbackStatePath(1), "playback-state", "playback-control", 1)
	for _, wallet := range []string{"", playbackWallet2} {
		status, _ := testPutWithWallet(t, app, path, wallet, `{"v":1,"device":"A"}`)
		require.Contains(t, []int{401, 403}, status)
	}
}

func TestPlaybackControlHandoff(t *testing.T) {
	app := playbackStateApp(t)
	pool := app.writePool
	ctx := context.Background()
	statePath := playbackStatePath(1)
	path := strings.Replace(statePath, "playback-state", "playback-control", 1)
	put := func(body string, status int) {
		got, data := testPutWithWallet(t, app, statePath, playbackWallet1, body)
		require.Equal(t, status, got, string(data))
	}
	put(`{"device_id":"A","state":{"queue":[1,2],"is_playing":true}}`, 200)
	send := func(body string) []byte {
		got, data := testPutWithWallet(t, app, path, playbackWallet1, body)
		require.Equal(t, 200, got, string(data))
		return data
	}
	send(`{"v":1,"device":"A"}`)
	req := `{"v":1,"device":"B","send":{"id":"1","action":"transfer","target":"A","destination":"B","version":1}}`
	send(req)
	jsonAssert(t, send(req), map[string]any{"data.command.status": "pending"})
	jsonAssert(t, send(`{"v":1,"device":"B","ack":"1","status":"done"}`), map[string]any{"data.owner": "A"})
	ack := `{"v":1,"device":"A","ack":"1","status":"done","position":92000,"state":{"queue":[1,2,3]}}`
	send(ack)
	jsonAssert(t, send(ack), map[string]any{"data.command.status": "ready", "data.owner": "B", "data.version": 2})
	var paused bool
	var position int
	require.NoError(t, pool.QueryRow(ctx, `SELECT NOT (state->>'is_playing')::bool,(state->>'position_ms')::int FROM user_playback_state WHERE user_id=1`).Scan(&paused, &position))
	require.True(t, paused)
	require.Equal(t, 92000, position)
	put(`{"device_id":"A","expected_version":1,"state":{"is_playing":true}}`, 409)
	put(`{"device_id":"B","expected_version":2,"state":{"is_playing":true}}`, 200)
	put(`{"device_id":"legacy","state":{"is_playing":false}}`, 200)
}

func TestControlRejectsStaleCommands(t *testing.T) {
	var r room
	_, err := r.update(controlInput{Device: "A"}, "A", 2, 1)
	require.NoError(t, err)
	send := controlInput{Device: "B", Send: &command{ID: "pause", Action: "pause", Target: "A", Version: 1}}
	_, err = r.update(send, "A", 2, 2)
	require.ErrorIs(t, err, fiber.ErrConflict)
	send.Send.Version = 2
	_, err = r.update(send, "A", 2, 3)
	require.NoError(t, err)
	_, err = r.update(controlInput{Device: "A", Ack: "pause", Status: "done"}, "A", 3, 4)
	require.NoError(t, err)
	require.Equal(t, "stale", r.Command.Status)
	_, err = r.update(send, "A", 3, 10004)
	require.NoError(t, err)
	require.Nil(t, r.Command)
}

func TestControlStartReceipt(t *testing.T) {
	for _, status := range []string{"done", "blocked"} {
		r := room{Devices: map[string]presence{"B": {Expires: 15000}}, Command: &command{ID: "x", Action: "transfer", Target: "A", Destination: "B", Status: "pending", Version: 1, Expires: 9000}}
		move, err := r.update(controlInput{Device: "A", Ack: "x", Status: "done", Start: true}, "A", 1, 10)
		require.NoError(t, err)
		require.True(t, move)
		r.update(controlInput{Device: "A", Ack: "x", Status: "done"}, "B", 2, 20)
		require.Equal(t, "starting", r.Command.Status)
		r.update(controlInput{Device: "B", Ack: "x", Status: status}, "B", 2, 30)
		require.Equal(t, map[string]string{"done": "started", "blocked": "blocked"}[status], r.Command.Status)
	}
}

func TestControlArrival(t *testing.T) {
	var r room
	poll := func(device string, now int64) bool {
		arrived := r.arrive(device, now)
		_, err := r.update(controlInput{Device: device}, "", 0, now)
		require.NoError(t, err)
		return arrived
	}
	require.True(t, poll("laptop", 1000), "a new device is announced")
	require.False(t, poll("laptop", 7500), "a device still present is not")
	for now := int64(37500); now < 400000; now += 30000 {
		require.False(t, poll("laptop", now), "an idle device alone never wakes the account")
	}
	require.True(t, poll("phone", 425000), "the laptop has dropped out and has to hear about the phone")
	require.True(t, poll("laptop", 425100), "the phone has to hear the laptop is back")
	require.False(t, poll("phone", 425200))
	require.False(t, poll("laptop", 428100))
}

func TestControlArrivalIsBounded(t *testing.T) {
	var r room
	for i := 0; i < maxPlaybackSeen; i++ {
		require.True(t, r.arrive(strings.Repeat("d", i+1), 1000))
	}
	require.False(t, r.arrive("one too many", 1000))
	require.Len(t, r.Seen, maxPlaybackSeen)
	require.True(t, r.arrive("later", 1000+playbackSeenForMs))
	require.Len(t, r.Seen, 1)
}

func TestPlaybackControlWakesOtherDevices(t *testing.T) {
	app := playbackStateApp(t)
	statePath := playbackStatePath(1)
	path := strings.Replace(statePath, "playback-state", "playback-control", 1)
	status, body := testPutWithWallet(t, app, statePath, playbackWallet1, `{"device_id":"A","state":{"is_playing":true}}`)
	require.Equal(t, 200, status, string(body))

	ctx := context.Background()
	conn, err := app.writePool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, "LISTEN "+comms.UserPlaybackStateChangedChannel)
	require.NoError(t, err)

	for _, step := range []struct {
		name  string
		body  string
		wakes bool
	}{
		{"first poll", `{"v":1,"device":"A"}`, true},
		{"next poll", `{"v":1,"device":"A"}`, false},
		{"second device", `{"v":1,"device":"B"}`, true},
		{"command", `{"v":1,"device":"B","send":{"id":"1","action":"pause","target":"A","version":1}}`, true},
		{"poll while pending", `{"v":1,"device":"B"}`, false},
		{"receipt", `{"v":1,"device":"A","ack":"1","status":"done"}`, true},
		{"poll after", `{"v":1,"device":"B"}`, false},
	} {
		status, body := testPutWithWallet(t, app, path, playbackWallet1, step.body)
		require.Equal(t, 200, status, step.name+string(body))
		jsonAssert(t, body, map[string]any{"data.wakes": true})
		wait, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		notification, err := conn.Conn().WaitForNotification(wait)
		cancel()
		if step.wakes {
			require.NoError(t, err, step.name)
			require.JSONEq(t, `{"user_id":1}`, notification.Payload)
		} else {
			require.ErrorIs(t, err, context.DeadlineExceeded, step.name)
		}
	}
}
