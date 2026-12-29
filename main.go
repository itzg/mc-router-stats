package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/itzg/go-flagsfiller"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sirupsen/logrus"
)

type Config struct {
	Bind         string `default:"127.0.0.1:8080" usage:"The host:port to serve /webhook, /metrics, and /healthz"`
	WebhookToken string `usage:"If set, webhook requests must include the header 'Authorization: Bearer <token>'"`
	Debug        bool   `usage:"Enable debug logs"`

	Stats StatsConfig `flatten:"true"`
}

type StatsConfig struct {
	MetricsPlayers  bool          `usage:"Expose metrics labeled by player name"`
	Players         []string      `usage:"If set, only these players get their own label; all others are aggregated"`
	Servers         []string      `usage:"If set, only these server addresses get their own label; all others are aggregated"`
	MaxPlayerSeries int           `default:"500" usage:"Maximum number of player+server label combinations; the excess is aggregated"`
	MaxServers      int           `default:"50" usage:"Maximum number of server labels, when -servers is not set; the excess is aggregated"`
	IdleTimeout     time.Duration `default:"1h" usage:"Remove the series of players and servers that have been idle this long"`
	MaxSessions     int           `default:"10000" usage:"Maximum number of concurrent sessions to track"`
	SessionTtl      time.Duration `default:"24h" usage:"Forget a session after this long, in case its disconnect event was lost"`
}

func (c StatsConfig) validate() error {
	if c.MaxPlayerSeries < 0 || c.MaxServers < 0 || c.MaxSessions < 0 {
		return errors.New("maximums cannot be negative")
	}
	if c.IdleTimeout <= 0 || c.SessionTtl <= 0 {
		return errors.New("idle timeout and session TTL must be positive")
	}
	return nil
}

func main() {
	var config Config
	if err := flagsfiller.Parse(&config, flagsfiller.WithEnv("")); err != nil {
		logrus.Fatal(err)
	}
	if config.Debug {
		logrus.SetLevel(logrus.DebugLevel)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, config); err != nil {
		logrus.Fatal(err)
	}
}

func run(ctx context.Context, config Config) error {
	if err := config.Stats.validate(); err != nil {
		return err
	}

	stats := NewStats(config.Stats)
	registry := prometheus.NewRegistry()
	registry.MustRegister(stats, collectors.NewGoCollector())

	mux := http.NewServeMux()
	mux.Handle("POST /webhook", webhookHandler(stats, config.WebhookToken))
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	server := &http.Server{
		Addr:              config.Bind,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       time.Minute,
	}

	go stats.PruneEvery(ctx, time.Minute)

	failed := make(chan error, 1)
	go func() {
		failed <- server.ListenAndServe()
	}()
	logrus.WithField("bind", config.Bind).Info("Listening")

	select {
	case err := <-failed:
		return fmt.Errorf("serving HTTP: %w", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	}
}
