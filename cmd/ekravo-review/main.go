package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/ekravo/Ekravo-review/v2/internal/app"
	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
	"github.com/ekravo/Ekravo-review/v2/internal/version"
)

// Exit codes. A review gate that failed is not a broken tool: CI needs to tell
// "this pull request has blocking findings" (2) from "ekravo-review could not
// run" (1).
const (
	exitOK       = 0
	exitError    = 1
	exitBlocking = 2
)

func main() {
	// execute owns every deferred cleanup (the app's worker pool, the store, the
	// signal handler). main only chooses the exit code afterwards so a failure
	// never skips cleanup.
	code, err := execute(os.Args[1:], os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	if code != exitOK {
		os.Exit(code)
	}
}

// execute runs one command and maps its outcome to a process exit code. The
// daemon paths keep the plain error contract of run; the review subcommand adds
// the exitBlocking code a CI gate keys on.
func execute(args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) > 0 && args[0] == "review" {
		return runReview(args[1:], stdout, stderr)
	}
	if err := run(args, stdout, stderr); err != nil {
		return exitError, err
	}
	return exitOK, nil
}

// migrateStore is the part of *store.Store that -migrate uses. The opener is a
// variable so tests can inject a failing or instrumented store without a real
// database; production always opens the SQLite store.
type migrateStore interface {
	ImportLegacy(ctx context.Context, path string) (int, error)
	Close() error
}

var openMigrateStore = func(path string) (migrateStore, error) { return store.Open(path) }

// run parses args and executes one command. It never calls os.Exit, so every
// defer still runs on an error path; main is the only place that chooses an
// exit code.
func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("ekravo-review", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		showVersion = fs.Bool("version", false, "print version and exit")
		check       = fs.Bool("check", false, "validate configuration and exit")
		migrate     = fs.Bool("migrate", false, "import legacy .processed_prs.json and exit")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *showVersion {
		fmt.Fprintf(stdout, "ekravo-review %s (commit %s, built %s)\n", version.Version, version.Commit, version.Date)
		return nil
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config error: %w", err)
	}
	logger := newLogger(cfg.Log, stdout)

	if *check {
		logger.Info("configuration valid",
			"repos", len(cfg.GitHub.Repos),
			"models", cfg.LLM.Models,
			"mode", mode(cfg),
			"database", cfg.Store.Path)
		return nil
	}

	if *migrate {
		st, err := openMigrateStore(cfg.Store.Path)
		if err != nil {
			logger.Error("open database", "err", err)
			return err
		}
		defer st.Close()

		n, err := st.ImportLegacy(context.Background(), cfg.Store.LegacyStateFile)
		if err != nil {
			logger.Error("import legacy state", "err", err)
			return err
		}
		logger.Info("legacy state imported", "records", n, "source", cfg.Store.LegacyStateFile)
		return nil
	}

	a, err := app.New(cfg, logger)
	if err != nil {
		logger.Error("initialise", "err", err)
		return err
	}
	defer a.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger.Info("starting Ekravo Review",
		"version", version.Version,
		"mode", mode(cfg),
		"models", cfg.LLM.Models,
		"workers", cfg.Bot.Workers,
		"repo_url", cfg.Bot.RepoURL)

	if err := a.Run(ctx); err != nil {
		logger.Error("fatal", "err", err)
		return err
	}
	logger.Info("stopped")
	return nil
}

func mode(cfg *config.Config) string {
	if cfg.WebhookMode() {
		return "webhook"
	}
	return "polling"
}

func newLogger(c config.Log, out io.Writer) *slog.Logger {
	level := slog.LevelInfo
	switch c.Level {
	case "DEBUG":
		level = slog.LevelDebug
	case "WARN", "WARNING":
		level = slog.LevelWarn
	case "ERROR":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if c.Format == "json" {
		return slog.New(slog.NewJSONHandler(out, opts))
	}
	return slog.New(slog.NewTextHandler(out, opts))
}
