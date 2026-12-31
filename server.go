package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	maxRequest = 1 << 20
	maxBatch   = 20

	// sourceHeader says who answered, because fallback answers aren't signed Shinzo data.
	sourceHeader   = "X-Shinzo-Source"
	sourceShinzo   = "shinzo"
	sourceFallback = "fallback"
	sourceMixed    = "mixed"
	sourceNone     = "none"

	codeParse    = -32700
	codeRequest  = -32600
	codeMethod   = -32601
	codeParams   = -32602
	codeInternal = -32000
)

// errMethod means Shinzo has no data for this method.
var errMethod = errors.New("method not supported")

type server struct {
	host       *hostClient
	chainID    uint64
	fallbacks  []string
	oneAtATime bool
	http       *http.Client
	maxBlocks  uint64
}

type rpcRequest struct {
	Version string            `json:"jsonrpc"`
	ID      json.RawMessage   `json:"id,omitempty"`
	Method  string            `json:"method"`
	Params  []json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type rpcResponse struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "send a JSON-RPC POST", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequest))
	if err != nil {
		http.Error(w, "can't read the request", http.StatusBadRequest)
		return
	}

	if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
		resp, source := s.handle(r.Context(), body)
		reply(w, source, resp)
		return
	}

	var batch []json.RawMessage
	if err := json.Unmarshal(body, &batch); err != nil || len(batch) == 0 || len(batch) > maxBatch {
		reply(w, sourceNone, failure(nil, codeRequest, fmt.Sprintf("a batch needs 1 to %d calls", maxBatch)))
		return
	}
	responses := make([]rpcResponse, 0, len(batch))
	source := ""
	for _, raw := range batch {
		resp, from := s.handle(r.Context(), raw)
		responses = append(responses, resp)
		if source != "" && source != from {
			from = sourceMixed
		}
		source = from
	}
	reply(w, source, responses)
}

func (s *server) handle(ctx context.Context, raw json.RawMessage) (rpcResponse, string) {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return failure(nil, codeParse, "invalid JSON-RPC request"), sourceNone
	}
	start := time.Now()
	resp, source := s.answer(ctx, req)
	slog.Info("call", "method", req.Method, "source", source, "ok", resp.Error == nil, "took", time.Since(start))
	return resp, source
}

func (s *server) answer(ctx context.Context, req rpcRequest) (rpcResponse, string) {
	result, err := s.fromShinzo(ctx, req)
	if err == nil {
		raw, err := json.Marshal(result)
		if err != nil {
			return failure(req.ID, codeInternal, err.Error()), sourceNone
		}
		return rpcResponse{Version: "2.0", ID: req.ID, Result: raw}, sourceShinzo
	}
	if errors.Is(err, errBadParams) {
		return failure(req.ID, codeParams, err.Error()), sourceNone
	}
	// Falling back here would hide that a host is serving bad data.
	if errors.Is(err, errUnverified) {
		slog.Error("verification failed", "method", req.Method, "err", err)
		return failure(req.ID, codeInternal, err.Error()), sourceNone
	}
	if len(s.fallbacks) > 0 {
		resp, ferr := s.askFallback(ctx, req)
		if ferr != nil {
			return failure(req.ID, codeInternal, ferr.Error()), sourceNone
		}
		return resp, sourceFallback
	}
	if errors.Is(err, errMethod) {
		return failure(req.ID, codeMethod, err.Error()), sourceNone
	}
	return failure(req.ID, codeInternal, err.Error()), sourceNone
}

func (s *server) fromShinzo(ctx context.Context, req rpcRequest) (any, error) {
	switch req.Method {
	case "eth_chainId":
		return hexUint(s.chainID), nil
	case "eth_blockNumber":
		head, err := s.host.provenHead(ctx)
		return hexUint(head), err
	case "eth_getLogs":
		if len(req.Params) != 1 {
			return nil, fmt.Errorf("%w: want one filter object", errBadParams)
		}
		var f logFilter
		if err := json.Unmarshal(req.Params[0], &f); err != nil {
			return nil, fmt.Errorf("%w: %w", errBadParams, err)
		}
		return s.getLogs(ctx, f)
	default:
		return nil, fmt.Errorf("%w: %s", errMethod, req.Method)
	}
}

// askFallback gets an answer from the fallback nodes. Callers see its errors, so they never include a URL,
// which can hold an API key.
func (s *server) askFallback(ctx context.Context, req rpcRequest) (rpcResponse, error) {
	if req.Params == nil {
		req.Params = []json.RawMessage{}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return rpcResponse{}, fmt.Errorf("encode fallback call: %w", err)
	}
	// A second node may answer "already known" to a transaction the first one shared, which isn't a disagreement.
	if s.oneAtATime || strings.HasPrefix(req.Method, "eth_send") {
		return s.firstAnswer(ctx, body)
	}
	return s.agreedAnswer(ctx, body)
}

// firstAnswer tries the nodes in order. An RPC error counts as an answer, since a reverted call would revert anywhere.
func (s *server) firstAnswer(ctx context.Context, body []byte) (rpcResponse, error) {
	for i, url := range s.fallbacks {
		resp, err := s.askNode(ctx, postInput{url: url, body: body})
		if err == nil {
			return resp, nil
		}
		slog.Warn("fallback failed", "fallback", i+1)
	}
	return rpcResponse{}, errors.New("fallback failed")
}

// agreedAnswer asks every node at once. Nodes that are down are skipped, but with several configured
// at least 2 must answer, and all answers must match.
func (s *server) agreedAnswer(ctx context.Context, body []byte) (rpcResponse, error) {
	responses := make([]rpcResponse, len(s.fallbacks))
	errs := make([]error, len(s.fallbacks))
	var wg sync.WaitGroup
	for i, url := range s.fallbacks {
		wg.Go(func() { responses[i], errs[i] = s.askNode(ctx, postInput{url: url, body: body}) })
	}
	wg.Wait()

	first, answered := 0, 0
	for i, resp := range responses {
		if errs[i] != nil {
			slog.Warn("fallback failed", "fallback", i+1)
			continue
		}
		answered++
		if answered == 1 {
			first = i
		} else if !sameAnswer(responses[first], resp) {
			return rpcResponse{}, fmt.Errorf("fallback nodes %d and %d disagree", first+1, i+1)
		}
	}
	if answered == 0 {
		return rpcResponse{}, errors.New("fallback failed")
	}
	if need := min(2, len(s.fallbacks)); answered < need {
		return rpcResponse{}, fmt.Errorf("only %d of %d fallback nodes answered, need %d to compare", answered, len(s.fallbacks), need)
	}
	return responses[first], nil
}

// sameAnswer ignores key order and spacing. Two errors match, because nodes word the same failure differently.
func sameAnswer(a, b rpcResponse) bool {
	if a.Error != nil || b.Error != nil {
		return a.Error != nil && b.Error != nil
	}
	x, errX := normalized(a.Result)
	y, errY := normalized(b.Result)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

func normalized(raw json.RawMessage) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	// Keeps big numbers exact.
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("decode result: %w", err)
	}
	return json.Marshal(v)
}

// checkFallbacks refuses nodes on another chain, since their answers would look fine but be wrong.
// A node that's down only gets a warning.
func (s *server) checkFallbacks(ctx context.Context) error {
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`)
	for i, url := range s.fallbacks {
		resp, err := s.askNode(ctx, postInput{url: url, body: body})
		var got string
		if err != nil || resp.Error != nil || json.Unmarshal(resp.Result, &got) != nil {
			slog.Warn("can't check which chain a fallback is on", "fallback", i+1)
			continue
		}
		if want := hexUint(s.chainID); !strings.EqualFold(got, want) {
			return fmt.Errorf("fallback %d is on chain %s, want %s", i+1, got, want)
		}
	}
	return nil
}

func (s *server) askNode(ctx context.Context, in postInput) (rpcResponse, error) {
	raw, err := postJSON(ctx, s.http, in)
	if err != nil {
		return rpcResponse{}, fmt.Errorf("fallback: %w", err)
	}
	var resp rpcResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return rpcResponse{}, fmt.Errorf("decode fallback answer: %w", err)
	}
	if resp.Error == nil && resp.Result == nil {
		resp.Result = json.RawMessage("null")
	}
	return resp, nil
}

func failure(id json.RawMessage, code int, msg string) rpcResponse {
	return rpcResponse{Version: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

func reply(w http.ResponseWriter, source string, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(sourceHeader, source)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("write response", "err", err)
	}
}
