package flusher

import (
	"context"
	"log"
	"queue-app/internal/store"
	"time"
)

// Flusher periodically copies a room's counters from the hot store (Redis)
// into the durable store (Turso).
type Flusher struct {
	counters store.CounterStore
	repo     store.RoomRepo
	roomID   string
}

func New(counters store.CounterStore, repo store.RoomRepo, roomID string) *Flusher {
	return &Flusher{counters: counters, repo: repo, roomID: roomID}
}

func (f *Flusher) flush(ctx context.Context) (store.RoomState, error) {
	state, err := f.counters.Snapshot(ctx, f.roomID)
	if err != nil {
		return store.RoomState{}, err
	}
	if err := f.repo.SaveCounters(ctx, f.roomID, state.NextNumber, state.AdmittedUpTo); err != nil {
		return store.RoomState{}, err
	}
	return state, nil
}

func (f *Flusher) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var lastNext, lastAdmitted int64 = -1, -1 // -1 means "nothing flushed yet"

	for {
		select {
		case <-ctx.Done():
			// ctx is already cancelled, so the final flush needs a fresh one.
			finalCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if state, err := f.flush(finalCtx); err != nil {
				log.Printf("final flush failed: %v", err)
			} else {
				log.Printf("final flush: next_number=%d admitted_up_to=%d", state.NextNumber, state.AdmittedUpTo)
			}
			return

		case <-ticker.C:
			state, err := f.counters.Snapshot(ctx, f.roomID)
			if err != nil {
				log.Printf("flush: snapshot: %v", err)
				continue
			}
			// skip the Turso write when nothing changed since the last flush
			if state.NextNumber == lastNext && state.AdmittedUpTo == lastAdmitted {
				continue
			}
			if err := f.repo.SaveCounters(ctx, f.roomID, state.NextNumber, state.AdmittedUpTo); err != nil {
				log.Printf("flush: save counters: %v", err)
				continue
			}
			lastNext, lastAdmitted = state.NextNumber, state.AdmittedUpTo
		}
	}
}
