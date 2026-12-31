package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
)

const maxHostResponse = 64 << 20

// errUnavailable means the host can't give a complete, trustworthy answer.
var errUnavailable = errors.New("shinzo host can't serve this")

type hostClient struct {
	url    string
	prefix string
	http   *http.Client
	trust  trust
}

type blockDoc struct {
	Number       uint64     `json:"number"`
	Hash         string     `json:"hash"`
	Timestamp    string     `json:"timestamp"`
	ReceiptsRoot string     `json:"receiptsRoot"`
	Versions     []document `json:"_version"`
}

type txDoc struct {
	Hash              string     `json:"hash"`
	Index             uint64     `json:"transactionIndex"`
	Type              string     `json:"type"`
	Status            bool       `json:"status"`
	CumulativeGasUsed string     `json:"cumulativeGasUsed"`
	Versions          []document `json:"_version"`
}

type logDoc struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	TransactionIndex uint64   `json:"transactionIndex"`
	LogIndex         uint64   `json:"logIndex"`
	// TransactionHash comes from the signed transaction, not from the host's log row.
	TransactionHash string `json:"-"`
}

type cidList struct {
	CIDs []string `json:"cids"`
}

const versionFields = `_version { collectionVersionId links { cid fieldName } }`

// signatureArgs only asks for signers we trust, so strangers can't crowd them out.
func (h *hostClient) signatureArgs(filter string) string {
	who, _ := json.Marshal(slices.Sorted(maps.Keys(h.trust.signers)))
	return fmt.Sprintf(`filter: {%s signatureIdentity: {_in: %s}}`, filter, who)
}

func (h *hostClient) checkTrust() error {
	if len(h.trust.signers) == 0 {
		return fmt.Errorf("%w: no trusted signers for this network, add some with -signer", errUnavailable)
	}
	return nil
}

// head returns the newest block with enough signatures. Newer ones may still be arriving at the host.
// The number itself isn't signed here, so prove the block before giving it to a caller.
func (h *hostClient) head(ctx context.Context) (uint64, error) {
	if err := h.checkTrust(); err != nil {
		return 0, err
	}
	var out struct {
		Rows []signature `json:"rows"`
	}
	q := fmt.Sprintf(`{ rows: %s__BlockSignature(%s, limit: %d, order: {blockNumber: DESC}) { blockNumber merkleRoot signatureIdentity signatureValue } }`,
		h.prefix, h.signatureArgs(""), 10*len(h.trust.signers))
	if err := h.query(ctx, q, &out); err != nil {
		return 0, err
	}
	if len(out.Rows) == 0 {
		return 0, h.noTrustedBlocks(ctx)
	}
	byBlock := map[uint64][]signature{}
	for _, s := range out.Rows {
		byBlock[s.BlockNumber] = append(byBlock[s.BlockNumber], s)
	}
	for _, n := range slices.Backward(slices.Sorted(maps.Keys(byBlock))) {
		if _, err := h.trust.signedRoot(byBlock[n]); err == nil {
			return n, nil
		}
	}
	return 0, fmt.Errorf("%w: no recent block has %d trusted signers", errUnverified, h.trust.need)
}

// noTrustedBlocks tells a host without this network from one that only has blocks we can't trust.
func (h *hostClient) noTrustedBlocks(ctx context.Context) error {
	var out struct {
		Rows []blockDoc `json:"rows"`
	}
	if err := h.query(ctx, `{ rows: `+h.prefix+`__Block(limit: 1) { number } }`, &out); err != nil {
		return err
	}
	if len(out.Rows) == 0 {
		return fmt.Errorf("%w: it holds no blocks", errUnavailable)
	}
	return fmt.Errorf("%w: none of its blocks are from trusted signers", errUnverified)
}

// provenHead is head, plus proof that the signatures belong to a block with that number.
func (h *hostClient) provenHead(ctx context.Context) (uint64, error) {
	n, err := h.head(ctx)
	if err != nil {
		return 0, err
	}
	b, root, err := h.header(ctx, n)
	if err != nil {
		return 0, err
	}
	var out struct {
		Lists []cidList `json:"lists"`
	}
	if err := h.query(ctx, `{ `+h.cidQuery(n, root)+` }`, &out); err != nil {
		return 0, err
	}
	_, err = checkHeader(b, root, out.Lists)
	return n, err
}

// numberOf finds a block by hash. The answer is unproven until the block with that number is.
func (h *hostClient) numberOf(ctx context.Context, hash string) (uint64, error) {
	var out struct {
		Rows []blockDoc `json:"rows"`
	}
	if err := h.query(ctx, fmt.Sprintf(`{ rows: %s__Block(filter: {hash: {_eq: %q}}) { number } }`, h.prefix, strings.ToLower(hash)), &out); err != nil {
		return 0, err
	}
	if len(out.Rows) != 1 {
		return 0, fmt.Errorf("%w: it has %d blocks with that hash", errUnavailable, len(out.Rows))
	}
	return out.Rows[0].Number, nil
}

// header fetches a block and the root its signers agree on. The two aren't tied together until checkHeader.
func (h *hostClient) header(ctx context.Context, n uint64) (blockDoc, string, error) {
	if err := h.checkTrust(); err != nil {
		return blockDoc{}, "", err
	}
	var out struct {
		Blocks     []blockDoc  `json:"blocks"`
		Signatures []signature `json:"signatures"`
	}
	q := fmt.Sprintf(`{
		blocks: %s__Block(filter: {number: {_eq: %d}}) { number hash timestamp receiptsRoot %s }
		signatures: %s__BlockSignature(%s) { merkleRoot signatureIdentity signatureValue } }`,
		h.prefix, n, versionFields, h.prefix, h.signatureArgs(fmt.Sprintf(`blockNumber: {_eq: %d},`, n)))
	if err := h.query(ctx, q, &out); err != nil {
		return blockDoc{}, "", err
	}
	if len(out.Blocks) != 1 {
		return blockDoc{}, "", fmt.Errorf("%w: block %d is missing or stored twice", errUnavailable, n)
	}
	if out.Blocks[0].Number != n {
		return blockDoc{}, "", fmt.Errorf("%w: asked for block %d, got %d", errUnverified, n, out.Blocks[0].Number)
	}
	root, err := h.trust.signedRoot(out.Signatures)
	if err != nil {
		return blockDoc{}, "", fmt.Errorf("block %d: %w", n, err)
	}
	return out.Blocks[0], root, nil
}

// cidQuery asks for the list behind one root, so a bad signer's list can't get in the way.
func (h *hostClient) cidQuery(n uint64, root string) string {
	return fmt.Sprintf(`lists: %s__BlockSignature(filter: {blockNumber: {_eq: %d}, merkleRoot: {_eq: %q}}, limit: 1) { cids }`, h.prefix, n, root)
}

func checkHeader(b blockDoc, root string, lists []cidList) (signedCIDs, error) {
	if len(lists) != 1 {
		return nil, fmt.Errorf("%w: block %d has no document list", errUnverified, b.Number)
	}
	signed, err := newSignedCIDs(root, lists[0].CIDs)
	if err != nil {
		return nil, fmt.Errorf("block %d: %w", b.Number, err)
	}
	err = signed.check(b.Versions, map[string][]byte{
		"number":       encodeUint(b.Number),
		"hash":         encodeText(b.Hash),
		"timestamp":    encodeText(b.Timestamp),
		"receiptsRoot": encodeText(b.ReceiptsRoot),
	})
	if err != nil {
		return nil, fmt.Errorf("block %d: %w", b.Number, err)
	}
	return signed, nil
}

// logs returns a block and the logs in it that match, all proven against the signatures.
// It doesn't filter by address on the host. That took 8 to 18 seconds a block, against under 1 for all
// logs, and the proof needs every log anyway.
func (h *hostClient) logs(ctx context.Context, n uint64, match func(logDoc) bool) (blockDoc, []logDoc, error) {
	b, root, err := h.header(ctx, n)
	if err != nil {
		return blockDoc{}, nil, err
	}
	var out struct {
		Lists []cidList `json:"lists"`
		Logs  []logDoc  `json:"logs"`
		Txs   []txDoc   `json:"txs"`
	}
	filter := fmt.Sprintf(`(filter: {blockNumber: {_eq: %d}})`, n)
	q := `{ ` + h.cidQuery(n, root) + `
		logs: ` + h.prefix + `__Log` + filter + ` { address topics data transactionIndex logIndex }
		txs: ` + h.prefix + `__Transaction` + filter + ` { hash transactionIndex type status cumulativeGasUsed } }`
	if err := h.query(ctx, q, &out); err != nil {
		return blockDoc{}, nil, err
	}
	signed, err := checkHeader(b, root, out.Lists)
	if err != nil {
		return blockDoc{}, nil, err
	}
	sort.Slice(out.Logs, func(i, j int) bool { return out.Logs[i].LogIndex < out.Logs[j].LogIndex })
	sort.Slice(out.Txs, func(i, j int) bool { return out.Txs[i].Index < out.Txs[j].Index })
	if err := checkReceipts(b.ReceiptsRoot, out.Txs, out.Logs); err != nil {
		return blockDoc{}, nil, fmt.Errorf("block %d: %w", n, err)
	}

	var matched []logDoc
	hashes := map[uint64]string{}
	for _, l := range out.Logs {
		if match(l) {
			l.TransactionHash = out.Txs[l.TransactionIndex].Hash
			hashes[l.TransactionIndex] = l.TransactionHash
			matched = append(matched, l)
		}
	}
	if err := h.checkHashes(ctx, n, signed, hashes); err != nil {
		return blockDoc{}, nil, fmt.Errorf("block %d: %w", n, err)
	}
	return b, matched, nil
}

// checkHashes proves which transaction sits at each index. It's only asked for the ones we return,
// because the host is slow at this.
func (h *hostClient) checkHashes(ctx context.Context, n uint64, signed signedCIDs, hashes map[uint64]string) error {
	if len(hashes) == 0 {
		return nil
	}
	want := slices.Sorted(maps.Values(hashes))
	if err := oneOrMany(want).valid(hashRe); err != nil {
		return fmt.Errorf("%w: malformed transaction hash", errUnverified)
	}
	list, err := json.Marshal(want)
	if err != nil {
		return fmt.Errorf("encode hashes: %w", err)
	}
	var out struct {
		Txs []txDoc `json:"txs"`
	}
	q := fmt.Sprintf(`{ txs: %s__Transaction(filter: {blockNumber: {_eq: %d}, hash: {_in: %s}}) { hash transactionIndex %s } }`, h.prefix, n, list, versionFields)
	if err := h.query(ctx, q, &out); err != nil {
		return err
	}
	proven := map[uint64]string{}
	for _, tx := range out.Txs {
		if err := signed.check(tx.Versions, map[string][]byte{"hash": encodeText(tx.Hash), "transactionIndex": encodeUint(tx.Index)}); err != nil {
			return err
		}
		proven[tx.Index] = tx.Hash
	}
	for i, hash := range hashes {
		if proven[i] != hash {
			return fmt.Errorf("%w: transaction %d has no proof", errUnverified, i)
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
