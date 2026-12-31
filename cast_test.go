package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestCast runs the real cast binary, because it's stricter about answers than our own decoder.
func TestCast(t *testing.T) {
	t.Parallel()
	cast, err := exec.LookPath("cast")
	if err != nil {
		t.Skip("cast isn't installed, get it from https://getfoundry.sh")
	}
	const transferEvent = "Transfer(address indexed,address indexed,uint256)"
	full := []string{row(0, usdc, transfer), row(1, other, transfer), row(2, usdc, approval)}
	inBlock := func(extra ...string) []string {
		return append([]string{"logs", "--json", "--from-block", "100", "--to-block", "100"}, extra...)
	}
	tests := []struct {
		name     string
		args     []string
		missing  int
		fallback bool
		want     string
		indexes  string
		wantErr  string
	}{
		{name: "chain id", args: []string{"chain-id"}, want: "1"},
		{name: "block number", args: []string{"block-number"}, want: "100"},
		{name: "every log", args: inBlock(), indexes: "0x0 0x1 0x2"},
		{name: "latest", args: []string{"logs", "--json", "--from-block", "latest", "--to-block", "latest"}, indexes: "0x0 0x1 0x2"},
		{name: "one address", args: inBlock("--address", usdc), indexes: "0x0 0x2"},
		{name: "two addresses", args: inBlock("--address", usdc, "--address", other), indexes: "0x0 0x1 0x2"},
		{name: "event signature", args: inBlock(transferEvent), indexes: "0x0 0x1"},
		{name: "address and event", args: inBlock("--address", usdc, transferEvent), indexes: "0x0"},
		{name: "raw rpc", args: []string{"rpc", "eth_getLogs", `{"fromBlock":"0x64","toBlock":"0x64"}`}, indexes: "0x0 0x1 0x2"},
		{name: "incomplete block", args: inBlock(), missing: 1, wantErr: "documents in block 100"},
		{name: "no range means all history", args: []string{"logs", "--json", "--address", usdc}, wantErr: "range is over 50 blocks"},
		{name: "unsupported", args: []string{"balance", usdc}, wantErr: "method not supported: eth_getBalance"},
		{name: "unsupported uses fallback", args: []string{"balance", usdc}, fallback: true, want: "42"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := &server{host: &hostClient{url: fakeHost(t, 2+len(full)+tt.missing, full), prefix: "Ethereum__Mainnet", http: http.DefaultClient}, chainID: 1, http: http.DefaultClient, maxBlocks: 50}
			if tt.fallback {
				s.fallbacks = []string{fakeNode(t)}
			}
			srv := httptest.NewServer(s)
			t.Cleanup(srv.Close)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, cast, slices.Concat(tt.args, []string{"--rpc-url", srv.URL})...)
			// Away from the repo, so a foundry.toml can't change the result.
			cmd.Dir = t.TempDir()
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()

			// With --json, cast prints its errors on stdout.
			output := stdout.String() + stderr.String()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(output, tt.wantErr) {
					t.Fatalf("err = %v, output = %s, want an error with %q", err, output, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("cast: %v\n%s", err, output)
			}
			if tt.want != "" {
				if got := strings.TrimSpace(stdout.String()); got != tt.want {
					t.Errorf("output = %q, want %q", got, tt.want)
				}
				return
			}
			var logs []rpcLog
			if err := json.Unmarshal(stdout.Bytes(), &logs); err != nil {
				t.Fatalf("decode %s: %v", stdout.String(), err)
			}
			var got []string
			for _, l := range logs {
				got = append(got, l.LogIndex)
			}
			if strings.Join(got, " ") != tt.indexes {
				t.Errorf("log indexes = %v, want %q", got, tt.indexes)
			}
		})
	}
}

// fakeNode answers every call with 42 and the caller's id, which cast checks.
func fakeNode(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req rpcRequest
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x2a"}`, req.ID)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
