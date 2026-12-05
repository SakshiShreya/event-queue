package redis

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"queue-app/internal/store"

	goredis "github.com/redis/go-redis/v9"
)

type Store struct {
	client *goredis.Client
}

func New(client *goredis.Client) *Store {
	return &Store{client: client}
}

func statusKey(roomID string) string       { return "room:" + roomID + ":status" }
func nextNumberKey(roomID string) string   { return "room:" + roomID + ":next_number" }
func rateKey(roomID string) string         { return "room:" + roomID + ":rate" }
func admittedUpToKey(roomID string) string { return "room:" + roomID + ":admitted_up_to" }
func admitterLockKey(roomID string) string { return "room:" + roomID + ":admitter_lock" }

// nextNumberScript runs atomically inside Redis.
// KEYS[1] = status key, KEYS[2] = next_number key.
// Returns -1 if the room doesn't exist, -2 if it is closed,
// otherwise the new ticket number.
var nextNumberScript = goredis.NewScript(`
local status = redis.call('GET', KEYS[1])
if not status then
	return -1
end
if status == 'closed' then
	return -2
end
return redis.call('INCR', KEYS[2])
`)

// KEYS: [1] is statusKey, [2] is nextNumberKey, [3] is admittedUpToKey
// ARGV: [1] is n, which you pass from Go
// Returns: -1 if the room doesn't exist, which maps to ErrNotFound. -2 if the room is paused or closed,
// which maps to ErrRoomNotOpen. Otherwise the new admitted_up_to
var admitScript = goredis.NewScript(`
local status = redis.call('GET', KEYS[1])
if not status then
	return -1
end
if status ~= 'open' then
	return -2
end

local n = tonumber(ARGV[1])
local nextNumber = tonumber(redis.call('GET', KEYS[2]) or '0')
local admitted = tonumber(redis.call('GET', KEYS[3]) or '0')

local newAdmitted = math.max(admitted, math.min(admitted + n, nextNumber))
redis.call('SET', KEYS[3], newAdmitted)
return newAdmitted
`)

// KEYS[1] is admitterLockKey
// ARGV[1] is owner, [2] is ttl
var renewScript = goredis.NewScript(`
local currentOwner = redis.call('GET', KEYS[1])
if currentOwner ~= ARGV[1] then
	return 0
end
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return 1
`)

var releaseScript = goredis.NewScript(`
local currentOwner = redis.call('GET', KEYS[1])
if currentOwner ~= ARGV[1] then
	return 0
end
redis.call('DEL', KEYS[1])
return 1
`)

func (s *Store) Hydrate(ctx context.Context, room store.Room) (bool, error) {
	n, err := s.client.Exists(ctx, statusKey(room.ID)).Result()
	if err != nil {
		return false, fmt.Errorf("check room %q exists: %w", room.ID, err)
	}
	if n > 0 {
		return false, nil // already in Redis, don't overwrite
	}

	if err := s.client.SetNX(ctx, nextNumberKey(room.ID), room.NextNumber, 0).Err(); err != nil {
		return false, fmt.Errorf("hydrate next_number for room %q: %w", room.ID, err)
	}
	if err := s.client.SetNX(ctx, admittedUpToKey(room.ID), room.AdmittedUpTo, 0).Err(); err != nil {
		return false, fmt.Errorf("hydrate admitted_up_to for room %q: %w", room.ID, err)
	}
	if err := s.client.SetNX(ctx, rateKey(room.ID), room.AdmitRatePerMin, 0).Err(); err != nil {
		return false, fmt.Errorf("hydrate rate for room %q: %w", room.ID, err)
	}
	if err := s.client.SetNX(ctx, statusKey(room.ID), string(room.Status), 0).Err(); err != nil {
		return false, fmt.Errorf("hydrate status for room %q, %w", room.ID, err)
	}

	return true, nil
}

func (s *Store) NextNumber(ctx context.Context, roomID string) (int64, error) {
	n, err := nextNumberScript.Run(ctx, s.client,
		[]string{statusKey(roomID), nextNumberKey(roomID)}).Int64()
	if err != nil {
		return 0, fmt.Errorf("next number for room %q: %w", roomID, err)
	}

	switch n {
	case -1:
		return 0, store.ErrNotFound
	case -2:
		return 0, store.ErrRoomClosed
	}
	return n, nil
}

func (s *Store) Snapshot(ctx context.Context, roomID string) (store.RoomState, error) {
	vals, err := s.client.MGet(ctx,
		statusKey(roomID),
		rateKey(roomID),
		nextNumberKey(roomID),
		admittedUpToKey(roomID),
	).Result()
	if err != nil {
		return store.RoomState{}, fmt.Errorf("snapshot for room %q: %w", roomID, err)
	}

	// vals[0] is the status; a missing status key means the room doesn't exist
	statusStr, ok := vals[0].(string)
	if !ok {
		return store.RoomState{}, store.ErrNotFound
	}
	status := store.Status(statusStr)
	switch status {
	case store.StatusOpen, store.StatusPaused, store.StatusClosed:
	default:
		return store.RoomState{}, fmt.Errorf("room %q has unknown status %q", roomID, statusStr)
	}

	rate, err := toInt64(vals[1])
	if err != nil {
		return store.RoomState{}, fmt.Errorf("room %q rate: %w", roomID, err)
	}
	nextNumber, err := toInt64(vals[2])
	if err != nil {
		return store.RoomState{}, fmt.Errorf("room %q next_number: %w", roomID, err)
	}
	admittedUpTo, err := toInt64(vals[3])
	if err != nil {
		return store.RoomState{}, fmt.Errorf("room %q admitted_up_to: %w", roomID, err)
	}

	return store.RoomState{
		Status:          status,
		AdmitRatePerMin: rate,
		NextNumber:      nextNumber,
		AdmittedUpTo:    admittedUpTo,
	}, nil
}

// toInt64 converts an MGET value: nil (key missing) means 0, a string is parsed.
func toInt64(v any) (int64, error) {
	if v == nil {
		return 0, nil
	}
	str, ok := v.(string)
	if !ok {
		return 0, fmt.Errorf("unexpected type %T", v)
	}
	return strconv.ParseInt(str, 10, 64)
}

func (s *Store) Admit(ctx context.Context, roomID string, n int64) (int64, error) {
	if n <= 0 {
		return 0, store.ErrValidation
	}
	newAdmitted, err := admitScript.Run(ctx, s.client,
		[]string{statusKey(roomID), nextNumberKey(roomID), admittedUpToKey(roomID)}, n).Int64()
	if err != nil {
		return 0, fmt.Errorf("admit for room %q: %w", roomID, err)
	}

	switch newAdmitted {
	case -1:
		return 0, store.ErrNotFound
	case -2:
		return 0, store.ErrRoomNotOpen
	}
	return newAdmitted, nil
}

func (s *Store) SetStatus(ctx context.Context, roomID string, status store.Status) error {
	ok, err := s.client.SetXX(ctx, statusKey(roomID), string(status), 0).Result()

	if err != nil {
		return err
	}

	if !ok {
		return store.ErrNotFound
	}

	return nil
}

func (s *Store) SetRate(ctx context.Context, roomID string, admitRatePerMin int64) error {
	ok, err := s.client.SetXX(ctx, rateKey(roomID), admitRatePerMin, 0).Result()

	if err != nil {
		return err
	}

	if !ok {
		return store.ErrNotFound
	}

	return nil
}

func (s *Store) AcquireAdmitterLock(ctx context.Context, roomID string, owner string, ttl time.Duration) (bool, error) {
	isAcquired, err := s.client.SetNX(ctx, admitterLockKey(roomID), owner, ttl).Result()
	if err != nil {
		return false, fmt.Errorf("acquire admitter lock for room %q: %w", roomID, err)
	}
	return isAcquired, nil
}

func (s *Store) RenewAdmitterLock(ctx context.Context, roomID string, owner string, ttl time.Duration) (bool, error) {
	isRenewed, err := renewScript.Run(ctx, s.client, []string{admitterLockKey(roomID)}, owner, ttl.Milliseconds()).Int64()
	if err != nil {
		return false, fmt.Errorf("renew admitter lock for room %q: %w", roomID, err)
	}
	return isRenewed == 1, nil
}

func (s *Store) ReleaseAdmitterLock(ctx context.Context, roomID string, owner string) error {
	if err := releaseScript.Run(ctx, s.client, []string{admitterLockKey(roomID)}, owner).Err(); err != nil {
		return fmt.Errorf("release admitter lock for room %q: %w", roomID, err)
	}
	return nil
}

var _ store.CounterStore = (*Store)(nil)
