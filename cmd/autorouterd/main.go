package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"autorouterd/standalone"
)

func main() {
	cfg, err := resolveStartupConfig(os.Args[1:], os.LookupEnv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "autorouterd config error: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	svc := standalone.NewService(cfg)
	svc.StartCatalogSync(ctx)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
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

	build, config := svc.Version()
	fmt.Fprintf(os.Stdout, "autorouterd listening on %s (gateway=%s, build=%s, config=%s)\n", cfg.ListenAddr, cfg.GatewayBaseURL, build, config)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "autorouterd server error: %v\n", err)
		os.Exit(1)
	}
}

// resolveStartupConfig 按「命令行参数 > 环境变量 > 配置文件 > 默认值」顺序合并运行配置。
func resolveStartupConfig(args []string, lookupEnv func(string) (string, bool)) (standalone.Config, error) {
	fs := flag.NewFlagSet("autorouterd", flag.ContinueOnError)
	configPath := fs.String("config", "", "Optional JSON config file path (or AUTOROUTER_CONFIG)")
	listenAddr := fs.String("listen", ":8310", "HTTP listen address (or AUTOROUTER_LISTEN)")
	gatewayURL := fs.String("gateway-url", "http://127.0.0.1:3000", "Gateway base URL for catalog pull (or AUTOROUTER_GATEWAY_URL)")
	catalogToken := fs.String("catalog-token", "", "Bearer token for GET /api/autorouter/catalog (or AUTOROUTER_CATALOG_TOKEN)")
	catalogInterval := fs.Duration("catalog-interval", 15*time.Second, "Catalog pull interval (or AUTOROUTER_CATALOG_INTERVAL)")
	serverAPIKey := fs.String("api-key", "", "Optional Bearer key required on POST /v1/route (or AUTOROUTER_SERVER_API_KEY)")
	jevEndpoint := fs.String("jev-endpoint", "", "JEV classifier endpoint URL (or JEV_ENDPOINT)")
	jevModel := fs.String("jev-model", "", "JEV classifier model (or JEV_MODEL)")
	jevAPIKey := fs.String("jev-api-key", "", "JEV classifier API key (or JEV_API_KEY)")
	jevTimeout := fs.Duration("jev-timeout", 4*time.Second, "JEV classify timeout (or JEV_TIMEOUT)")
	feedbackSampleRate := fs.Float64("feedback-sample-rate", 0, "Probability (0..1) to request feedback links on eligible replies (or AUTOROUTER_FEEDBACK_SAMPLE_RATE)")
	if err := fs.Parse(args); err != nil {
		return standalone.Config{}, err
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	cfg := standalone.Config{
		ListenAddr:      ":8310",
		GatewayBaseURL:  "http://127.0.0.1:3000",
		CatalogInterval: 15 * time.Second,
		JevTimeout:      4 * time.Second,
	}

	effectiveConfigPath := strings.TrimSpace(*configPath)
	if !explicit["config"] {
		if v, ok := lookupNonEmpty(lookupEnv, "AUTOROUTER_CONFIG"); ok {
			effectiveConfigPath = v
		}
	}
	if effectiveConfigPath != "" {
		if err := standalone.LoadConfigFile(effectiveConfigPath, &cfg); err != nil {
			return standalone.Config{}, err
		}
	}

	if v, ok := lookupNonEmpty(lookupEnv, "AUTOROUTER_LISTEN"); ok {
		cfg.ListenAddr = v
	}
	if v, ok := lookupNonEmpty(lookupEnv, "AUTOROUTER_GATEWAY_URL"); ok {
		cfg.GatewayBaseURL = v
	}
	if v, ok := lookupNonEmpty(lookupEnv, "AUTOROUTER_CATALOG_TOKEN", "AUTOROUTER_CATALOG_API_KEY"); ok {
		cfg.CatalogToken = v
	}
	if d, ok, err := lookupDuration(lookupEnv, "AUTOROUTER_CATALOG_INTERVAL"); err != nil {
		return standalone.Config{}, err
	} else if ok {
		cfg.CatalogInterval = d
	}
	if v, ok := lookupNonEmpty(lookupEnv, "AUTOROUTER_SERVER_API_KEY"); ok {
		cfg.ServerAPIKey = v
	}
	if v, ok := lookupNonEmpty(lookupEnv, "JEV_ENDPOINT"); ok {
		cfg.JevEndpoint = v
	}
	if v, ok := lookupNonEmpty(lookupEnv, "JEV_MODEL"); ok {
		cfg.JevModel = v
	}
	if v, ok := lookupNonEmpty(lookupEnv, "JEV_API_KEY"); ok {
		cfg.JevAPIKey = v
	}
	if d, ok, err := lookupDuration(lookupEnv, "JEV_TIMEOUT"); err != nil {
		return standalone.Config{}, err
	} else if ok {
		cfg.JevTimeout = d
	}
	if raw, ok := lookupNonEmpty(lookupEnv, "AUTOROUTER_FEEDBACK_SAMPLE_RATE"); ok {
		rate, err := strconv.ParseFloat(raw, 64)
		if err != nil || rate < 0 || rate > 1 {
			return standalone.Config{}, fmt.Errorf("invalid AUTOROUTER_FEEDBACK_SAMPLE_RATE: %q (must be between 0 and 1)", raw)
		}
		cfg.FeedbackSampleRate = rate
	}

	if explicit["listen"] {
		cfg.ListenAddr = strings.TrimSpace(*listenAddr)
	}
	if explicit["gateway-url"] {
		cfg.GatewayBaseURL = strings.TrimSpace(*gatewayURL)
	}
	if explicit["catalog-token"] {
		cfg.CatalogToken = strings.TrimSpace(*catalogToken)
	}
	if explicit["catalog-interval"] {
		cfg.CatalogInterval = *catalogInterval
	}
	if explicit["api-key"] {
		cfg.ServerAPIKey = strings.TrimSpace(*serverAPIKey)
	}
	if explicit["jev-endpoint"] {
		cfg.JevEndpoint = strings.TrimSpace(*jevEndpoint)
	}
	if explicit["jev-model"] {
		cfg.JevModel = strings.TrimSpace(*jevModel)
	}
	if explicit["jev-api-key"] {
		cfg.JevAPIKey = strings.TrimSpace(*jevAPIKey)
	}
	if explicit["jev-timeout"] {
		cfg.JevTimeout = *jevTimeout
	}
	if explicit["feedback-sample-rate"] {
		if *feedbackSampleRate < 0 || *feedbackSampleRate > 1 {
			return standalone.Config{}, fmt.Errorf("invalid -feedback-sample-rate: %v (must be between 0 and 1)", *feedbackSampleRate)
		}
		cfg.FeedbackSampleRate = *feedbackSampleRate
	}

	return cfg, nil
}

func lookupNonEmpty(lookupEnv func(string) (string, bool), names ...string) (string, bool) {
	if lookupEnv == nil {
		return "", false
	}
	for _, name := range names {
		if raw, ok := lookupEnv(name); ok {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				return trimmed, true
			}
		}
	}
	return "", false
}

func lookupDuration(lookupEnv func(string) (string, bool), name string) (time.Duration, bool, error) {
	raw, ok := lookupNonEmpty(lookupEnv, name)
	if !ok {
		return 0, false, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false, fmt.Errorf("invalid duration for %s: %q", name, raw)
	}
	return d, true, nil
}
