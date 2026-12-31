package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Small on purpose, these are other people's hosts.
const blocksAtOnce = 4

// errBadParams means the caller sent an invalid request.
var errBadParams = errors.New("invalid params")

var (
	addressRe = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	hashRe    = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)
)

// oneOrMany accepts null, a string, or a list of strings. Empty matches anything.
type oneOrMany []string

func (o *oneOrMany) UnmarshalJSON(b []byte) error {
	var one *string
	if err := json.Unmarshal(b, &one); err == nil {
		if one != nil {
			*o = oneOrMany{*one}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return fmt.Errorf("want a string or a list of strings: %w", err)
	}
	*o = many
	return nil
}

func (o oneOrMany) matches(s string) bool {
	if len(o) == 0 {
		return true
	}
	for _, want := range o {
		if strings.EqualFold(want, s) {
			return true
		}
	}
	return false
}

func (o oneOrMany) valid(re *regexp.Regexp) error {
	for _, s := range o {
		if !re.MatchString(s) {
			return fmt.Errorf("%w: bad hex value %q", errBadParams, s)
		}
	}
	return nil
}

type logFilter struct {
	FromBlock string      `json:"fromBlock"`
	ToBlock   string      `json:"toBlock"`
	BlockHash string      `json:"blockHash"`
	Address   oneOrMany   `json:"address"`
	Topics    []oneOrMany `json:"topics"`
}

func (f logFilter) validate() error {
	if f.BlockHash != "" {
		if f.FromBlock != "" || f.ToBlock != "" {
			return fmt.Errorf("%w: use blockHash or a block range, not both", errBadParams)
		}
		if !hashRe.MatchString(f.BlockHash) {
			return fmt.Errorf("%w: bad blockHash", errBadParams)
		}
	}
	if len(f.Topics) > 4 {
		return fmt.Errorf("%w: at most 4 topics", errBadParams)
	}
	for _, t := range f.Topics {
		if err := t.valid(hashRe); err != nil {
			return err
		}
	}
	return f.Address.valid(addressRe)
}

func (f logFilter) matches(l logDoc) bool {
	if len(l.Topics) < len(f.Topics) || !f.Address.matches(l.Address) {
		return false
	}
	for i, t := range f.Topics {
		if !t.matches(l.Topics[i]) {
			return false
		}
	}
	return true
}

type rpcLog struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	BlockNumber      string   `json:"blockNumber"`
	TransactionHash  string   `json:"transactionHash"`
	TransactionIndex string   `json:"transactionIndex"`
	BlockHash        string   `json:"blockHash"`
	BlockTimestamp   string   `json:"blockTimestamp"`
	LogIndex         string   `json:"logIndex"`
	Removed          bool     `json:"removed"`
}

func toRPCLog(l logDoc, timestamp uint64) rpcLog {
	topics := l.Topics
	if topics == nil {
		topics = []string{}
	}
	return rpcLog{
		Address:          strings.ToLower(l.Address),
		Topics:           topics,
		Data:             "0x" + strings.TrimPrefix(l.Data, "0x"),
		BlockNumber:      hexUint(l.BlockNumber),
		TransactionHash:  l.TransactionHash,
		TransactionIndex: hexUint(l.TransactionIndex),
		BlockHash:        l.BlockHash,
		BlockTimestamp:   hexUint(timestamp),
		LogIndex:         hexUint(l.LogIndex),
		Removed:          l.Removed == "true",
	}
}

func hexUint(n uint64) string { return "0x" + strconv.FormatUint(n, 16) }

func (s *server) getLogs(ctx context.Context, f logFilter) ([]rpcLog, error) {
	if err := f.validate(); err != nil {
		return nil, err
	}
	blocks, err := s.blocksFor(ctx, f)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	perBlock := make([][]rpcLog, len(blocks))
	slots := make(chan struct{}, blocksAtOnce)
	var wg sync.WaitGroup
	for i, b := range blocks {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			logs, err := s.matchingLogs(ctx, b, f)
			if err != nil {
				cancel(err)
				return
			}
			perBlock[i] = logs
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}

	all := []rpcLog{}
	for _, logs := range perBlock {
		all = append(all, logs...)
	}
	return all, nil
}

func (s *server) matchingLogs(ctx context.Context, b blockDoc, f logFilter) ([]rpcLog, error) {
	timestamp, err := strconv.ParseUint(b.Timestamp, 0, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: block %d has a bad timestamp: %w", errUnavailable, b.Number, err)
	}
	logs, err := s.host.logs(ctx, b)
	if err != nil {
		return nil, err
	}
	var out []rpcLog
	for _, l := range logs {
		if f.matches(l) {
			out = append(out, toRPCLog(l, timestamp))
		}
	}
	return out, nil
}

// blocksFor returns the blocks a filter covers. A missing block is an error, never a silently short answer.
func (s *server) blocksFor(ctx context.Context, f logFilter) ([]blockDoc, error) {
	if f.BlockHash != "" {
		blocks, err := s.host.blocks(ctx, fmt.Sprintf(`filter: {hash: {_eq: %q}}`, strings.ToLower(f.BlockHash)))
		if err != nil {
			return nil, err
		}
		if len(blocks) != 1 {
			return nil, fmt.Errorf("%w: it has %d blocks with that hash", errUnavailable, len(blocks))
		}
		return blocks, nil
	}

	head, err := s.host.head(ctx)
	if err != nil {
		return nil, err
	}
	from, err := blockNumber(f.FromBlock, head)
	if err != nil {
		return nil, err
	}
	to, err := blockNumber(f.ToBlock, head)
	if err != nil {
		return nil, err
	}
	if from > to {
		return nil, fmt.Errorf("%w: fromBlock is after toBlock", errBadParams)
	}
	if to > head {
		return nil, fmt.Errorf("%w: its newest block is %d", errUnavailable, head)
	}
	if to-from >= s.maxBlocks {
		return nil, fmt.Errorf("%w: range is over %d blocks", errUnavailable, s.maxBlocks)
	}

	blocks, err := s.host.blocks(ctx, fmt.Sprintf(`filter: {number: {_geq: %d, _leq: %d}}, order: {number: ASC}`, from, to))
	if err != nil {
		return nil, err
	}
	for i := range to - from + 1 {
		if i >= uint64(len(blocks)) || blocks[i].Number != from+i {
			return nil, fmt.Errorf("%w: block %d is missing or stored twice", errUnavailable, from+i)
		}
	}
	if uint64(len(blocks)) != to-from+1 {
		return nil, fmt.Errorf("%w: block %d is stored twice", errUnavailable, to)
	}
	return blocks, nil
}

func blockNumber(tag string, head uint64) (uint64, error) {
	switch tag {
	case "", "latest":
		return head, nil
	case "earliest":
		return 0, nil
	case "safe", "finalized", "pending":
		return 0, fmt.Errorf("%w: it doesn't track the %q block", errUnavailable, tag)
	}
	digits, ok := strings.CutPrefix(tag, "0x")
	n, err := strconv.ParseUint(digits, 16, 64)
	if !ok || err != nil {
		return 0, fmt.Errorf("%w: bad block number %q", errBadParams, tag)
	}
	return n, nil
}
