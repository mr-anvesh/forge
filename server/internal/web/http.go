package web

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/mr-anvesh/forge/server/internal/config"
	"github.com/mr-anvesh/forge/server/internal/devices"
)

type Register func(*http.ServeMux)

func Routes(ping func(context.Context) error, agent http.Handler, modules ...Register) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if ping(ctx) != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("GET /v1/agent", agent)
	for _, register := range modules {
		register(mux)
	}
	return mux
}

func Serve(ctx context.Context, cfg config.Config, ping func(context.Context) error, agent *devices.Gateway, modules ...Register) error {
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	return ServeListener(ctx, listener, cfg, ping, agent, modules...)
}

func ServeListener(ctx context.Context, listener net.Listener, cfg config.Config, ping func(context.Context) error, agent *devices.Gateway, modules ...Register) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	srv := &http.Server{
		Handler:           Routes(ping, agent, modules...),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	if cfg.Cert != "" {
		pair, err := tls.LoadX509KeyPair(cfg.Cert, cfg.Key)
		if err != nil {
			return err
		}
		srv.TLSConfig.Certificates = []tls.Certificate{pair}
		listener = tls.NewListener(listener, srv.TLSConfig)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	slog.Info("listening", "address", listener.Addr().String(), "tls", cfg.Cert != "")
	select {
	case err := <-done:
		cancel()
		_ = srv.Close()
		agent.Drain()
		return err
	case <-ctx.Done():
		drain, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		err := srv.Shutdown(drain)
		if err != nil {
			_ = srv.Close()
		}
		agent.Drain()
		if serveErr := <-done; !errors.Is(serveErr, http.ErrServerClosed) {
			return serveErr
		}
		return err
	}
}
