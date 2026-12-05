package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"queue-app/internal/admitter"
	"queue-app/internal/db"
	"queue-app/internal/flusher"
	"queue-app/internal/roomcache"
	"queue-app/internal/store"
	redisstore "queue-app/internal/store/redis"
	"queue-app/internal/store/turso"
	"queue-app/internal/token"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/joho/godotenv"
	"github.com/rs/cors"
)

func main() {
	if err := godotenv.Load(); err != nil {
		log.Printf("no .env file loaded: %v", err)
	}

	r := chi.NewRouter()

	r.Use(withLogging)
	r.Use(chimiddleware.Recoverer)
	r.Use(cors.New(cors.Options{
		AllowedOrigins: []string{
			"http://localhost:5173",
		},
		AllowedMethods: []string{http.MethodGet, http.MethodPost},
		AllowedHeaders: []string{"Content-Type", "X-Queue-Token"},
	}).Handler)
	r.Use(limitBody(4 << 10)) // 4 KB

	// endpoints
	r.Get("/health", healthHandler)

	sqlDB, err := db.Open(os.Getenv("TURSO_DATABASE_URL"), os.Getenv("TURSO_AUTH_TOKEN"))
	if err != nil {
		log.Fatalf("failed to connect to turso: %v", err)
	}
	defer sqlDB.Close()
	log.Println("connected to turso")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := db.Migrate(ctx, sqlDB); err != nil {
		log.Fatalf("migrate failed: %v", err)
	}
	log.Println("migrated")

	signer, err := token.NewSigner(os.Getenv("QUEUE_SECRET"))
	if err != nil {
		log.Fatalf("invalid QUEUE_SECRET: %v", err)
	}
	adminKey := os.Getenv("ADMIN_KEY")
	if len(adminKey) < 32 {
		log.Fatalf("invalid ADMIN_KEY: key must be atleast 32 characters long")
	}

	// create instance ID
	key := make([]byte, 16)
	rand.Read(key)
	instanceID := hex.EncodeToString(key)
	log.Printf("instance ID: %s", instanceID)

	tursoStore := turso.New(sqlDB)

	var counters store.CounterStore
	storeKind := os.Getenv("COUNTER_STORE")
	if storeKind == "" {
		storeKind = "redis" // default
	}

	switch storeKind {
	case "redis":
		rdb, err := redisstore.NewClient(context.Background(), os.Getenv("REDIS_URL"))
		if err != nil {
			log.Fatalf("failed to connect to redis: %v", err)
		}
		defer rdb.Close()
		log.Println("connected to redis")

		redisCounters := redisstore.New(rdb)
		demoRoom, err := tursoStore.LoadRoom(ctx, "demo")
		if err != nil {
			log.Fatalf("load room: %v", err)
		}
		hydrated, err := redisCounters.Hydrate(ctx, demoRoom)
		if err != nil {
			log.Fatalf("hydrate redis: %v", err)
		}
		log.Printf("hydrated redis from turso: %v", hydrated)
		counters = redisCounters

	case "turso":
		counters = tursoStore

	default:
		log.Fatalf("unknown COUNTER_STORE %q (use redis or turso)", storeKind)
	}

	bgCtx, stopBg := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopBg()

	var wg sync.WaitGroup

	if storeKind == "redis" {
		fl := flusher.New(counters, tursoStore, "demo")
		wg.Go(func() {
			fl.Run(bgCtx, 5*time.Second)
		})
	}

	cache := roomcache.New(counters)
	admit := admitter.New(counters, "demo", instanceID)

	wg.Go(func() {
		cache.Run(bgCtx, time.Second)
	})
	wg.Go(func() {
		admit.Run(bgCtx, time.Second)
	})

	srv := &server{counters: counters, cache: cache, signer: signer}

	// public routes
	r.Post("/rooms/{id}/enter", srv.enter)
	r.Get("/rooms/{id}/status", srv.status)

	// admin routes
	r.Route("/admin", func(r chi.Router) {
		r.Use(authMiddleware(adminKey))

		r.Get("/rooms/{id}", srv.snapshot)
		r.Post("/rooms/{id}/rate", srv.rate)
		r.Post("/rooms/{id}/pause", srv.pause)
		r.Post("/rooms/{id}/open", srv.open)
		r.Post("/rooms/{id}/close", srv.close)
		r.Post("/rooms/{id}/admit", srv.admit)
	})

	// start server
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Printf("Server starting on port %s\n", port)

	s := &http.Server{
		Addr:    ":" + port,
		Handler: r,
	}
	go func() {
		err := s.ListenAndServe()

		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	<-bgCtx.Done()

	ctx1, cancel1 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel1()
	err = s.Shutdown(ctx1)
	if err != nil {
		log.Printf("HTTP server Shutdown: %v", err)
	}
	wg.Wait()
	log.Printf("Stopped")
}

// statusRecorder wraps http.ResponseWriter to capture the status code that
// gets written, since ResponseWriter itself doesn't expose it after the fact.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// withLogging wraps a handler, logging method, path, status, and duration
// for every request. It's placed outermost (wrapping the CORS handler) so
// it logs every request, including rejected preflights.
func withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// default to 200: if the handler never calls WriteHeader explicitly
		// (e.g. it just writes a body), net/http implicitly sends 200 too.
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r)
		log.Printf("%s %s %d %v", r.Method, r.URL.Path, rec.status, time.Since(start))
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

type badRequest struct{ msg string }

func (e badRequest) Error() string { return e.msg }

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError

	switch {
	case errors.Is(err, store.ErrValidation):
		status = http.StatusBadRequest
	case errors.Is(err, store.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, store.ErrRoomClosed), errors.Is(err, store.ErrRoomNotOpen):
		status = http.StatusConflict
	case errors.Is(err, store.ErrUnauthorized):
		status = http.StatusUnauthorized
	default:
		var br badRequest
		if errors.As(err, &br) {
			status = http.StatusBadRequest
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	res := map[string]string{"error": err.Error()}
	if status == http.StatusInternalServerError {
		log.Printf("internal error: %v", err)
		res = map[string]string{"error": "internal error"}
	}
	json.NewEncoder(w).Encode(res)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]string{"status": "ok"})
}

// limitBody caps how many bytes a handler can read from the request body.
// Reads past the limit fail with *http.MaxBytesError.
func limitBody(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Reject early if the client says the body is too big.
			if r.ContentLength > maxBytes {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				json.NewEncoder(w).Encode(map[string]string{"error": "request body too large"})
				return
			}

			// Safety net for requests that don't declare a length.
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}

func authMiddleware(adminKey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqKey := r.Header.Get("X-Admin-Key")
			if isEqual := subtle.ConstantTimeCompare([]byte(adminKey), []byte(reqKey)); isEqual == 0 {
				writeError(w, store.ErrUnauthorized)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
