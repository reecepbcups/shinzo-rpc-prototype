// Command shinzo-rpc-prototype answers a few Ethereum JSON-RPC calls from a Shinzo host.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		slog.Error("stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:8599", "address to listen on")
	host := flag.String("host", "https://host01.infra.shinzo.network:8443/api/v0/graphql", "GraphQL URL of a Shinzo host")
	var fallbacks []string
	flag.Func("fallback", "optional Ethereum RPC `URL` for calls Shinzo can't answer, repeat it to add more", func(s string) error {
		fallbacks = append(fallbacks, s)
		return checkURL(s)
	})
	oneAtATime := flag.Bool("one-at-a-time", false, "use the first fallback that answers, instead of asking all of them and comparing")
	maxBlocks := flag.Uint64("max-blocks", 50, "most blocks one eth_getLogs call may cover")
	flag.Parse()

	if err := checkURL(*host); err != nil {
		return fmt.Errorf("-host: %w", err)
	}

	if *maxBlocks == 0 {
		return errors.New("-max-blocks must be above 0")
	}

	client := &http.Client{Timeout: 30 * time.Second}
	srv := &http.Server{
		Addr: *listen,
		Handler: &server{
			host:       &hostClient{url: *host, http: client},
			fallbacks:  fallbacks,
			oneAtATime: *oneAtATime,
			http:       client,
			maxBlocks:  *maxBlocks,
		},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", *listen, "host", *host, "fallbacks", len(fallbacks), "one_at_a_time", *oneAtATime)

	select {
	case err := <-failed:
		return fmt.Errorf("listen: %w", err)
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

func checkURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("parse url: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be a full http or https URL")
	}
	return nil
}
