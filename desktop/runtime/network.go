package main

import (
    "encoding/json"
    "errors"
    "math/big"

    "github.com/ethereum/go-ethereum/common"
    "github.com/ethereum/go-ethereum/core"
    "github.com/ethereum/go-ethereum/params/types/genesisT"
)

type launchTerms struct {
    HalfLife uint64
    FirstTarget common.Hash
}

type openingRecord struct {
    genesis *genesisT.Genesis
    hash common.Hash
    network uint64
    terms launchTerms
}

// All nodes derive the work anchor from the same empty genesis and the
// embedded network parameters. No external service participates in startup.
func readOpening() (*openingRecord, error) {
    genesis, err := openingConfig(openingTemplate, openingNetwork, openingRecipient)
    if err != nil {
        return nil, err
    }
    var network struct {
        Mainnet struct {
            PeerNetworkID uint64
            GenesisHash common.Hash
            ASERTHalfLifeSeconds uint64
        }
    }
    if err := json.Unmarshal(openingNetwork, &network); err != nil {
        return nil, err
    }
    n := network.Mainnet
    if n.PeerNetworkID != openingChainID || n.ASERTHalfLifeSeconds == 0 ||
        genesis.Difficulty == nil || genesis.Difficulty.Sign() <= 0 {
        return nil, errors.New("invalid embedded network or difficulty parameters")
    }
    hash := core.GenesisToBlock(genesis, nil).Hash()
    if hash.Hex() != openingGenesis || hash != n.GenesisHash {
        return nil, errOpeningIdentity
    }
    max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
    anchor := max.Quo(max, genesis.Difficulty)
    terms := launchTerms{HalfLife: n.ASERTHalfLifeSeconds, FirstTarget: common.BigToHash(anchor)}
    return &openingRecord{genesis, hash, n.PeerNetworkID, terms}, nil
}
