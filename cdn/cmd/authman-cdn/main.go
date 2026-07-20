package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/RoselleMC/authman/cdn/internal/agent"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	config, err := agent.LoadConfig()
	if err != nil {
		logger.Error("failed to load CDN config", "error", err)
		os.Exit(1)
	}
	app, err := agent.New(config, logger)
	if err != nil {
		logger.Error("failed to initialize CDN agent", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := app.Run(ctx); err != nil {
		logger.Error("CDN agent stopped with an error", "error", err)
		os.Exit(1)
	}
}
