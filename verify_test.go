package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

// hostBlock is everything a host serves about one block.
type hostBlock struct {
	Signatures []signature `json:"signatures"`
	Blocks     []blockDoc  `json:"blocks"`
	CIDs       []string    `json:"cids"`
	Logs       []logDoc    `json:"logs"`
	Txs        []txDoc     `json:"txs"`
}

func fakeHost(t *testing.T, b hostBlock) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		q := string(body)
		data := map[string]any{}
		for name, rows := range map[string]any{
			"blocks": b.Blocks, "signatures": b.Signatures, "lists": []cidList{{CIDs: b.CIDs}}, "logs": b.Logs, "txs": b.Txs,
		} {
			if strings.Contains(q, name+": ") {
				data[name] = rows
			}
		}
		if strings.Contains(q, "rows: ") {
			data["rows"] = b.Blocks
			if strings.Contains(q, "__BlockSignature") {
				data["rows"] = b.Signatures
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

var testKey = secp256k1.PrivKeyFromBytes(bytes.Repeat([]byte{7}, 32))

func testHost(t *testing.T, url string) *hostClient {
	t.Helper()
	who, err := newTrust([]string{hex.EncodeToString(testKey.PubKey().SerializeCompressed())}, 1)
	if err != nil {
		t.Fatal(err)
	}
	return &hostClient{url: url, prefix: "Ethereum__Mainnet", http: http.DefaultClient, trust: who}
}

// signBlock builds block 100 with 3 transactions and these logs, signed by testKey.
func signBlock(t *testing.T, logs []logDoc) hostBlock {
	t.Helper()
	b := hostBlock{Logs: slices.Clone(logs)}
	store := func(fields map[string][]byte) []document {
		d := document{Schema: "test"}
		for name, value := range fields {
			d.Links = append(d.Links, fieldLink{Field: name, CID: fieldCID(d.Schema, name, value)})
		}
		address, err := d.address()
		if err != nil {
			t.Fatal(err)
		}
		b.CIDs = append(b.CIDs, address)
		return []document{d}
	}

	receipts := make(types.Receipts, 3)
	for i := range receipts {
		tx := txDoc{Hash: txHash, Index: uint64(i), Type: "2", Status: true, CumulativeGasUsed: strconv.Itoa(21000 * (i + 1))}
		if i < 2 {
			tx.Hash = fmt.Sprintf("0x%064x", i)
		}
		tx.Versions = store(map[string][]byte{"hash": encodeText(tx.Hash), "transactionIndex": encodeUint(tx.Index)})
		b.Txs = append(b.Txs, tx)
		receipts[i] = &types.Receipt{Type: 2, Status: 1, CumulativeGasUsed: uint64(21000 * (i + 1))}
	}
	sorted := slices.SortedFunc(slices.Values(logs), func(x, y logDoc) int { return int(x.LogIndex) - int(y.LogIndex) })
	for _, l := range sorted {
		entry := &types.Log{Address: common.HexToAddress(l.Address), Data: common.FromHex(l.Data)}
		for _, topic := range l.Topics {
			entry.Topics = append(entry.Topics, common.HexToHash(topic))
		}
		receipts[l.TransactionIndex].Logs = append(receipts[l.TransactionIndex].Logs, entry)
	}
	for _, r := range receipts {
		r.Bloom = types.CreateBloom(r)
	}
	block := blockDoc{Number: 100, Hash: blockHash, Timestamp: "1700000000", ReceiptsRoot: types.DeriveSha(receipts, trie.NewStackTrie(nil)).Hex()}
	block.Versions = store(map[string][]byte{
		"number": encodeUint(100), "hash": encodeText(block.Hash), "timestamp": encodeText(block.Timestamp), "receiptsRoot": encodeText(block.ReceiptsRoot),
	})
	b.Blocks = []blockDoc{block}

	root, err := merkleRoot(b.CIDs)
	if err != nil {
		t.Fatal(err)
	}
	b.Signatures = []signature{signRoot(t, root)}
	return b
}

func signRoot(t *testing.T, root string) signature {
	t.Helper()
	raw, err := hex.DecodeString(root)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return signature{
		BlockNumber: 100, MerkleRoot: root,
		Identity: hex.EncodeToString(testKey.PubKey().SerializeCompressed()),
		Value:    hex.EncodeToString(ecdsa.Sign(testKey, sum[:]).Serialize()),
	}
}

func readBlock(t *testing.T) hostBlock {
	t.Helper()
	raw, err := os.ReadFile("testdata/ethereum-26752467.json")
	if err != nil {
		t.Fatal(err)
	}
	var b hostBlock
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(b.Logs, func(x, y logDoc) int { return int(x.LogIndex) - int(y.LogIndex) })
	return b
}

// TestVerifyRealBlock changes a real mainnet block the way a lying host could. The fallback has to stay unused.
func TestVerifyRealBlock(t *testing.T) {
	t.Parallel()
	flip := func(s string) string {
		last := "0"
		if strings.HasSuffix(s, "0") {
			last = "1"
		}
		return s[:len(s)-1] + last
	}
	tests := []struct {
		name    string
		change  func(t *testing.T, b *hostBlock)
		wantErr string
	}{
		{name: "untouched", change: func(*testing.T, *hostBlock) {}},
		{name: "one signer down", change: func(_ *testing.T, b *hostBlock) { b.Signatures = b.Signatures[1:] }},
		{name: "two signers down", change: func(_ *testing.T, b *hostBlock) { b.Signatures = b.Signatures[2:] }, wantErr: "trusted signers"},
		{name: "one signer counted three times", change: func(_ *testing.T, b *hostBlock) {
			b.Signatures = []signature{b.Signatures[0], b.Signatures[0], b.Signatures[0]}
		}, wantErr: "trusted signers"},
		{name: "strangers can't sign", change: func(t *testing.T, b *hostBlock) {
			s := signRoot(t, b.Signatures[0].MerkleRoot)
			s.BlockNumber = b.Signatures[0].BlockNumber
			b.Signatures = []signature{b.Signatures[0], b.Signatures[1], s}
		}, wantErr: "trusted signers"},
		{name: "signature for another root", change: func(_ *testing.T, b *hostBlock) {
			for i := range b.Signatures {
				b.Signatures[i].MerkleRoot = flip(b.Signatures[i].MerkleRoot)
			}
		}, wantErr: "trusted signers"},
		{name: "document list cut", change: func(_ *testing.T, b *hostBlock) { b.CIDs = b.CIDs[1:] }, wantErr: "isn't the signed one"},
		{name: "log data", change: func(_ *testing.T, b *hostBlock) { b.Logs[1].Data = flip(b.Logs[1].Data) }, wantErr: "receiptsRoot"},
		{name: "log address", change: func(_ *testing.T, b *hostBlock) { b.Logs[0].Address = usdc[:41] + "9" }, wantErr: "receiptsRoot"},
		{name: "last log dropped", change: func(_ *testing.T, b *hostBlock) { b.Logs = b.Logs[:len(b.Logs)-1] }, wantErr: "receiptsRoot"},
		{name: "topic padded with junk", change: func(_ *testing.T, b *hostBlock) {
			b.Logs[0].Topics[0] = "0xff" + strings.TrimPrefix(b.Logs[0].Topics[0], "0x")
		}, wantErr: "malformed"},
		{name: "logs renumbered across transactions", change: func(_ *testing.T, b *hostBlock) {
			for i := 1; i < len(b.Logs); i++ {
				if x, y := &b.Logs[i-1], &b.Logs[i]; x.TransactionIndex != y.TransactionIndex {
					x.LogIndex, y.LogIndex = y.LogIndex, x.LogIndex
					return
				}
			}
		}, wantErr: "out of order"},
		{name: "transaction hash", change: func(_ *testing.T, b *hostBlock) {
			for i := range b.Txs {
				b.Txs[i].Hash = flip(b.Txs[i].Hash)
			}
		}, wantErr: "hash isn't the signed value"},
		{name: "transaction proof missing", change: func(_ *testing.T, b *hostBlock) {
			for i := range b.Txs {
				b.Txs[i].Versions = nil
			}
		}, wantErr: "0 versions"},
		{name: "receiptsRoot", change: func(_ *testing.T, b *hostBlock) { b.Blocks[0].ReceiptsRoot = flip(b.Blocks[0].ReceiptsRoot) }, wantErr: "receiptsRoot isn't the signed value"},
		{name: "block hash", change: func(_ *testing.T, b *hostBlock) { b.Blocks[0].Hash = flip(b.Blocks[0].Hash) }, wantErr: "hash isn't the signed value"},
		{name: "timestamp", change: func(_ *testing.T, b *hostBlock) { b.Blocks[0].Timestamp = "1" }, wantErr: "timestamp isn't the signed value"},
		{name: "old block posing as new", change: func(_ *testing.T, b *hostBlock) {
			b.Blocks[0].Number++
			for i := range b.Signatures {
				b.Signatures[i].BlockNumber++
			}
		}, wantErr: "number isn't the signed value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := readBlock(t)
			total := len(b.Logs)
			tt.change(t, &b)
			who, err := newTrust(defaultSigners["Ethereum__Mainnet"], 0)
			if err != nil {
				t.Fatal(err)
			}
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("asked the fallback")
				w.WriteHeader(http.StatusTeapot)
			}))
			t.Cleanup(node.Close)
			s := &server{
				host: &hostClient{url: fakeHost(t, b), prefix: "Ethereum__Mainnet", http: http.DefaultClient, trust: who},
				http: http.DefaultClient, fallbacks: []string{node.URL}, maxBlocks: 50,
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"eth_getLogs","params":[{}]}`)))
			if tt.wantErr != "" {
				if !strings.Contains(rec.Body.String(), "failed verification") || !strings.Contains(rec.Body.String(), tt.wantErr) {
					t.Fatalf("body = %.300s, want a verification error with %q", rec.Body, tt.wantErr)
				}
				return
			}
			var resp struct{ Result []rpcLog }
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Result) != total || total == 0 {
				t.Fatalf("got %d logs, want %d (%v, %.300s)", len(resp.Result), total, err, rec.Body)
			}
		})
	}
}

func TestSignedRootSplit(t *testing.T) {
	t.Parallel()
	b := readBlock(t)
	who, err := newTrust(append(slices.Clone(defaultSigners["Ethereum__Mainnet"][:1]), hex.EncodeToString(testKey.PubKey().SerializeCompressed())), 1)
	if err != nil {
		t.Fatal(err)
	}
	sigs := append(b.Signatures, signRoot(t, strings.Repeat("11", 32)))
	if _, err := who.signedRoot(sigs); err == nil || !strings.Contains(err.Error(), "split") {
		t.Errorf("err = %v, want a split", err)
	}
}

func TestNewTrust(t *testing.T) {
	t.Parallel()
	keys := defaultSigners["Ethereum__Mainnet"]
	tests := []struct {
		name string
		keys []string
		need int
		want int
		bad  bool
	}{
		{name: "none", want: 0},
		{name: "four", keys: keys, want: 3},
		{name: "three", keys: keys[:3], want: 3},
		{name: "one", keys: keys[:1], want: 1},
		{name: "same key twice", keys: []string{keys[0], "0x" + strings.ToUpper(keys[0])}, want: 1},
		{name: "own choice", keys: keys, need: 2, want: 2},
		{name: "too many", keys: keys, need: 5, bad: true},
		{name: "negative", keys: keys, need: -1, bad: true},
		{name: "need without keys", need: 1, bad: true},
		{name: "not a key", keys: []string{"0x1234"}, bad: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := newTrust(tt.keys, tt.need)
			if (err != nil) != tt.bad || got.need != tt.want {
				t.Errorf("need = %d, err = %v, want %d, bad %v", got.need, err, tt.want, tt.bad)
			}
		})
	}
}
