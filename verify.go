package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

// errUnverified means the host answered, but we can't prove the answer. It never goes to a fallback.
var errUnverified = errors.New("shinzo data failed verification")

// defaultSigners are the generator keys seen signing on 2026-12-31. Only the last one matched a
// generator registered on Shinzo Hub, so the list still needs confirming with the Shinzo team.
var defaultSigners = map[string][]string{
	"Ethereum__Mainnet": {
		"0248181df75a6b144629590a904fc1855de4ccf684c87b911e56b13012da814064",
		"033cadecaf3b3c372deac4a014c8a1cf160e95f3f0f1be6e2a5424c8f704b5aa22",
		"03932f391db69c526fbf6a0f6451318d9f9841bed0650c775956578a56e900af03",
		"03da66edacb00285d9bbf0fc26bb19aa83dc3a61786c9fff7b3aa0a90f4414fc10",
	},
}

// trust is who we believe, and how many of them have to agree.
type trust struct {
	signers map[string]*secp256k1.PublicKey
	need    int
}

// newTrust wants more than two thirds of the signers when need is 0.
func newTrust(keys []string, need int) (trust, error) {
	t := trust{signers: map[string]*secp256k1.PublicKey{}, need: need}
	for _, k := range keys {
		k = strings.ToLower(strings.TrimPrefix(k, "0x"))
		raw, err := hex.DecodeString(k)
		if err != nil || len(raw) != secp256k1.PubKeyBytesLenCompressed {
			return trust{}, fmt.Errorf("signer %q isn't a compressed public key in hex", k)
		}
		pub, err := secp256k1.ParsePubKey(raw)
		if err != nil {
			return trust{}, fmt.Errorf("signer %q: %w", k, err)
		}
		t.signers[k] = pub
	}
	if need == 0 && len(t.signers) > 0 {
		t.need = len(t.signers)*2/3 + 1
	}
	if t.need < 0 || t.need > len(t.signers) {
		return trust{}, fmt.Errorf("can't need %d signers out of %d", need, len(t.signers))
	}
	return t, nil
}

type signature struct {
	BlockNumber uint64 `json:"blockNumber"`
	MerkleRoot  string `json:"merkleRoot"`
	Identity    string `json:"signatureIdentity"`
	Value       string `json:"signatureValue"`
}

func (t trust) valid(s signature) bool {
	key, ok := t.signers[s.Identity]
	if !ok {
		return false
	}
	root, err := hex.DecodeString(s.MerkleRoot)
	if err != nil {
		return false
	}
	value, err := hex.DecodeString(s.Value)
	if err != nil {
		return false
	}
	sig, err := ecdsa.ParseDERSignature(value)
	if err != nil {
		return false
	}
	sum := sha256.Sum256(root)
	return sig.Verify(sum[:], key)
}

// signedRoot returns the root that enough different signers agree on.
func (t trust) signedRoot(sigs []signature) (string, error) {
	signedBy := map[string]map[string]bool{}
	for _, s := range sigs {
		if !t.valid(s) {
			continue
		}
		if signedBy[s.MerkleRoot] == nil {
			signedBy[s.MerkleRoot] = map[string]bool{}
		}
		signedBy[s.MerkleRoot][s.Identity] = true
	}
	best, votes, tied := "", 0, false
	for root, who := range signedBy {
		switch {
		case len(who) > votes:
			best, votes, tied = root, len(who), false
		case len(who) == votes:
			tied = true
		}
	}
	if votes < t.need {
		return "", fmt.Errorf("%w: %d trusted signers agree, need %d", errUnverified, votes, t.need)
	}
	if tied {
		return "", fmt.Errorf("%w: signers are split between different versions", errUnverified)
	}
	return best, nil
}

// signedCIDs is every document in a block that the signers vouched for.
type signedCIDs map[string]bool

func newSignedCIDs(root string, cids []string) (signedCIDs, error) {
	got, err := merkleRoot(cids)
	if err != nil {
		return nil, fmt.Errorf("%w: document list: %w", errUnverified, err)
	}
	if got != root {
		return nil, fmt.Errorf("%w: document list isn't the signed one", errUnverified)
	}
	signed := signedCIDs{}
	for _, c := range cids {
		signed[c] = true
	}
	return signed, nil
}

// check proves that a signed document holds exactly these values.
func (s signedCIDs) check(docs []document, fields map[string][]byte) error {
	if len(docs) != 1 {
		return fmt.Errorf("%w: document has %d versions, want 1", errUnverified, len(docs))
	}
	d := docs[0]
	address, err := d.address()
	if err != nil {
		return fmt.Errorf("%w: %w", errUnverified, err)
	}
	if !s[address] {
		return fmt.Errorf("%w: document isn't signed", errUnverified)
	}
	for name, value := range fields {
		if !slices.Contains(d.Links, fieldLink{CID: fieldCID(d.Schema, name, value), Field: name}) {
			return fmt.Errorf("%w: %s isn't the signed value", errUnverified, name)
		}
	}
	return nil
}

var dataRe = regexp.MustCompile(`^(0x)?([0-9a-fA-F]{2})*$`)

// checkReceipts rebuilds the block's receiptsRoot. A match proves what's in every log, their order,
// and that none is missing. It doesn't cover transaction hashes, receipts don't have them.
// Logs and transactions must be sorted by index.
func checkReceipts(root string, txs []txDoc, logs []logDoc) error {
	receipts := make(types.Receipts, len(txs))
	for i, tx := range txs {
		kind, errType := strconv.ParseUint(tx.Type, 0, 8)
		gas, errGas := strconv.ParseUint(tx.CumulativeGasUsed, 0, 64)
		if errType != nil || errGas != nil || tx.Index != uint64(i) {
			return fmt.Errorf("%w: transaction %d is missing or malformed", errUnverified, i)
		}
		receipts[i] = &types.Receipt{Type: uint8(kind), CumulativeGasUsed: gas}
		if tx.Status {
			receipts[i].Status = types.ReceiptStatusSuccessful
		}
	}
	lastTx := uint64(0)
	for i, l := range logs {
		// A log index counts across the whole block, so transactions can only go up.
		if l.LogIndex != uint64(i) || l.TransactionIndex < lastTx || l.TransactionIndex >= uint64(len(txs)) {
			return fmt.Errorf("%w: log %d is missing or out of order", errUnverified, i)
		}
		lastTx = l.TransactionIndex
		// The helpers below quietly pad or cut bad hex, so check it first.
		if !addressRe.MatchString(l.Address) || !dataRe.MatchString(l.Data) || oneOrMany(l.Topics).valid(hashRe) != nil {
			return fmt.Errorf("%w: log %d is malformed", errUnverified, i)
		}
		entry := &types.Log{Address: common.HexToAddress(l.Address), Data: common.FromHex(l.Data)}
		for _, topic := range l.Topics {
			entry.Topics = append(entry.Topics, common.HexToHash(topic))
		}
		r := receipts[l.TransactionIndex]
		r.Logs = append(r.Logs, entry)
	}
	for _, r := range receipts {
		r.Bloom = types.CreateBloom(r)
	}
	if got := types.DeriveSha(receipts, trie.NewStackTrie(nil)).Hex(); !strings.EqualFold(got, root) {
		return fmt.Errorf("%w: logs don't match the block's receiptsRoot", errUnverified)
	}
	return nil
}
