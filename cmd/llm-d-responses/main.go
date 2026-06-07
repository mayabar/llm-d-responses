// llm-d-responses is a stateful proxy in front of vLLM's stateless /v1/responses
// endpoint. Stage 1, Option A: in-memory linked-chain store.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-logr/stdr"
	"github.com/llm-d/llm-d-responses/pkg/api"
	"github.com/llm-d/llm-d-responses/pkg/config"
	"github.com/llm-d/llm-d-responses/pkg/proxy"
	"github.com/llm-d/llm-d-responses/pkg/store"
	"github.com/llm-d/llm-d-responses/pkg/vllm"
)

func main() {
	stdLogger := log.New(os.Stderr, "llm-d-responses ", log.LstdFlags|log.Lmicroseconds)
	logger := stdr.New(stdLogger)

	cfg, err := config.Load(os.Args[1:])
	if err != nil {
		stdLogger.Fatalf("%v", err)
	}

	switch cfg.LogLevel {
	case "trace":
		stdr.SetVerbosity(2)
	case "debug":
		stdr.SetVerbosity(1)
	default:
		stdr.SetVerbosity(0)
	}

	var chainStore store.Store
	var storeErr error
	switch cfg.StorageBackend {
	case config.StorageSQLite:
		if cfg.Mode == config.ModeSnapshot {
			chainStore, storeErr = store.NewSnapshotSQLiteStore(cfg.DBPath, logger)
		} else {
			chainStore, storeErr = store.NewChainSQLiteStore(cfg.DBPath, logger)
		}
		if storeErr != nil {
			stdLogger.Fatalf("Failed to open SQLite store: %v", storeErr)
		}
	default:
		if cfg.Mode == config.ModeSnapshot {
			chainStore = store.NewSnapshotInMemoryStore(logger)
		} else {
			chainStore = store.NewChainInMemoryStore(logger)
		}
	}
	vllmClient := vllm.New(cfg.VLLMBaseURL, nil, vllm.Config{}, logger)
	p := proxy.New(chainStore, vllmClient, logger)
	srv := api.NewServer(p, logger)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	go func() {
		<-ctx.Done()
		logger.Info("shutting down")
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutCancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	logger.Info("listening", "addr", cfg.ListenAddr, "vllm", cfg.VLLMBaseURL, "mode", cfg.Mode)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		stdLogger.Fatalf("Failed to serve: %v", err)
	}
}
