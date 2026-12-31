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
	host      *hostClient
	fallbacks []string
	http      *http.Client
	maxBlocks uint64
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
	if len(s.fallbacks) > 0 {
		resp, ferr := s.askFallback(ctx, req)
		if ferr != nil {
			return failure(req.ID, codeInternal, "fallback failed"), sourceNone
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
		return "0x1", nil
	case "eth_blockNumber":
		head, err := s.host.head(ctx)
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

// askFallback returns the first answer it gets. An RPC error counts as one, since a reverted call would revert anywhere.
func (s *server) askFallback(ctx context.Context, req rpcRequest) (rpcResponse, error) {
	if req.Params == nil {
		req.Params = []json.RawMessage{}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return rpcResponse{}, fmt.Errorf("encode fallback call: %w", err)
	}
	var lastErr error
	for i, url := range s.fallbacks {
		resp, err := s.askNode(ctx, postInput{url: url, body: body})
		if err == nil {
			return resp, nil
		}
		// The position, not the URL or the error, because those can hold an API key.
		slog.Warn("fallback failed", "method", req.Method, "fallback", i+1)
		lastErr = err
	}
	return rpcResponse{}, lastErr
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
