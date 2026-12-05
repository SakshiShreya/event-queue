# Backend — Virtual Waiting Room API

A virtual waiting room (Queue-it / Cloudflare Waiting Room style). Visitors enter, get a signed token with a sequence number, poll `status`, and are admitted at a controlled rate. There is no per-visitor database row: a visitor's position is just `number - admitted_up_to`.

**Stack:** Go · [chi](https://github.com/go-chi/chi) · Redis (hot counters, via `go-redis`) · Turso (cloud SQLite, via `libsql-client-go`) · `rs/cors` · polling (no WebSockets).

## Status

| Area                                                  | State                                          |
| ----------------------------------------------------- | ---------------------------------------------- |
| `POST /rooms/{id}/enter`                              | Done                                           |
| `GET /rooms/{id}/status` + local cache                | Done                                           |
| Admitter goroutine                                    | Done (hard-coded to room `demo`, leader-aware) |
| HMAC queue tokens                                     | Done, with tests                               |
| Admin API (snapshot, rate, pause, open, close, admit) | Done, protected by `X-Admin-Key`               |
| Redis `CounterStore`                                  | Done                                           |
| Hydrate Redis from Turso on boot                      | Done                                           |
| Flush Redis → Turso (every 5s + on shutdown)          | Done                                           |
| `COUNTER_STORE=redis\|turso` flag                     | Done                                           |
| `PORT` env var                                        | Done                                           |
| Leader lock (Redis acquire, renew, release)           | Done, single-instance checks passed            |
| Two-instance, kill-the-leader drill                   | Next (Week 13, Session 2)                      |
| Pass tokens, `/verify`, React page                    | Planned                                        |
| Turso `SaveRoom`                                      | Stub (returns "not implemented")               |
| Turso lock methods                                    | Always succeed (single-instance mode only)     |
| Turso store tests                                     | Skipped by choice (optional, Phase H)          |

Room reset was dropped on purpose: for a new event, create a new room.

## Setup

1. Create a Turso database and get its URL and auth token ([Turso docs](https://docs.turso.tech)).
2. Start Redis locally with Docker (the port must be published with `-p`):

```bash
docker run -d --name queue-redis -p 6379:6379 redis:7
redis-cli ping    # should print PONG
```

If the container already exists but is stopped: `docker start queue-redis`.

3. Create `backend/.env` (gitignored, never commit it):

```
TURSO_DATABASE_URL=libsql://<your-db>.turso.io
TURSO_AUTH_TOKEN=<your-token>
REDIS_URL=redis://localhost:6379
QUEUE_SECRET=<random string, 32+ characters>
ADMIN_KEY=<random string, 32+ characters>
COUNTER_STORE=redis
```

Generate secrets with `openssl rand -hex 32`. `COUNTER_STORE` is optional and defaults to `redis`. The server exits at startup if `QUEUE_SECRET` or `ADMIN_KEY` is missing or too short, if `COUNTER_STORE` has an unknown value, or (in `redis` mode) if it cannot connect to Redis. If you change the Redis host port, change it in `REDIS_URL` too.

4. Run from the `backend` directory (`.env` is loaded from the current directory):

```bash
go run ./cmd/server
```

The server listens on `http://localhost:8080`, or on the port in the `PORT` environment variable (just the number, for example `PORT=8081`). On startup it prints a random instance ID, used for the leader lock. It connects to Turso, runs the idempotent migration (which seeds a `demo` room in Turso), and then, in `redis` mode, connects to Redis, hydrates it from Turso if the room is missing, and starts the flusher. It also starts the cache refresher and the admitter. CORS allows `http://localhost:5173` (the Vite dev server). `Ctrl-C` shuts down gracefully, with a final flush to Turso.

```bash
curl localhost:8080/health
go test ./...
```

### Running two instances

Build a binary and run it directly. Don't use `go run` for this: it starts the server as a child process, so killing the `go run` process can leave the real server running.

```bash
go build -o server ./cmd/server
./server                  # instance A, port 8080
PORT=8081 ./server        # instance B, port 8081 (second terminal)
```

Run both from the `backend` directory so `.env` is found. Both must use `COUNTER_STORE=redis` and the same Redis and `QUEUE_SECRET`. Exactly one instance should log `became leader: <instance id>`. Check the lock in Redis:

```bash
redis-cli GET room:demo:admitter_lock    # the leader's instance ID
redis-cli PTTL room:demo:admitter_lock   # ms left, renewed back to about 5000 every second
```

Kill drill: `kill -9` the leader's process and the other instance should log `became leader` within about 5 seconds. With Ctrl-C instead, the lock is released on shutdown and takeover is almost immediate.

### Choosing the store

```bash
go run ./cmd/server                       # Redis (default): hot counters in Redis, durable copy in Turso
COUNTER_STORE=turso go run ./cmd/server   # Turso only: every enter/admit is a Turso write; no Redis needed
```

Use `turso` mode for comparison and debugging. `redis` mode is the real one.

### Resetting the demo room

The room's starting values live in Turso (the `demo` row). To start over with a clean room (and a slow admitter, so manual `admit` tests stay predictable):

```bash
turso db shell <db-name> "UPDATE Rooms SET next_number=0, admitted_up_to=0, status='open', admit_rate_per_min=1 WHERE id='demo'"
redis-cli FLUSHALL
# restart the server: it hydrates Redis from Turso
```

## Try it

```bash
# join the room; note the token and number
curl -s -X POST localhost:8080/rooms/demo/enter

# poll status with your token
curl -s -H "X-Queue-Token: <token>" localhost:8080/rooms/demo/status

# admin: look at the room, speed it up, let 10 people in now
export ADMIN_KEY=$(grep '^ADMIN_KEY=' .env | cut -d= -f2)
curl -s -H "X-Admin-Key: $ADMIN_KEY" localhost:8080/admin/rooms/demo
curl -s -X POST -H "X-Admin-Key: $ADMIN_KEY" -d '{"perMin":120}' localhost:8080/admin/rooms/demo/rate
curl -s -X POST -H "X-Admin-Key: $ADMIN_KEY" -d '{"n":10}' localhost:8080/admin/rooms/demo/admit
```

`status` reads from a cache that refreshes every second, so allow about a second for admin changes to show up there.

**Testing tip:** the admitter admits people on its own at the room's rate (60/min is one per second). To test `admit` by hand with predictable numbers, set the rate to 1 first.

## Project layout

```
backend/
├── cmd/server/
│   ├── main.go            # wiring, store selection, router, middleware, graceful shutdown
│   ├── handlers.go        # public handlers: enter, status
│   └── admin_handlers.go  # admin handlers
└── internal/
    ├── admitter/          # ticker loop that advances admitted_up_to by rate
    ├── flusher/           # ticker loop that copies counters Redis -> Turso (+ final flush)
    ├── roomcache/         # per-room RoomState cache, refreshed every second
    ├── db/                # opens Turso, runs migrations (schema.sql embedded)
    ├── store/             # CounterStore / RoomRepo interfaces, types, sentinel errors
    │   ├── redis/         # Redis CounterStore + Hydrate
    │   └── turso/         # Turso CounterStore + RoomRepo
    └── token/             # HMAC-SHA256 sign/verify (+ tests)
```

Handlers, the cache, the admitter and the flusher depend only on the `store.CounterStore` and `store.RoomRepo` interfaces, so the stores can be swapped without touching them.

## Endpoints

### Public

| Method | Path                 | Description                                                                      |
| ------ | -------------------- | -------------------------------------------------------------------------------- |
| GET    | `/health`            | Health check                                                                     |
| POST   | `/rooms/{id}/enter`  | Join the room. Returns `{token, number, retryAfter}`                             |
| GET    | `/rooms/{id}/status` | Requires `X-Queue-Token`. Returns `{state, ahead, retryAfter, estimatedWaitSec}` |

**enter:** if the request carries a valid token for this room, the same token and number come back (no double-join). A missing, invalid or other-room token is treated as a new visitor. Closed rooms return 409 and unknown rooms 404.

**status:** `state` is `waiting`, `admitted`, `paused` or `closed`. `ahead = max(0, number - admitted_up_to)`. `retryAfter` is 5–7 seconds (base plus jitter). `estimatedWaitSec` is `ahead * 60 / rate`, or `-1` when the rate is 0. A missing or invalid token, or one for another room, returns 401.

### Admin

All admin routes require the header `X-Admin-Key: <ADMIN_KEY>` and return 401 without it. Every route (except where noted) returns the room snapshot:

```json
{
  "status": "open",
  "admitRatePerMin": 120,
  "nextNumber": 57,
  "admittedUpTo": 40
}
```

| Method | Path                      | Body              | Description                                                                                                             |
| ------ | ------------------------- | ----------------- | ----------------------------------------------------------------------------------------------------------------------- |
| GET    | `/admin/rooms/{id}`       | none              | Current room state, read straight from the store (not the cache)                                                        |
| POST   | `/admin/rooms/{id}/rate`  | `{"perMin": 120}` | Set the admit rate. Must be greater than 0                                                                              |
| POST   | `/admin/rooms/{id}/pause` | none              | Pause admissions. 409 if the room is closed                                                                             |
| POST   | `/admin/rooms/{id}/open`  | none              | Set the room to open. Also reopens a closed room                                                                        |
| POST   | `/admin/rooms/{id}/close` | none              | Close the room                                                                                                          |
| POST   | `/admin/rooms/{id}/admit` | `{"n": 10}`       | Admit up to n people now, capped at the number waiting. `n` must be greater than 0. 409 if the room is paused or closed |

### Errors

Every error is JSON: `{"error": "message"}`.

| Status | Meaning                                                                                                                                  |
| ------ | ---------------------------------------------------------------------------------------------------------------------------------------- |
| 400    | Validation or bad request (bad JSON, `n` or `perMin` not greater than 0)                                                                 |
| 401    | Missing or invalid token or admin key                                                                                                    |
| 404    | Room not found                                                                                                                           |
| 409    | Room closed, or not open (for `admit`), or `pause` on a closed room                                                                      |
| 413    | Request body over 4 KB                                                                                                                   |
| 500    | Unexpected error. The real error is logged (look for `internal error:` in the server log) and the client gets a generic `internal error` |

## How it works

**Tokens.** `enter` increments `next_number` atomically and returns an HMAC-SHA256 signed token `{room_id, number, issued_at}`. `status` verifies it locally with no database or Redis call. All instances must share `QUEUE_SECRET`.

**Two stores, two roles.** Redis holds the hot state, so `enter` and `admit` are fast and shared between instances. Turso is the durable copy: it is touched at boot (load), every 5 seconds (flush) and on shutdown, never per request.

**Redis keys.**

```
room:{id}:status          open | paused | closed
room:{id}:rate            admit rate, people per minute
room:{id}:next_number     INCR'd on every enter
room:{id}:admitted_up_to  advanced by Admit
room:{id}:admitter_lock   instance ID of the current leader, expires after 5 s unless renewed
```

**Atomic counters.** `NextNumber` and `Admit` are each a Lua script, so Redis runs all the reads and writes as one step. `NextNumber` returns "not found" if the status key is missing and "closed" for a closed room, otherwise it does an `INCR`. `Admit` only works on an open room, caps the new value at `next_number`, never moves `admitted_up_to` backwards, and returns the new value. `SetStatus` and `SetRate` use `SET ... XX`, which only writes if the key already exists, and return `ErrNotFound` otherwise. Values passed to go-redis must be plain types, so convert `store.Status` with `string(status)`.

**Hydrate.** On boot (in `redis` mode) the server loads the room from Turso and calls `Hydrate`. If the room's status key already exists in Redis, Redis is the live copy and nothing is written. Otherwise the keys are written with `SET ... NX` (`next_number`, `admitted_up_to`, `rate`, and `status` last, because the status key is what marks the room as existing). The log says `hydrated redis from turso: true|false`.

**Flusher.** Every 5 seconds it reads a snapshot from Redis and writes `next_number` and `admitted_up_to` to Turso, skipping the write if nothing changed. On shutdown it does one final flush with a fresh context (the main context is already cancelled by then). If Redis has lost the room, the snapshot fails and nothing is written, so Turso keeps its last good copy.

**Status never queries the store per poll.** `roomcache` holds the latest `RoomState` per room behind a `sync.RWMutex`. It fills on first request and a ticker goroutine refreshes it every second. Known gap: an unknown room id hits the store on every request (add a short negative cache later).

**Admitter.** Every second it reads a snapshot, skips paused or closed rooms and a rate of 0, accumulates fractional "people credit" from the elapsed time, and admits `floor(credit)` capped at the number waiting. If `Admit` fails, the credit is kept and retried next tick. It stops on context cancellation.

**Leader lock.** The admitter runs on every instance, but only the instance holding `room:{id}:admitter_lock` admits. Each tick: a non-leader tries `AcquireAdmitterLock` (`SET NX PX`, TTL 5 s); a leader calls `RenewAdmitterLock`, which extends the TTL only if the stored value is still its own instance ID. If a renew fails or returns false, the instance steps down, resets its people credit and goes back to trying to acquire. If Redis errors, the instance does not admit (fail safe). On shutdown a leader releases the lock with a fresh context, so the other instance takes over without waiting for the TTL. Renew and release are small Lua scripts so that the check and the action are one atomic step; an unconditional `DEL` could delete a lock another instance now holds. In `turso` mode the lock methods always succeed, so run a single instance.

**Admin auth.** `authMiddleware` compares `X-Admin-Key` with the configured key using a constant-time comparison. The key is read once at startup.

**Errors map to status codes in one place** (`writeError`), via sentinel errors and `errors.Is`.

## Known limitations

- **Lost numbers after a Redis wipe.** Counters reach Turso only every 5 seconds. If Redis loses its data, hydrate restores the last flushed values, so numbers issued since then can be handed out a second time. Cheap fix if it matters: add a safety margin to `next_number` when hydrating (for example +1000).
- **Leader failover gap.** After the leader dies, admissions pause for up to one lock TTL (about 5 s), and the new leader starts with zero people credit, so up to a second or so of admissions is lost at the handover.
- **Self-lockout after a failed renew.** If a renew fails on a transient Redis error, the old leader steps down but the key may still hold its own ID, so it can't re-acquire until the key expires (up to 5 s).
- **Lock is best-effort.** If a leader stalls longer than the TTL and then resumes mid-tick, two admits could overlap briefly. `Admit` is atomic and capped at `next_number`, so counters stay correct, but the rate could be exceeded for a moment.
- **Check-then-act in admin handlers.** `pause` and `admit` read the room status and then act, so a status change in between could slip through.
- **Turso `Admit` on a paused or closed room** returns the current value instead of an error, unlike Redis. The handlers check the status first, so the API behaves the same.
- **The Turso store has no tests**, so its atomicity has never been verified.
- **Single room.** The room id `demo` is hard-coded for the admitter, the flusher and hydrate.

## Troubleshooting

| Symptom                                              | Likely cause                                                                                                                                |
| ---------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------- |
| `failed to connect to redis: ... connection refused` | Redis isn't running, or `REDIS_URL` has the wrong port. Check `redis-cli ping` and `docker ps` (the PORTS column should show `->6379/tcp`). |
| `no .env file loaded` then a startup failure         | You started the server outside `backend/`.                                                                                                  |
| `load room: room not found` at startup               | The `demo` room is missing in Turso. The migration seeds it; check `SELECT * FROM Rooms`.                                                   |
| `enter` returns `room not found`                     | Redis lost the room after startup. Restart the server (hydrate recreates it).                                                               |
| Counters went back after a restart                   | Expected after `FLUSHALL`: you get the last flushed values from Turso (up to 5 seconds old).                                                |
| 500 with `{"error":"internal error"}`                | Check the server log for the real error (`internal error: ...`).                                                                            |
| `redis: can't marshal store.Status`                  | Pass `string(status)` to go-redis, not the custom type.                                                                                     |
| `unknown COUNTER_STORE`                              | Use `redis` or `turso`.                                                                                                                     |
| Nobody admits after a Redis hiccup                   | Check the logs for `became leader`. If the lock key is missing and no instance logs it, the admitter isn't reaching its acquire branch.     |
| Two instances both log `admitted ...`                | Both think they lead. Check `GET room:demo:admitter_lock`, the lock TTL against the tick interval, and that both use the same Redis.        |
| `kill` of `go run` didn't stop the server            | Run the built binary (`./server`) instead of `go run`, so you kill the real process.                                                        |

## Roadmap

1. Two-instance, kill-the-leader drill (the `PORT` env var and the leader lock are done), then tag `phase-d-done`.
2. Pass tokens, `POST /verify`, then the React waiting page in `frontend/`.
3. Optional: Turso store tests (50-goroutine `NextNumber` test), load test comparing Turso vs. Redis.
