package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mr-anvesh/forge/server/internal/config"
	"github.com/mr-anvesh/forge/server/internal/devices"
	"github.com/mr-anvesh/forge/server/internal/github"
	"github.com/mr-anvesh/forge/server/internal/service"
	"github.com/mr-anvesh/forge/server/internal/store"
	"github.com/mr-anvesh/forge/server/internal/telemetry"
	"github.com/mr-anvesh/forge/server/internal/web"
	"github.com/mr-anvesh/forge/server/migrations"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		slog.Error("forge-server failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) != 1 || (args[0] != "start" && args[0] != "migrate") {
		return fmt.Errorf("usage: forge-server start|migrate")
	}
	migrateOnly := args[0] == "migrate"
	cfg, err := config.Load(os.Getenv, migrateOnly)
	if err != nil {
		return err
	}
	dbConfig, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return errors.New("invalid FORGE_DATABASE_URL")
	}
	dbConfig.ConnConfig.ConnectTimeout = 5 * time.Second
	pool, err := pgxpool.NewWithConfig(ctx, dbConfig)
	if err != nil {
		return errors.New("failed to initialize PostgreSQL pool")
	}
	defer pool.Close()
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := pool.Ping(startup); err != nil {
		return errors.New("cannot connect to PostgreSQL; check database service and FORGE_DATABASE_URL")
	}
	if err := migrations.Apply(startup, pool); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	cancel()
	slog.Info("database ready")
	if migrateOnly {
		return nil
	}

	shutdown, err := telemetry.Start(ctx)
	if err != nil {
		return err
	}
	defer shutdown()
	agent := &devices.Gateway{DeviceID: cfg.DeviceID, Token: cfg.Token, Sessions: store.Presence{DB: pool}, Now: time.Now}
	modules := []web.Register{web.Metrics(pool, cfg.MetricsToken)}
	if cfg.OperatorToken != "" {
		agent.Registry = &devices.Registry{DB: pool, OperatorToken: cfg.OperatorToken}
		modules = append(modules, agent.Registry.Register)
	}
	workers := map[string]service.Worker{}
	if agent.Registry != nil {
		workers["diagnostics"] = agent.Registry.ExpireDiagnostics
	}
	if cfg.GitHub != nil {
		app, err := github.New(*cfg.GitHub, pool)
		if err != nil {
			return err
		}
		modules = append(modules, app.Register)
		workers["github"] = app.Run
		if len(cfg.GitHub.NetworkSets) > 0 {
			network, err := app.StartNetwork(ctx)
			if err != nil {
				return err
			}
			agent.Registry.Network = network.Dispatch
			agent.Registry.InventoryChanged = network.InventoryChanged
			workers["github"] = network.Run
		} else if cfg.GitHub.PilotSet != 0 {
			pilot, err := app.StartPilot(ctx)
			if err != nil {
				return err
			}
			agent.Registry.Dispatch = pilot.Dispatch
			workers["pilot"] = pilot.Run
		}
		slog.Info("GitHub discovery enabled", "network_sets", cfg.GitHub.NetworkSets, "pilot_set", cfg.GitHub.PilotSet, "webhooks", cfg.GitHub.WebhookSecret != "")
	}
	workers["http"] = func(ctx context.Context) error {
		return web.Serve(ctx, cfg, pool.Ping, agent, modules...)
	}
	return service.Run(ctx, workers)
}
