// Validate and inspect the draft mainnet genesis without starting consensus.
package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params/types/genesisT"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

const (
	openingUnix          int64 = 1798812000
	openingChainID             = 45780
	openingGenesis             = "0xa985b5600739efbcbf66ae28f0d80a99be407e1610acc463a15b3b3a9af2d5fb"
	openingFounder             = "0xeBA9F25bc24d0AAe71Dc36A8d1867c03F225169E"
	openingFounderReward       = 2
)

//go:embed genesis.json
var openingTemplate []byte

//go:embed network.json
var openingNetwork []byte

//go:embed founder.json
var openingRecipient []byte

var (
	errOpeningIdentity      = errors.New("invalid opening identity or replacement genesis")
	errBeforeOpening        = errors.New("local UTC is before the opening")
	errEarlyTimestamp       = errors.New("block timestamp precedes the opening")
)

type chainStatus struct {
	ChainID       uint64 `json:"chainId"`
	Height        uint64 `json:"height"`
	Genesis       string `json:"genesis"`
	StateRoot     string `json:"stateRoot"`
	GasLimit      uint64 `json:"gasLimit"`
	GasUsed       uint64 `json:"gasUsed"`
	Difficulty    string `json:"difficulty"`
	BaseFee       string `json:"baseFee"`
	Transactions  int    `json:"transactions"`
	Allocations   int    `json:"allocations"`
	Founder       string `json:"founder"`
	Opening       int64  `json:"opening"`
	Now           int64  `json:"now"`
	Status        string `json:"status"`
	Verified      bool   `json:"verified"`
	Miners        int    `json:"miners"`
	Peers         int    `json:"peers"`
	StrongReward  int    `json:"strongReward"`
	WeakReward    int    `json:"weakReward"`
	FounderReward int    `json:"founderReward"`
}

// Validate the draft identity and allocation. Publication and activation
// metadata are informational for this local inspection.
func openingConfig(template, network, recipient []byte) (*genesisT.Genesis, error) {
	if fmt.Sprintf("%x", sha256.Sum256(template)) != "3edec177a2f86bcf08dd26f1f2293946f1d04047cfdc8ac94d4eed219ae44ac0" {
		return nil, errOpeningIdentity
	}
	var n struct {
		Mainnet struct {
			ChainID uint64
		}
	}
	var f struct {
		PublicAddress, PerCanonicalRewardBlockWei, PremineWei, ExtraTransferFeeWei string
		OwnerConfirmed bool
	}
	var g genesisT.Genesis
	if json.Unmarshal(network, &n) != nil || n.Mainnet.ChainID != openingChainID ||
		json.Unmarshal(recipient, &f) != nil || !f.OwnerConfirmed ||
		f.PublicAddress != openingFounder || f.PremineWei != "0" || f.ExtraTransferFeeWei != "0" ||
		f.PerCanonicalRewardBlockWei != fmt.Sprintf("%d", openingFounderReward*int64(1e18)) ||
		g.UnmarshalJSON(template) != nil || g.Config == nil || g.Config.GetChainID() == nil ||
		g.Config.GetChainID().Cmp(big.NewInt(openingChainID)) != 0 || g.Timestamp != uint64(openingUnix) || len(g.Alloc) != 0 {
		return nil, errOpeningIdentity
	}
	return &g, nil
}

func commitDraftGenesis(db ethdb.Database) (*types.Block, error) {
	g, err := openingConfig(openingTemplate, openingNetwork, openingRecipient)
	if err != nil {
		return nil, err
	}
	trie := triedb.NewDatabase(db, nil)
	block, err := core.CommitGenesis(g, db, trie)
	err = errors.Join(err, trie.Close())
	if err != nil {
		return nil, err
	}
	if block == nil || block.Hash().Hex() != openingGenesis || rawdb.ReadCanonicalHash(db, 0) != block.Hash() {
		return nil, errOpeningIdentity
	}
	return block, nil
}

func openDraftGenesis() (*types.Block, error) {
	db := rawdb.NewMemoryDatabase()
	block, err := commitDraftGenesis(db)
	return block, errors.Join(err, db.Close())
}

// Only the explicit headless command persists the draft. Never offer existing
// data to chain startup, automatic database recovery or a writable reopen.
func prepareArchive(dir string) (err error) {
	expected := rawdb.NewMemoryDatabase()
	defer expected.Close()
	if _, err := commitDraftGenesis(expected); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err == nil {
		// Only the creator may initialize. An interrupted creation remains
		// untouched on retry, even if it left an empty directory.
		db, err := leveldb.OpenFile(dir, &opt.Options{ErrorIfExist: true})
		if err != nil {
			return err
		}
		var batch leveldb.Batch
		it := expected.NewIterator(nil, nil)
		for it.Next() {
			batch.Put(it.Key(), it.Value())
		}
		err = it.Error()
		it.Release()
		if err == nil {
			err = db.Write(&batch, &opt.WriteOptions{Sync: true})
		}
		if err = errors.Join(err, db.Close()); err != nil {
			return err
		}
	} else if !os.IsExist(err) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return errOpeningIdentity
	}
	db, err := leveldb.OpenFile(dir, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	// Compare the entire sorted store, including all head pointers and
	// config. A stray body or side header must fail even at canonical zero.
	want := expected.NewIterator(nil, nil)
	defer want.Release()
	got := db.NewIterator(nil, nil)
	defer got.Release()
	for want.Next() {
		if !got.Next() || !bytes.Equal(want.Key(), got.Key()) || !bytes.Equal(want.Value(), got.Value()) {
			return errOpeningIdentity
		}
	}
	if got.Next() {
		return errOpeningIdentity
	}
	return errors.Join(want.Error(), got.Error())
}

func draftStatus(b *types.Block, now time.Time) chainStatus {
	status := "before-opening"
	if now.Unix() >= openingUnix {
		status = "awaiting-verification"
	}
	return chainStatus{
		ChainID: openingChainID, Height: b.NumberU64(), Genesis: b.Hash().Hex(), StateRoot: b.Root().Hex(),
		GasLimit: b.GasLimit(), GasUsed: b.GasUsed(), Difficulty: b.Difficulty().String(), BaseFee: b.BaseFee().String(),
		Transactions: len(b.Transactions()), Founder: openingFounder, Opening: openingUnix, Now: now.Unix(), Status: status,
		StrongReward: 6, WeakReward: 2, FounderReward: openingFounderReward,
	}
}

// A timely arrival and a timely block are independently necessary.
// Passing both says nothing about proof validity or release approval.
func checkOpeningTime(now time.Time, timestamp uint64) error {
	if now.Unix() < openingUnix {
		return errBeforeOpening
	}
	if timestamp < uint64(openingUnix) {
		return errEarlyTimestamp
	}
	return nil
}

// Header timing is a preflight check. Consensus checks belong to the node.
func checkHeaderTime(now time.Time, h *types.Header) error {
	if h == nil || h.Number == nil || !h.Number.IsUint64() || h.Number.Sign() == 0 {
		return errOpeningIdentity
	}
	return checkOpeningTime(now, h.Time)
}
