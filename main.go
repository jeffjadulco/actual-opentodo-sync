// Command actual-opentodo-sync keeps Actual Budget schedules and OpenTodo
// tasks in sync.
//
//	actual-opentodo-sync sync     reconcile both sides (default)
//	actual-opentodo-sync check    verify configuration and connectivity
//	actual-opentodo-sync version  print the version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jeffjadulco/actual-opentodo-sync/internal/actual"
	"github.com/jeffjadulco/actual-opentodo-sync/internal/config"
	"github.com/jeffjadulco/actual-opentodo-sync/internal/opentodo"
	"github.com/jeffjadulco/actual-opentodo-sync/internal/syncer"
)

// version is injected at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-v":
			fmt.Println("actual-opentodo-sync", version)
			return nil
		case "help", "--help", "-h":
			usage()
			return nil
		}
	}

	command := "sync"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command = args[0]
		args = args[1:]
	}

	switch command {
	case "sync":
		return runSync(args)
	case "check":
		return runCheck(args)
	default:
		usage()
		return fmt.Errorf("unknown command %q", command)
	}
}

func usage() {
	fmt.Print(`actual-opentodo-sync - sync Actual Budget schedules with OpenTodo

Usage:
  actual-opentodo-sync [sync] [flags]   reconcile both sides (default command)
  actual-opentodo-sync check [flags]    verify config and connectivity
  actual-opentodo-sync version          print the version

Sync flags:
  --env-file PATH   load settings from PATH (default ./.env when present)
  --dry-run         log what would change, write nothing
  --pull            only Actual -> OpenTodo (never post transactions)
  --push            only OpenTodo -> Actual (never create or edit tasks)
  --interval D      keep running: sync now, then every D (15m, 1h, 90s)
  --verbose         debug logging

Configuration (environment or .env):
  ACTUAL_SERVER_URL        e.g. http://actual:5006
  ACTUAL_SYNC_ID           budget Sync ID (Settings -> advanced)
  ACTUAL_API_KEY           budget-scoped API key          (or ACTUAL_PASSWORD)
  ACTUAL_PASSWORD          server password                (or ACTUAL_API_KEY)
  ACTUAL_BUDGET_PASSWORD   encryption password, if the budget is encrypted
  OPENTODO_URL             e.g. https://todo.example.com
  OPENTODO_TOKEN           API token (full scope for writes)
  PAYMENT_LABEL            label applied to schedule tasks (default payments)
  OPENTODO_PROJECT_ID      optional project for newly created tasks
  SYNC_INTERVAL            same as --interval (used by docker compose)
`)
}

func runSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	envFile := fs.String("env-file", "", "path to .env (default ./.env when present)")
	dryRun := fs.Bool("dry-run", false, "log planned changes without writing anything")
	pullOnly := fs.Bool("pull", false, "only sync Actual -> OpenTodo")
	pushOnly := fs.Bool("push", false, "only sync OpenTodo -> Actual")
	verbose := fs.Bool("verbose", false, "debug logging")
	interval := fs.Duration("interval", 0, "keep running and sync every DURATION (15m, 1h); 0 runs once")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pullOnly && *pushOnly {
		return errors.New("--pull and --push are mutually exclusive")
	}

	cfg, err := config.Load(*envFile, true)
	if err != nil {
		return err
	}

	syncInterval := cfg.SyncInterval
	if *interval != 0 {
		syncInterval = *interval
	}
	if syncInterval < 0 {
		return errors.New("the sync interval must be positive")
	}
	if syncInterval > 0 && syncInterval < 5*time.Second {
		return fmt.Errorf("sync interval %s is too short; use at least 5s", syncInterval)
	}
	cfg.SyncInterval = syncInterval

	logger := newLogger(*verbose)
	logger.Debug("configuration", "config", cfg.Redacted())

	// The helper reads its budget cache from the environment. Config resolved a
	// default (temp dir), so export it instead of letting Actual cache into the
	// current working directory.
	if err := os.Setenv("ACTUAL_DATA_DIR", cfg.ActualDataDir); err != nil {
		return fmt.Errorf("set ACTUAL_DATA_DIR: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	todo := opentodo.New(cfg.OpenTodoURL, cfg.OpenTodoToken)
	if err := preflightOpenTodo(ctx, todo, cfg, *dryRun); err != nil {
		return err
	}

	opts := syncer.Options{
		Label:        cfg.PaymentLabel,
		ProjectID:    cfg.OpenTodoProjectID,
		ActualURL:    cfg.ActualServerURL,
		LookbackDays: cfg.LookbackDays,
		DryRun:       *dryRun,
		PullOnly:     *pullOnly,
		PushOnly:     *pushOnly,
		Logger:       logger,
	}

	if cfg.SyncInterval == 0 {
		return syncOnce(ctx, cfg, todo, opts, logger, *dryRun, *pullOnly, *pushOnly)
	}
	return syncLoop(ctx, cfg, todo, opts, logger, *dryRun, *pullOnly, *pushOnly)
}

// syncOnce starts a fresh Actual helper (so every run sees the current server
// state) and reconciles once.
func syncOnce(ctx context.Context, cfg *config.Config, todo *opentodo.Client, opts syncer.Options, logger *slog.Logger, dryRun, pullOnly, pushOnly bool) error {
	helper, err := actual.Start(ctx, cfg.NodePath, cfg.HelperPath, cfg.HelperTimeout)
	if err != nil {
		return err
	}
	defer helper.Close()

	s := &syncer.Syncer{Actual: helper, Todo: todo, Opts: opts}

	started := time.Now()
	report, err := s.Run(ctx)
	if err != nil {
		return err
	}

	printReport(report, dryRun, pullOnly, pushOnly, time.Since(started))
	if report.Failed() {
		return fmt.Errorf("%d error(s) during sync", len(report.Errors))
	}
	return nil
}

// syncLoop runs syncOnce forever, waiting interval between runs. A failed run
// is logged and retried; the process only exits on SIGINT/SIGTERM.
func syncLoop(ctx context.Context, cfg *config.Config, todo *opentodo.Client, opts syncer.Options, logger *slog.Logger, dryRun, pullOnly, pushOnly bool) error {
	logger.Info("continuous sync enabled", "interval", cfg.SyncInterval.String())

	for {
		started := time.Now()
		err := syncOnce(ctx, cfg, todo, opts, logger, dryRun, pullOnly, pushOnly)
		if ctx.Err() != nil {
			logger.Info("sync loop stopped")
			return nil
		}
		if err != nil {
			logger.Error("sync run failed; retrying after interval", "error", err, "interval", cfg.SyncInterval.String())
		} else {
			logger.Info("sync run finished", "duration", time.Since(started).Round(time.Millisecond).String())
		}

		timer := time.NewTimer(cfg.SyncInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			logger.Info("sync loop stopped")
			return nil
		case <-timer.C:
		}
	}
}

func runCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	envFile := fs.String("env-file", "", "path to .env (default ./.env when present)")
	verbose := fs.Bool("verbose", false, "debug logging")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*envFile, true)
	if err != nil {
		return err
	}
	if err := os.Setenv("ACTUAL_DATA_DIR", cfg.ActualDataDir); err != nil {
		return fmt.Errorf("set ACTUAL_DATA_DIR: %w", err)
	}
	logger := newLogger(*verbose)
	if cfg.EnvFile != "" {
		fmt.Printf("env file:        %s\n", cfg.EnvFile)
	}
	fmt.Printf("actual:          %s (sync id %s, auth %s)\n", cfg.ActualServerURL, short(cfg.ActualSyncID), authKind(cfg))
	fmt.Printf("opentodo:        %s\n", cfg.OpenTodoURL)
	fmt.Printf("payment label:   %q\n", cfg.PaymentLabel)
	fmt.Printf("helper:          %s\n", cfg.HelperPath)
	fmt.Printf("cache dir:       %s\n", cfg.ActualDataDir)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	todo := opentodo.New(cfg.OpenTodoURL, cfg.OpenTodoToken)
	health, err := todo.Health(ctx)
	if err != nil {
		return fmt.Errorf("OpenTodo health check: %w", err)
	}
	me, err := todo.Me(ctx)
	if err != nil {
		return fmt.Errorf("OpenTodo authentication: %w", err)
	}
	scope := me.Auth.Scope
	if scope == "" {
		scope = "unknown"
	}
	fmt.Printf("opentodo server: %s (%s), signed in as %s (%s, scope %s)\n",
		health.Status, health.Version, me.User.Email, me.Auth.Method, scope)
	if scope == "read" {
		fmt.Println("warning: this token is read-only; sync needs a full-scope token")
	}

	helper, err := actual.Start(ctx, cfg.NodePath, cfg.HelperPath, cfg.HelperTimeout)
	if err != nil {
		return err
	}
	defer helper.Close()

	info, err := helper.Ping(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("actual helper:   @actual-app/api %s\n", info.APIVersion)
	if info.BudgetName != "" {
		fmt.Printf("actual budget:   %s\n", info.BudgetName)
	}

	labelFound := false
	labels, err := todo.ListLabels(ctx)
	if err != nil {
		return err
	}
	for _, l := range labels {
		if strings.EqualFold(l.Name, cfg.PaymentLabel) {
			labelFound = true
			fmt.Printf("payment label is present (id %s)\n", l.ID)
			break
		}
	}
	if !labelFound {
		fmt.Printf("payment label %q does not exist yet; sync will create it\n", cfg.PaymentLabel)
	}

	tasks, err := todo.ListTasks(ctx)
	if err != nil {
		return err
	}
	managed := 0
	for _, t := range tasks {
		if o := t.OriginValue(); o != nil && o.Kind == syncer.OriginKind {
			managed++
		}
	}
	fmt.Printf("OpenTodo tasks:  %d total, %d managed by this sync\n", len(tasks), managed)

	from, to := todayMinus(cfg.LookbackDays), todayPlus(62)
	snap, err := helper.Snapshot(ctx, from, to)
	if err != nil {
		return err
	}
	active := 0
	for _, sch := range snap.Schedules {
		if !sch.Completed {
			active++
		}
	}
	fmt.Printf("Actual:          %d schedules (%d active), %d schedule transactions in window\n",
		len(snap.Schedules), active, len(snap.Transactions))
	logger.Debug("check complete")
	return nil
}

func preflightOpenTodo(ctx context.Context, todo *opentodo.Client, cfg *config.Config, readOnlyRun bool) error {
	me, err := todo.Me(ctx)
	if err != nil {
		return fmt.Errorf("OpenTodo authentication failed (check OPENTODO_URL and OPENTODO_TOKEN): %w", err)
	}
	scope := me.Auth.Scope
	if readOnlyRun || scope == "" {
		return nil
	}
	if scope == "read" {
		return errors.New("OPENTODO_TOKEN has read scope, but syncing needs a token that can write")
	}
	return nil
}

func printReport(r syncer.Report, dryRun, pullOnly, pushOnly bool, elapsed time.Duration) {
	mode := "sync"
	switch {
	case dryRun:
		mode = "dry run"
	case pullOnly:
		mode = "Actual -> OpenTodo"
	case pushOnly:
		mode = "OpenTodo -> Actual"
	}

	verb := map[string]string{"created": "created", "updated": "updated", "completed": "completed", "posted": "posted", "closed": "closed"}
	if dryRun {
		verb = map[string]string{"created": "would create", "updated": "would update", "completed": "would complete", "posted": "would post", "closed": "would close"}
	}

	fmt.Printf("%s: %d active schedules (%d inactive in Actual)\n", mode, r.ActiveSchedules, r.InactiveSchedules)
	fmt.Printf("  %s %d, %s %d, %s %d, %s %d, %s %d, unchanged %d (%.1fs)\n",
		verb["created"], r.Created, verb["updated"], r.Updated,
		verb["completed"], r.Completed, verb["posted"], r.Posted,
		verb["closed"], r.Closed, r.Unchanged, elapsed.Seconds())
	if len(r.Warnings) > 0 {
		fmt.Printf("warnings (%d):\n", len(r.Warnings))
		for _, w := range r.Warnings {
			fmt.Printf("  - %s\n", w)
		}
	}
	if len(r.Errors) > 0 {
		fmt.Printf("errors (%d):\n", len(r.Errors))
		for _, e := range r.Errors {
			fmt.Printf("  - %s\n", e)
		}
	}
}

func newLogger(verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func authKind(cfg *config.Config) string {
	if cfg.ActualAPIKey != "" {
		return "api key"
	}
	return "password"
}

func short(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[:8] + "..."
}

func todayMinus(days int) string { return time.Now().AddDate(0, 0, -days).Format(time.DateOnly) }
func todayPlus(days int) string  { return time.Now().AddDate(0, 0, days).Format(time.DateOnly) }
