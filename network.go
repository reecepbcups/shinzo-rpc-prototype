package main

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// network is a chain a Shinzo host can hold. Every collection name on the host starts with the prefix.
type network struct {
	prefix  string
	chainID uint64
}

var networks = map[string]network{
	"ethereum-mainnet": {prefix: "Ethereum__Mainnet", chainID: 1},
	"ethereum-sepolia": {prefix: "Ethereum__Sepolia", chainID: 11155111},
	"ethereum-hoodi":   {prefix: "Ethereum__Hoodi", chainID: 560048},
	"base-mainnet":     {prefix: "Base__Mainnet", chainID: 8453},
	"base-sepolia":     {prefix: "Base__Sepolia", chainID: 84532},
	"arbitrum-mainnet": {prefix: "Arbitrum__Mainnet", chainID: 42161},
	"optimism-mainnet": {prefix: "Optimism__Mainnet", chainID: 10},
	"polygon-mainnet":  {prefix: "Polygon__Mainnet", chainID: 137},
}

// prefixRe is the same rule Shinzo hosts use. It also keeps the prefix safe to put in a query.
var prefixRe = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*__[A-Z][A-Za-z0-9]*$`)

func networkNames() string {
	return strings.Join(slices.Sorted(maps.Keys(networks)), ", ")
}

// findNetwork takes a known name, or a collection prefix with its chain ID for any other EVM chain.
func findNetwork(name string, chainID uint64) (network, error) {
	if n, ok := networks[name]; ok {
		if chainID != 0 && chainID != n.chainID {
			return network{}, fmt.Errorf("%s has chain ID %d, not %d", name, n.chainID, chainID)
		}
		return n, nil
	}
	if !prefixRe.MatchString(name) {
		return network{}, fmt.Errorf("unknown network %q, use one of %s, or a prefix like Celo__Mainnet", name, networkNames())
	}
	if chainID == 0 {
		return network{}, errors.New("a custom network needs -chain-id too")
	}
	return network{prefix: name, chainID: chainID}, nil
}
