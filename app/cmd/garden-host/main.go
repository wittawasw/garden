package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"starter/internal/garden"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	if len(os.Args) < 2 {
		return errors.New("usage: garden-host enroll --server URL | run [--once]")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet(os.Args[1], flag.ContinueOnError)
	dir := flags.String("data", filepath.Join(home, ".garden-host"), "private host state directory")
	server := flags.String("server", "", "Garden HTTPS URL")
	once := flags.Bool("once", false, "poll once and finish any assigned work")
	if err = flags.Parse(os.Args[2:]); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	switch os.Args[1] {
	case "enroll":
		if *server == "" {
			return errors.New("--server is required")
		}
		token, err := readToken()
		if err != nil {
			return err
		}
		if err = garden.EnrollHost(ctx, *dir, *server, token); err != nil {
			return err
		}
		fmt.Println("Connected to", *server)
		return nil
	case "run":
		return garden.RunHost(ctx, *dir, *once)
	default:
		return errors.New("unknown command")
	}
}
func readToken() (string, error) {
	restore := func() {}
	stty := func(option string) error { cmd := exec.Command("stty", option); cmd.Stdin = os.Stdin; return cmd.Run() }
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		if err = stty("-echo"); err != nil {
			return "", err
		}
		fmt.Fprint(os.Stderr, "Pairing token: ")
		restore = func() { _ = stty("echo"); fmt.Fprintln(os.Stderr) }
	}
	defer restore()
	scan := bufio.NewScanner(os.Stdin)
	if !scan.Scan() {
		return "", errors.New("provide a pairing token on stdin")
	}
	return strings.TrimSpace(scan.Text()), nil
}
