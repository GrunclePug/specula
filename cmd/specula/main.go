package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/grunclepug/specula/internal/config"
	"github.com/grunclepug/specula/internal/db"
	shttp "github.com/grunclepug/specula/internal/http"
	"github.com/grunclepug/specula/internal/ping"
	"github.com/grunclepug/specula/internal/provider"
)

// Version is injected at compilation time using ldflags from the Makefile.
var Version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("Specula failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	// 1. Define command-line flags
	influxFlag := flag.Bool("influx", false, "Enable InfluxDB remote metrics shipping")
	targetsFlag := flag.String("targets", "", "Comma-separated list of targets to monitor (seeds SQLite DB if empty)")
	addrFlag := flag.String("addr", "", "HTTP server bind address (overrides SPECULA_ADDR env)")
	dbPathFlag := flag.String("db", "", "SQLite database file path (overrides SPECULA_DB_PATH env)")
	jsonLogFlag := flag.Bool("json-log", false, "Enable structured JSON logging (overrides SPECULA_JSON_LOG env)")
	versionFlag := flag.Bool("version", false, "Print application version and exit")

	flag.Parse()

	if *versionFlag {
		fmt.Printf("Specula Ping Monitor v%s\n", Version)
		return nil
	}

	// 2. Load configuration from environment and optional .env file
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}

	// Override config defaults with flags if specified
	if *targetsFlag != "" {
		var targets []string
		for _, t := range strings.Split(*targetsFlag, ",") {
			t = strings.TrimSpace(t)
			if t != "" {
				targets = append(targets, t)
			}
		}
		cfg.Targets = targets
	}
	if *addrFlag != "" {
		cfg.Addr = *addrFlag
	}
	if *dbPathFlag != "" {
		cfg.DBPath = *dbPathFlag
	}

	// 3. Configure Structured Logging
	var handler slog.Handler
	if *jsonLogFlag || cfg.JSONLog {
		handler = slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})
	} else {
		handler = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})
	}
	slog.SetDefault(slog.New(handler))

	slog.Info("Initializing Specula Ping Monitor...", "version", Version)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 4. Initialize SQLite Database
	database, err := db.New(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("initialize database: %w", err)
	}
	defer func() {
		slog.Info("Closing SQLite database...")
		if err := database.Close(); err != nil {
			slog.Error("Close SQLite database", "error", err)
		}
	}()

	// Seed default targets into the database if the database is currently empty
	if len(cfg.Targets) > 0 {
		if err := database.SeedDefaultHosts(ctx, cfg.Targets); err != nil {
			slog.Warn("Failed to seed default hosts", "error", err)
		}
	}

	// Check if we have targets present
	existingHosts, err := database.GetHosts(ctx)
	if err != nil {
		return fmt.Errorf("query database targets: %w", err)
	}
	if len(existingHosts) == 0 {
		slog.Warn("No targets currently saved in SQLite database. Add targets using the dashboard UI.")
	}

	// 5. Select storage provider and inject dependencies
	var prov provider.MetricProvider
	if *influxFlag {
		slog.Info("Storage Backend: InfluxDB Line Protocol")
		if cfg.InfluxURL == "" || cfg.InfluxToken == "" || cfg.InfluxOrg == "" || cfg.InfluxBucket == "" {
			return errors.New("InfluxDB requires INFLUX_URL, INFLUX_TOKEN, INFLUX_ORG, and INFLUX_BUCKET")
		}
		influxProv, err := provider.NewInfluxProvider(database, cfg.InfluxURL, cfg.InfluxToken, cfg.InfluxOrg, cfg.InfluxBucket)
		if err != nil {
			return fmt.Errorf("initialize InfluxDB provider: %w", err)
		}
		prov = influxProv
	} else {
		slog.Info("Storage Backend: In-Memory JSON API")
		prov = provider.NewJSONAPIProvider(database)
	}

	handlerHTTP, err := shttp.NewHandler(database, prov, Version)
	if err != nil {
		return fmt.Errorf("initialize HTTP handler: %w", err)
	}

	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Addr, err)
	}
	server := &http.Server{
		Handler:           shttp.NewRouter(handlerHTTP),
		ReadHeaderTimeout: 5 * time.Second,
	}

	monitorCtx, cancelMonitor := context.WithCancel(ctx)
	monitor := ping.NewMonitor(database, prov, cfg.PingInterval, cfg.PingTimeout, cfg.PingCount)
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		monitor.Start(monitorCtx)
	}()
	defer func() {
		cancelMonitor()
		<-monitorDone
	}()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()
	slog.Info("HTTP server listening", "addr", listener.Addr())

	var errServe error
	select {
	case <-ctx.Done():
		stop()
		slog.Info("Received shutdown signal")
	case errServe = <-serveErr:
	}

	cancelMonitor()
	errShutdown := shutdownHTTP(server)
	if errServe == nil {
		errServe = <-serveErr
	}
	if errors.Is(errServe, http.ErrServerClosed) {
		return errShutdown
	}
	return errors.Join(fmt.Errorf("serve HTTP: %w", errServe), errShutdown)
}

func shutdownHTTP(server *http.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		return errors.Join(fmt.Errorf("shut down HTTP server: %w", err), server.Close())
	}
	return nil
}
