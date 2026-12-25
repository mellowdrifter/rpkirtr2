// This app implements RPKI RTR Version 2
// It supports both version 1 and version 2 of the protocol.

package main

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/mellowdrifter/rpkirtr2/internal/config"
	"github.com/mellowdrifter/rpkirtr2/internal/logging"
	"github.com/mellowdrifter/rpkirtr2/internal/server"
)

const (
	shutdownTimeout = 5 * time.Second
)

func main() {
	for _, arg := range os.Args[1:] {
		if arg == "-version" || arg == "--version" {
			ver, commit, goVer := server.BuildInfo()
			fmt.Printf("rpkirtr2 %s (commit: %s, go: %s)\n", ver, commit, goVer)
			return
		}
	}

	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	// Collect more aggressively than the default to keep baseline memory low.
	// Operators should set GOMEMLIMIT to ~90% of available container memory.
	// Example: GOMEMLIMIT=300MiB ./rpkirtr2
	debug.SetGCPercent(50)

	// Set up logger
	logger := logging.New(cfg.LogLevel)

	logger.Info("Starting daemon...")

	// Create and start the server
	srv := server.New(cfg, logger)

	go func() {
		if err := srv.Start(); err != nil {
			logger.Fatalf("server failed: %v", err)
		}
	}()

	// Graceful shutdown on interrupt
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	sig := <-sigCh
	logger.Infof("Signal received: %s, shutting down gracefully...", sig)

	if err := srv.Stop(shutdownTimeout); err != nil {
		logger.Errorf("Shutdown error: %v", err)
	} else {
		logger.Info("Daemon shut down cleanly")
	}
}
