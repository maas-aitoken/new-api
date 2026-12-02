package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/QuantumNous/new-api/pkg/autorouter/standalone"
)

func main() {
	configPath := flag.String("config", envOrDefault("AUTOROUTER_CONFIG", ""), "Optional JSON config file path")
	listenAddr := flag.String("listen", envOrDefault("AUTOROUTER_LISTEN", ":8310"), "HTTP listen address")
	gatewayURL := flag.String("gateway-url", envOrDefault("AUTOROUTER_GATEWAY_URL", "http://127.0.0.1:3000"), "new-api gateway base URL for catalog pull")
	catalogToken := flag.String("catalog-token", envOrDefault("AUTOROUTER_CATALOG_TOKEN", ""), "Bearer token for GET /api/autorouter/catalog")
	catalogInterval := flag.Duration("catalog-interval", envDurationOrDefault("AUTOROUTER_CATALOG_INTERVAL", 15*time.Second), "Catalog pull interval")
	serverAPIKey := flag.String("api-key", envOrDefault("AUTOROUTER_SERVER_API_KEY", ""), "Optional Bearer key required on POST /v1/route")
	jevEndpoint := flag.String("jev-endpoint", envOrDefault("JEV_ENDPOINT", ""), "JEV classifier endpoint URL")
	jevModel := flag.String("jev-model", envOrDefault("JEV_MODEL", ""), "JEV classifier model")
	jevAPIKey := flag.String("jev-api-key", envOrDefault("JEV_API_KEY", ""), "JEV classifier API key")
	jevTimeout := flag.Duration("jev-timeout", envDurationOrDefault("JEV_TIMEOUT", 4*time.Second), "JEV classify timeout")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := standalone.Config{
		GatewayBaseURL:  *gatewayURL,
		CatalogToken:    *catalogToken,
		CatalogInterval: *catalogInterval,
		ServerAPIKey:    *serverAPIKey,
		JevEndpoint:     *jevEndpoint,
		JevModel:        *jevModel,
		JevAPIKey:       *jevAPIKey,
		JevTimeout:      *jevTimeout,
	}
	if strings.TrimSpace(*configPath) != "" {
		if err := standalone.LoadConfigFile(*configPath, &cfg); err != nil {
			fmt.Fprintf(os.Stderr, "autorouterd config error: %v\n", err)
			os.Exit(1)
		}
	}
	svc := standalone.NewService(cfg)
	svc.StartCatalogSync(ctx)

	srv := &http.Server{
		Addr:              *listenAddr,
		Handler:           svc.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	fmt.Fprintf(os.Stdout, "autorouterd listening on %s (gateway=%s)\n", *listenAddr, *gatewayURL)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "autorouterd server error: %v\n", err)
		os.Exit(1)
	}
}

func envOrDefault(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

func envDurationOrDefault(name string, fallback time.Duration) time.Duration {
	if raw := strings.TrimSpace(os.Getenv(name)); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}
