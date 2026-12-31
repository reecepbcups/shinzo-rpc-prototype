package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	usdc     = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
	other    = "0xdAC17F958D2ee523a2206206994597C13D831ec7"
	transfer = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"
	approval = "0x8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925"
)

var (
	blockHash = "0x" + strings.Repeat("ab", 32)
	txHash    = "0x" + strings.Repeat("cc", 32)
)

func row(index int, address, topic string) string {
	return fmt.Sprintf(`{"address":%q,"topics":[%q],"data":"01","transactionHash":%q,"blockHash":%q,"blockNumber":100,"transactionIndex":2,"logIndex":%d,"removed":"false"}`,
		address, topic, txHash, blockHash, index)
}

func fakeHost(t *testing.T, signed int, logs []string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch q := string(body); {
		case strings.Contains(q, "logs:"):
			fmt.Fprintf(w, `{"data":{"logs":[%s],"transactions":[{"_docID":"a"}],"accessLists":[],"signatures":[{"blockHash":%q,"cidCount":%d}]}}`,
				strings.Join(logs, ","), blockHash, signed)
		case strings.Contains(q, "BlockSignature"):
			fmt.Fprint(w, `{"data":{"Ethereum__Mainnet__BlockSignature":[{"blockNumber":100}]}}`)
		default:
			fmt.Fprintf(w, `{"data":{"Ethereum__Mainnet__Block":[{"number":100,"hash":%q,"timestamp":"1700000000"}]}}`, blockHash)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestRPC(t *testing.T) {
	t.Parallel()
	full := []string{row(1, other, transfer), row(0, usdc, transfer), row(2, usdc, approval)}
	tests := []struct {
		name     string
		call     string
		unsigned bool
		missing  int
		logs     []string
		fallback bool
		source   string
		indexes  string
		code     int
	}{
		{name: "block number", call: `"eth_blockNumber","params":[]`, source: sourceShinzo},
		{name: "no filter, sorted", call: `"eth_getLogs","params":[{}]`, logs: full, source: sourceShinzo, indexes: "0x0 0x1 0x2"},
		{name: "address ignores case", call: `"eth_getLogs","params":[{"address":"` + strings.ToLower(usdc) + `"}]`, logs: full, source: sourceShinzo, indexes: "0x0 0x2"},
		{name: "address list and topic", call: `"eth_getLogs","params":[{"address":["` + usdc + `","` + other + `"],"topics":[["` + transfer + `"]]}]`, logs: full, source: sourceShinzo, indexes: "0x0 0x1"},
		{name: "null topic needs a topic there", call: `"eth_getLogs","params":[{"topics":[null,null]}]`, logs: full, source: sourceShinzo},
		{name: "by block hash", call: `"eth_getLogs","params":[{"blockHash":"` + blockHash + `"}]`, logs: full, source: sourceShinzo, indexes: "0x0 0x1 0x2"},
		{name: "empty block", call: `"eth_getLogs","params":[{}]`, source: sourceShinzo},
		{name: "logs missing entirely", call: `"eth_getLogs","params":[{}]`, missing: 3, source: sourceNone, code: codeInternal},
		{name: "last log missing", call: `"eth_getLogs","params":[{}]`, logs: []string{full[1], full[0]}, missing: 1, source: sourceNone, code: codeInternal},
		{name: "not signed yet", call: `"eth_getLogs","params":[{}]`, logs: full, unsigned: true, source: sourceNone, code: codeInternal},
		{name: "gap in logs", call: `"eth_getLogs","params":[{}]`, logs: []string{full[1], full[2]}, source: sourceNone, code: codeInternal},
		{name: "gap uses fallback", call: `"eth_getLogs","params":[{}]`, logs: []string{full[2]}, fallback: true, source: sourceFallback},
		{name: "past the newest block", call: `"eth_getLogs","params":[{"fromBlock":"0x64","toBlock":"0x65"}]`, source: sourceNone, code: codeInternal},
		{name: "older than it holds", call: `"eth_getLogs","params":[{"fromBlock":"0x60"}]`, source: sourceNone, code: codeInternal},
		{name: "backwards range", call: `"eth_getLogs","params":[{"fromBlock":"0x64","toBlock":"0x1"}]`, source: sourceNone, code: codeParams},
		{name: "bad address", call: `"eth_getLogs","params":[{"address":"0x1"}]`, source: sourceNone, code: codeParams},
		{name: "unsupported", call: `"eth_call","params":[]`, source: sourceNone, code: codeMethod},
		{name: "unsupported uses fallback", call: `"eth_call","params":[]`, fallback: true, source: sourceFallback},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			signed := 2 + len(tt.logs) + tt.missing
			if tt.unsigned {
				signed = 0
			}
			s := &server{host: &hostClient{url: fakeHost(t, signed, tt.logs), http: http.DefaultClient}, http: http.DefaultClient, maxBlocks: 50}
			if tt.fallback {
				node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, `{"jsonrpc":"2.0","id":7,"result":[]}`)
				}))
				t.Cleanup(node.Close)
				s.fallbacks = []string{node.URL}
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":`+tt.call+`}`)))

			var resp rpcResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode %s: %v", rec.Body, err)
			}
			if got := rec.Header().Get(sourceHeader); got != tt.source {
				t.Errorf("source = %q, want %q (%s)", got, tt.source, rec.Body)
			}
			if string(resp.ID) != "7" {
				t.Errorf("id = %s, want 7", resp.ID)
			}
			code := 0
			if resp.Error != nil {
				code = resp.Error.Code
			}
			if code != tt.code {
				t.Fatalf("code = %d, want %d (%s)", code, tt.code, rec.Body)
			}
			if code != 0 || !strings.Contains(tt.call, "getLogs") {
				return
			}
			var logs []rpcLog
			if err := json.Unmarshal(resp.Result, &logs); err != nil || logs == nil {
				t.Fatalf("result = %s, want a list", resp.Result)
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

func TestFallbackOrder(t *testing.T) {
	t.Parallel()
	const (
		good     = `{"jsonrpc":"2.0","id":7,"result":"0x2a"}`
		reverted = `{"jsonrpc":"2.0","id":7,"error":{"code":3,"message":"execution reverted"}}`
	)
	type node struct {
		status int
		body   string
	}
	tests := []struct {
		name   string
		nodes  []node
		source string
		want   string
		asked  string
	}{
		{name: "first answers", nodes: []node{{200, good}, {200, good}}, source: sourceFallback, want: "0x2a", asked: "0"},
		{name: "http error tries the next", nodes: []node{{403, good}, {200, good}}, source: sourceFallback, want: "0x2a", asked: "01"},
		{name: "junk tries the next", nodes: []node{{200, "<html>"}, {200, good}}, source: sourceFallback, want: "0x2a", asked: "01"},
		{name: "rpc error is an answer", nodes: []node{{200, reverted}, {200, good}}, source: sourceFallback, want: "execution reverted", asked: "0"},
		{name: "all fail", nodes: []node{{500, ""}, {429, ""}}, source: sourceNone, want: "fallback failed", asked: "01"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			asked := make(chan int, len(tt.nodes))
			s := &server{http: http.DefaultClient, oneAtATime: true}
			for i, n := range tt.nodes {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					asked <- i
					w.WriteHeader(n.status)
					fmt.Fprint(w, n.body)
				}))
				t.Cleanup(srv.Close)
				s.fallbacks = append(s.fallbacks, srv.URL)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"eth_call","params":[]}`)))

			if got := rec.Header().Get(sourceHeader); got != tt.source {
				t.Errorf("source = %q, want %q", got, tt.source)
			}
			if !strings.Contains(rec.Body.String(), tt.want) {
				t.Errorf("body = %s, want it to have %q", rec.Body, tt.want)
			}
			close(asked)
			got := ""
			for i := range asked {
				got += fmt.Sprint(i)
			}
			if got != tt.asked {
				t.Errorf("asked nodes %q, want %q", got, tt.asked)
			}
		})
	}
}

func TestFallbackAgreement(t *testing.T) {
	t.Parallel()
	const (
		down     = ""
		block    = `"result":{"number":"0x64","size":12345678901234567890}`
		reorder  = `"result":{ "size":12345678901234567890, "number":"0x64" }`
		offByOne = `"result":{"number":"0x64","size":12345678901234567891}`
		reverted = `"error":{"code":3,"message":"execution reverted"}`
		reworded = `"error":{"code":-32000,"message":"reverted","data":"0x"}`
	)
	tests := []struct {
		name   string
		method string
		nodes  []string
		want   string
		failed bool
		calls  int32
	}{
		{name: "all agree", nodes: []string{block, reorder, block}, want: "0x64", calls: 3},
		{name: "last one differs", nodes: []string{block, block, offByOne}, want: "nodes 1 and 3 disagree", failed: true, calls: 3},
		{name: "one down, rest agree", nodes: []string{down, block, block}, want: "0x64", calls: 3},
		{name: "one down, rest differ", nodes: []string{down, block, offByOne}, want: "nodes 2 and 3 disagree", failed: true, calls: 3},
		{name: "too few to compare", nodes: []string{down, block}, want: "only 1 of 2", failed: true, calls: 2},
		{name: "all down", nodes: []string{down, down}, want: "fallback failed", failed: true, calls: 2},
		{name: "single node", nodes: []string{block}, want: "0x64", calls: 1},
		{name: "same revert, other words", nodes: []string{reverted, reworded}, want: "execution reverted", calls: 2},
		{name: "revert against a result", nodes: []string{reverted, block}, want: "disagree", failed: true, calls: 2},
		{name: "null against a result", nodes: []string{`"result":null`, block}, want: "disagree", failed: true, calls: 2},
		{name: "sending asks one node", method: "eth_sendRawTransaction", nodes: []string{block, offByOne}, want: "0x64", calls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			s := &server{http: http.DefaultClient}
			for _, body := range tt.nodes {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					if body == down {
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":7,%s}`, body)
				}))
				t.Cleanup(srv.Close)
				s.fallbacks = append(s.fallbacks, srv.URL)
			}
			method := cmp.Or(tt.method, "eth_getBlockByNumber")
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"`+method+`","params":[]}`)))

			source := sourceFallback
			if tt.failed {
				source = sourceNone
			}
			if got := rec.Header().Get(sourceHeader); got != source {
				t.Errorf("source = %q, want %q", got, source)
			}
			if !strings.Contains(rec.Body.String(), tt.want) {
				t.Errorf("body = %s, want it to have %q", rec.Body, tt.want)
			}
			if got := calls.Load(); got != tt.calls {
				t.Errorf("asked %d nodes, want %d", got, tt.calls)
			}
		})
	}
}
