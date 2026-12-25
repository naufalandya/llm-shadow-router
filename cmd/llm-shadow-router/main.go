package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/naufalandya/llm-shadow-router/internal/benchmark"
	"github.com/naufalandya/llm-shadow-router/internal/domain"
	"github.com/naufalandya/llm-shadow-router/internal/proxy"
	"github.com/naufalandya/llm-shadow-router/internal/store"
)

const version = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "serve":
		if err := runServe(os.Args[2:]); err != nil {
			log.Fatalf("serve failed: %v", err)
		}
	case "benchmark":
		if err := runBenchmark(os.Args[2:]); err != nil {
			log.Fatalf("benchmark failed: %v", err)
		}
	case "version", "--version", "-v":
		fmt.Printf("llm-shadow-router %s\n", version)
	case "help", "--help", "-h":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", os.Args[1])
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Println(`llm-shadow-router - Zero-Latency OpenAI-Compatible Shadow Proxy & Migration FinOps Engine

Usage:
  llm-shadow-router serve --config <path> [--listen :8080]
  llm-shadow-router benchmark [--requests 300] [--concurrency 15] [--out-dir reports]
  llm-shadow-router version`)
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	configPath := fs.String("config", "configs/routes.example.json", "Path to JSON route configuration file")
	listenOverride := fs.String("listen", "", "Optional listen address override (e.g. :8080)")
	windowSize := fs.Int("window", 10000, "Per-route rolling latency sample capacity")
	if err := fs.Parse(args); err != nil {
		return err
	}

	raw, err := os.ReadFile(*configPath)
	if err != nil {
		return fmt.Errorf("read config %q: %w", *configPath, err)
	}

	var cfg domain.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return fmt.Errorf("parse config %q: %w", *configPath, err)
	}
	if *listenOverride != "" {
		cfg.ListenAddr = *listenOverride
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = ":8080"
	}

	metricsStore := store.New(*windowSize)
	proxySrv, err := proxy.NewServer(cfg, metricsStore)
	if err != nil {
		return fmt.Errorf("initialize proxy: %w", err)
	}

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           proxySrv,
		ReadHeaderTimeout: 10 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("llm-shadow-router listening on %s (%d routes, workers=%d, queue=%d)",
			cfg.ListenAddr, len(cfg.Routes), cfg.WorkerCount, cfg.QueueSize)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-sigCtx.Done():
		log.Printf("shutting down gracefully...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("http shutdown: %w", err)
		}
		if err := proxySrv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shadow pool drain: %w", err)
		}
		log.Printf("shutdown complete (processed=%d, dropped=%d)", proxySrv.Pool().Processed(), proxySrv.Pool().Dropped())
		return nil
	}
}

func runBenchmark(args []string) error {
	fs := flag.NewFlagSet("benchmark", flag.ContinueOnError)
	requests := fs.Int("requests", 300, "Total concurrent HTTP requests to push through the live proxy")
	concurrency := fs.Int("concurrency", 15, "Number of concurrent HTTP caller goroutines")
	outDir := fs.String("out-dir", "reports", "Directory to write Markdown and JSON migration reports")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	res, err := benchmark.Run(ctx, benchmark.Options{
		TotalRequests: *requests,
		Concurrency:   *concurrency,
		OutDir:        *outDir,
	})
	if err != nil {
		return err
	}

	fmt.Printf("Completed %d live HTTP requests in %s (concurrency=%d)\n",
		res.Bundle.TotalRequests, res.WallDuration.Round(time.Millisecond), *concurrency)
	fmt.Printf("Global proxy overhead: p50=%.0fus p95=%.0fus p99=%.0fus (dropped=%d)\n",
		res.Bundle.GlobalProxyOverhead.P50Us,
		res.Bundle.GlobalProxyOverhead.P95Us,
		res.Bundle.GlobalProxyOverhead.P99Us,
		res.Bundle.TotalDroppedShadow,
	)
	fmt.Printf("Safe actionable monthly savings (MIGRATE routes): $%.2f/mo\n\n",
		res.Bundle.TotalProjectedMonthlySavingsUSD)

	for _, r := range res.Bundle.Routes {
		fmt.Printf("  %-18s | %-11s | schema_reg=%4.1f%% | agree=%.3f | refusal_drift=%4.1f%% | savings=$%8.0f/mo\n",
			r.Route,
			r.Recommendation,
			r.SchemaRegressionRate*100,
			r.AvgSemanticAgreement,
			r.RefusalMismatchRate*100,
			r.ProjectedMonthlySavingsUSD,
		)
	}
	fmt.Printf("\nReports written:\n  - %s\n  - %s\n", res.MarkdownPath, res.JSONPath)
	return nil
}
