// Command shinzo-rpc-prototype answers a few Ethereum style JSON-RPC calls from a Shinzo host.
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
	networkName := flag.String("network", "ethereum-mainnet", "chain to serve: "+networkNames()+", or a collection prefix like Celo__Mainnet with -chain-id")
	chainID := flag.Uint64("chain-id", 0, "chain ID, only needed when -network is a prefix")
	host := flag.String("host", "https://host01.infra.shinzo.network:8443/api/v0/graphql", "GraphQL URL of a Shinzo host that has the network")
	var fallbacks []string
	flag.Func("fallback", "optional RPC `URL` on the same network for calls Shinzo can't answer, repeat it to add more", func(s string) error {
		fallbacks = append(fallbacks, s)
		return checkURL(s)
	})
	var signers []string
	flag.Func("signer", "public `KEY` of a generator to trust, repeat it to add more (default: the known ones for Ethereum mainnet)", func(s string) error {
		signers = append(signers, s)
		return nil
	})
	minSigners := flag.Int("min-signers", 0, "how many trusted signers must agree on a block (default: more than two thirds)")
	oneAtATime := flag.Bool("one-at-a-time", false, "use the first fallback that answers, instead of asking all of them and comparing")
	maxBlocks := flag.Uint64("max-blocks", 50, "most blocks one eth_getLogs call may cover")
	flag.Parse()

	chain, err := findNetwork(*networkName, *chainID)
	if err != nil {
		return fmt.Errorf("-network: %w", err)
	}
	if err := checkURL(*host); err != nil {
		return fmt.Errorf("-host: %w", err)
	}

	if len(signers) == 0 {
		signers = defaultSigners[chain.prefix]
	}
	trusted, err := newTrust(signers, *minSigners)
	if err != nil {
		return fmt.Errorf("-signer or -min-signers: %w", err)
	}
	if *maxBlocks == 0 {
		return errors.New("-max-blocks must be above 0")
	}

	client := &http.Client{Timeout: 30 * time.Second}
	handler := &server{
		host:       &hostClient{url: *host, prefix: chain.prefix, http: client, trust: trusted},
		chainID:    chain.chainID,
		fallbacks:  fallbacks,
		oneAtATime: *oneAtATime,
		http:       client,
		maxBlocks:  *maxBlocks,
	}
	srv := &http.Server{
		Addr:              *listen,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := handler.checkFallbacks(ctx); err != nil {
		return err
	}
	if _, err := handler.host.head(ctx); err != nil {
		slog.Warn("host has no data for this network right now", "network", chain.prefix, "err", err)
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("listening", "network", chain.prefix, "chain_id", chain.chainID, "addr", *listen, "host", *host, "signers", len(trusted.signers), "min_signers", trusted.need, "fallbacks", len(fallbacks), "one_at_a_time", *oneAtATime)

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
