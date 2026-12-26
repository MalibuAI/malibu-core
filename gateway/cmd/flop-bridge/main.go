package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/augstar/macprovider-gateway/internal/flopbridge"
)

func main() {
	configPath := flag.String("config", "flop-bridge.yaml", "path to flop-bridge YAML configuration")
	listenOverride := flag.String("listen", "", "optional listen address override (host:port)")
	flag.Parse()

	logger := log.New(os.Stdout, "", log.LstdFlags)

	cfg, err := flopbridge.LoadConfig(*configPath)
	if err != nil {
		logger.Fatalf("flop-bridge config error: %v", err)
	}
	if strings.TrimSpace(*listenOverride) != "" {
		cfg.Listen = strings.TrimSpace(*listenOverride)
		if err := cfg.Validate(); err != nil {
			logger.Fatalf("flop-bridge listen override invalid: %v", err)
		}
	}

	srvHandler, err := flopbridge.NewServer(cfg, nil, nil, logger)
	if err != nil {
		logger.Fatalf("flop-bridge init error: %v", err)
	}

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srvHandler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      time.Duration(cfg.Session.TimeoutSeconds+30) * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Printf("flop-bridge listening on %s network=%s models=%d", cfg.Listen, cfg.Network, len(cfg.Models))
		errCh <- httpSrv.ListenAndServe()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			logger.Fatalf("flop-bridge server error: %v", err)
		}
	case sig := <-sigCh:
		logger.Printf("flop-bridge shutting down on signal %v", sig)
		httpCtx, httpCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := httpSrv.Shutdown(httpCtx); err != nil {
			logger.Printf("flop-bridge graceful HTTP shutdown error: %v", err)
		}
		httpCancel()
		poolCtx, poolCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer poolCancel()
		if err := srvHandler.Close(poolCtx); err != nil {
			logger.Printf("flop-bridge pool shutdown error: %v", err)
		}
	}
}
