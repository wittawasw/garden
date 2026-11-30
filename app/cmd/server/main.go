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

	"starter/internal/garden"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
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
	web, err := garden.NewWeb(store, scheduler, os.Getenv("GARDEN_USERNAME"), os.Getenv("GARDEN_PASSWORD"))
	if err != nil {
		return err
	}
	defer web.Close()
	if err = os.Unsetenv("GARDEN_PASSWORD"); err != nil {
		return err
	}
	mux := routes()
	web.Register(mux)
	web.RegisterMCP(mux, os.Getenv("GARDEN_MCP_TOKEN"))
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

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
