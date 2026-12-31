package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestFindNetwork(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		network string
		chainID uint64
		want    network
		wantErr string
	}{
		{name: "known", network: "base-mainnet", want: network{prefix: "Base__Mainnet", chainID: 8453}},
		{name: "known with its ID", network: "ethereum-sepolia", chainID: 11155111, want: network{prefix: "Ethereum__Sepolia", chainID: 11155111}},
		{name: "known with another ID", network: "base-mainnet", chainID: 1, wantErr: "has chain ID 8453"},
		{name: "custom", network: "Celo__Mainnet", chainID: 42220, want: network{prefix: "Celo__Mainnet", chainID: 42220}},
		{name: "custom without ID", network: "Celo__Mainnet", wantErr: "needs -chain-id"},
		{name: "typo", network: "base-mainet", wantErr: "unknown network"},
		{name: "not a safe prefix", network: "Celo__Mainnet{", chainID: 1, wantErr: "unknown network"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := findNetwork(tt.network, tt.chainID)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("got %+v, %v, want %+v", got, err, tt.want)
			}
		})
	}
	for name, n := range networks {
		if !prefixRe.MatchString(n.prefix) || n.chainID == 0 {
			t.Errorf("%s is badly set up: %+v", name, n)
		}
	}
}

// TestNetworkCollections checks that no query touches another network's collections.
func TestNetworkCollections(t *testing.T) {
	t.Parallel()
	host := fakeHost(t, 3, []string{row(0, usdc, transfer)})
	collection := regexp.MustCompile(`\w+__\w+`)
	seen := make(chan string, 20)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		for _, name := range collection.FindAllString(string(body), -1) {
			seen <- name
		}
		raw, err := postJSON(r.Context(), http.DefaultClient, postInput{url: host, body: body})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(proxy.Close)

	s := &server{host: &hostClient{url: proxy.URL, prefix: "Base__Mainnet", http: http.DefaultClient}, chainID: 8453, maxBlocks: 50}
	for call, want := range map[string]string{
		`"eth_chainId","params":[]`:   `"result":"0x2105"`,
		`"eth_getLogs","params":[{}]`: `"logIndex":"0x0"`,
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":`+call+`}`)))
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s = %s, want %s", call, rec.Body, want)
		}
	}
	close(seen)
	got := map[string]bool{}
	for name := range seen {
		got[name] = true
	}
	for _, table := range []string{"Block", "BlockSignature", "Log", "Transaction", "AccessListEntry"} {
		if !got["Base__Mainnet__"+table] {
			t.Errorf("never asked for %s", table)
		}
		delete(got, "Base__Mainnet__"+table)
	}
	if len(got) > 0 {
		t.Errorf("asked for other collections: %v", got)
	}
}

func TestCheckFallbacks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		answers []string
		wantErr string
	}{
		{name: "none"},
		{name: "same chain", answers: []string{`"result":"0x2105"`}},
		{name: "down is allowed", answers: []string{""}},
		{name: "error is allowed", answers: []string{`"error":{"code":1,"message":"no"}`}},
		{name: "second is on mainnet", answers: []string{`"result":"0x2105"`, `"result":"0x1"`}, wantErr: "fallback 2 is on chain 0x1, want 0x2105"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := &server{chainID: 8453, http: http.DefaultClient}
			for _, answer := range tt.answers {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if answer == "" {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,%s}`, answer)
				}))
				t.Cleanup(srv.Close)
				s.fallbacks = append(s.fallbacks, srv.URL)
			}
			err := s.checkFallbacks(t.Context())
			if tt.wantErr == "" && err != nil {
				t.Errorf("err = %v", err)
			}
			if tt.wantErr != "" && (err == nil || err.Error() != tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
