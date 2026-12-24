// Command server runs the ingest-and-merge API.
package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"io"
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

func main() { os.Exit(serve(os.Stdout, os.Getenv)) }

// serve runs until the process is told to stop, and returns its exit code.
func serve(out io.Writer, getenv func(string) string) int {
	log := slog.New(slog.NewJSONHandler(out, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, log, getenv); err != nil {
		log.Error("server stopped", "error", err.Error())
		return 1
	}
	return 0
}

// run serves until ctx ends. Health checks work at once; the rest waits for start.
func run(ctx context.Context, log *slog.Logger, getenv func(string) string) error {
	url := getenv("DATABASE_URL")
	if url == "" {
		return errors.New("DATABASE_URL is required")
	}
	cfg, err := config(log, getenv)
	if err != nil {
		return err
	}
	app := api.New(cfg)
	go start(ctx, log, app, url)

	port := cmp.Or(getenv("PORT"), "8080")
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
		return err
	case <-ctx.Done():
		// ctx has ended, so the grace period needs its own.
		grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return srv.Shutdown(grace)
	}
}

func config(log *slog.Logger, getenv func(string) string) (api.Config, error) {
	secret := []byte(getenv("TOKEN_SECRET"))
	if len(secret) < 16 {
		log.Warn("TOKEN_SECRET missing or short; using a random one, so sessions end on restart")
		secret = []byte(rand.Text())
	}
	days, err := strconv.Atoi(cmp.Or(getenv("AGENT_PAUSE_DAYS"), "0"))
	if err != nil || days < 0 {
		return api.Config{}, errors.New("AGENT_PAUSE_DAYS must be a whole number, 0 or more")
	}
	return api.Config{
		Keys:        append(slices.Clone(api.DemoKeys), api.Key{Secret: getenv("LAKESHORE_INGEST_KEY"), Tenant: "lakeshore", Role: api.RoleIngest}),
		TokenSecret: secret,
		AgentPause:  time.Duration(days) * 24 * time.Hour,
		Now:         time.Now,
		Log:         log,
	}, nil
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
