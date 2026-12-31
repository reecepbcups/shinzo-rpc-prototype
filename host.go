package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

const maxHostResponse = 64 << 20

// errUnavailable means the host can't give a complete, trustworthy answer.
var errUnavailable = errors.New("shinzo host can't serve this")

type hostClient struct {
	url  string
	http *http.Client
}

type blockDoc struct {
	Number    uint64 `json:"number"`
	Hash      string `json:"hash"`
	Timestamp string `json:"timestamp"`
}

type logDoc struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	TransactionHash  string   `json:"transactionHash"`
	BlockHash        string   `json:"blockHash"`
	BlockNumber      uint64   `json:"blockNumber"`
	TransactionIndex uint64   `json:"transactionIndex"`
	LogIndex         uint64   `json:"logIndex"`
	Removed          string   `json:"removed"`
}

const blockFields = `number hash timestamp`

// head returns the newest signed block. Newer ones may still be arriving at the host.
func (h *hostClient) head(ctx context.Context) (uint64, error) {
	var out struct {
		Rows []struct {
			BlockNumber uint64 `json:"blockNumber"`
		} `json:"Ethereum__Mainnet__BlockSignature"`
	}
	if err := h.query(ctx, `{ Ethereum__Mainnet__BlockSignature(limit: 1, order: {blockNumber: DESC}) { blockNumber } }`, &out); err != nil {
		return 0, err
	}
	if len(out.Rows) == 0 {
		return 0, fmt.Errorf("%w: it holds no signed blocks", errUnavailable)
	}
	return out.Rows[0].BlockNumber, nil
}

func (h *hostClient) blocks(ctx context.Context, args string) ([]blockDoc, error) {
	var out struct {
		Rows []blockDoc `json:"Ethereum__Mainnet__Block"`
	}
	err := h.query(ctx, fmt.Sprintf(`{ Ethereum__Mainnet__Block(%s) { %s } }`, args, blockFields), &out)
	return out.Rows, err
}

type docID struct {
	ID string `json:"_docID"`
}

type blockContents struct {
	Logs         []logDoc `json:"logs"`
	Transactions []docID  `json:"transactions"`
	AccessLists  []docID  `json:"accessLists"`
	Signatures   []struct {
		BlockHash string `json:"blockHash"`
		CIDCount  int    `json:"cidCount"`
	} `json:"signatures"`
}

// logs returns every log in a block, or errUnavailable if the host doesn't hold the whole block.
// It doesn't filter by address on the host. That took 8 to 18 seconds a block, against under 1 for all logs.
func (h *hostClient) logs(ctx context.Context, b blockDoc) ([]logDoc, error) {
	var out blockContents
	filter := fmt.Sprintf(`(filter: {blockNumber: {_eq: %d}})`, b.Number)
	q := `{
		logs: Ethereum__Mainnet__Log` + filter + ` { address topics data transactionHash blockHash blockNumber transactionIndex logIndex removed }
		transactions: Ethereum__Mainnet__Transaction` + filter + ` { _docID }
		accessLists: Ethereum__Mainnet__AccessListEntry` + filter + ` { _docID }
		signatures: Ethereum__Mainnet__BlockSignature` + filter + ` { blockHash cidCount } }`
	if err := h.query(ctx, q, &out); err != nil {
		return nil, err
	}
	sort.Slice(out.Logs, func(i, j int) bool { return out.Logs[i].LogIndex < out.Logs[j].LogIndex })
	if err := checkComplete(b, out); err != nil {
		return nil, err
	}
	return out.Logs, nil
}

// checkComplete compares what's stored with the document count the generators put in their signatures.
func checkComplete(b blockDoc, c blockContents) error {
	signed := 0
	for _, s := range c.Signatures {
		if strings.EqualFold(s.BlockHash, b.Hash) {
			signed = max(signed, s.CIDCount)
		}
	}
	if signed == 0 {
		return fmt.Errorf("%w: block %d has no signature yet", errUnavailable, b.Number)
	}
	// The extra one is the block document itself.
	if stored := 1 + len(c.Logs) + len(c.Transactions) + len(c.AccessLists); stored != signed {
		return fmt.Errorf("%w: it holds %d of the %d documents in block %d", errUnavailable, stored, signed, b.Number)
	}
	for i, l := range c.Logs {
		if l.LogIndex != uint64(i) {
			return fmt.Errorf("%w: block %d has a missing or repeated log at index %d", errUnavailable, b.Number, i)
		}
		if !strings.EqualFold(l.BlockHash, b.Hash) {
			return fmt.Errorf("%w: block %d has logs from another block hash", errUnavailable, b.Number)
		}
	}
	return nil
}

func (h *hostClient) query(ctx context.Context, q string, out any) error {
	body, err := json.Marshal(map[string]string{"query": q})
	if err != nil {
		return fmt.Errorf("encode query: %w", err)
	}
	raw, err := postJSON(ctx, h.http, postInput{url: h.url, body: body})
	if err != nil {
		return fmt.Errorf("%w: %w", errUnavailable, err)
	}
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("%w: decode response: %w", errUnavailable, err)
	}
	if len(resp.Errors) > 0 {
		return fmt.Errorf("%w: %s", errUnavailable, resp.Errors[0].Message)
	}
	if err := json.Unmarshal(resp.Data, out); err != nil {
		return fmt.Errorf("%w: decode data: %w", errUnavailable, err)
	}
	return nil
}

type postInput struct {
	url  string
	body []byte
}

func postJSON(ctx context.Context, c *http.Client, in postInput) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.url, bytes.NewReader(in.body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("post: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxHostResponse+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if len(raw) > maxHostResponse {
		return nil, errors.New("response too large")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	return raw, nil
}
