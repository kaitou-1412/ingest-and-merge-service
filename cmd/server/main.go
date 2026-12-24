// Command server runs the ingest-and-merge API.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/api"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/store"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("server stopped", "error", err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return errors.New("DATABASE_URL is required")
	}
	secret := []byte(os.Getenv("TOKEN_SECRET"))
	if len(secret) < 16 {
		log.Warn("TOKEN_SECRET missing or short; using a random one, so sessions end on restart")
		secret = make([]byte, 32)
		_, _ = rand.Read(secret)
	}
	pauseDays, _ := strconv.Atoi(os.Getenv("AGENT_PAUSE_DAYS"))
	keys := append(slices.Clone(api.DemoKeys),
		api.Key{Secret: os.Getenv("LAKESHORE_INGEST_KEY"), Tenant: "lakeshore", Role: api.RoleIngest})
	app := api.New(api.Config{Keys: keys, TokenSecret: secret, Now: time.Now, Log: log,
		AgentPause: time.Duration(pauseDays) * 24 * time.Hour})

	go start(ctx, log, app, url)

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "port", port)

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}

// start opens the database and loads the bundled files, retrying with backoff
// because a sleeping database can take a while to wake. Loading is idempotent.
func start(ctx context.Context, log *slog.Logger, app *api.Server, url string) {
	for wait := time.Second; ; wait = min(wait*2, 30*time.Second) {
		err := load(ctx, app, url)
		if err == nil {
			log.Info("ready")
			return
		}
		log.Error("startup failed, retrying", "error", store.SafeError(err), "retry_in", wait.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func load(ctx context.Context, app *api.Server, url string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	st, err := store.Open(ctx, url, merge.DefaultRules)
	if err != nil {
		return err
	}
	for _, tenant := range []string{"lakeshore", "northfield"} {
		if _, err := app.LoadBundled(ctx, st, tenant); err != nil {
			st.Close()
			return err
		}
	}
	app.SetStore(st)
	return nil
}
