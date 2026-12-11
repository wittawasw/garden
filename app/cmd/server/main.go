package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"starter/internal/garden"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	settings, err := godotenv.Read(".env")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("could not load .env")
	}
	env := func(key, fallback string) string {
		value, present := os.LookupEnv(key)
		if !present {
			value = settings[key]
		}
		if value == "" {
			return fallback
		}
		return value
	}

	dir := env("GARDEN_DATA_DIR", ".garden")
	store, err := garden.Open(dir)
	if err != nil {
		return err
	}
	defer store.Close()
	scheduler, err := garden.NewScheduler(store, env("GARDEN_CODEX", "codex"), env("GARDEN_OPENCODE", "opencode"))
	if err != nil {
		return err
	}
	web, err := garden.NewWeb(store, scheduler, env("GARDEN_USERNAME", ""), env("GARDEN_PASSWORD", ""))
	if err != nil {
		return err
	}
	defer web.Close()
	if err = web.ConfigureGitHubApp(env("GARDEN_GITHUB_APP_ID", ""), env("GARDEN_GITHUB_INSTALLATION_ID", ""), env("GARDEN_GITHUB_PRIVATE_KEY_FILE", ""), env("GARDEN_GITHUB_WEBHOOK_SECRET", "")); err != nil {
		return err
	}
	if err = os.Unsetenv("GARDEN_PASSWORD"); err != nil {
		return err
	}
	mux := routes()
	web.Register(mux)
	web.RegisterMCP(mux, env("GARDEN_MCP_TOKEN", ""))
	if err = os.Unsetenv("GARDEN_MCP_TOKEN"); err != nil {
		return err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", env("PORT", "8080")))
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); scheduler.Run(ctx) }()
	serverErr := make(chan error, 1)
	go func() { serverErr <- srv.Serve(ln) }()
	log.Printf("Garden listening at http://%s", ln.Addr())
	select {
	case <-ctx.Done():
		stop()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = srv.Shutdown(shutdown)
		if err != nil {
			_ = srv.Close()
		}
	case err = <-serverErr:
		stop()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	}
	<-done
	return err
}
