package main

import (
	"bytes"
	"errors"
	"math/big"
	"sort"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	maxLocalTransactions = 512
	maxLocalTxBytes      = 128 << 10
	maxLocalPoolBytes    = 4 << 20
	localTxLifetime      = 30 * time.Minute
)

var errLocalNonceOccupied = errors.New("a different local transaction already uses this nonce")

type localTransaction struct {
	tx      *types.Transaction
	sender  common.Address
	cost    *big.Int
	expires time.Time
}

type transactionPool struct {
	mu      sync.Mutex
	entries []localTransaction // Sorted by sender address, then by nonce.
	bytes   uint64
}

// Recheck account state against the selected parent and apply the same
// pre-transaction reward maturity as the block builder. The trie is untouched.
func (e *rasterEngine) transactionView(parent, child *types.Header) (*state.StateDB, error) {
	view, err := e.chain.StateAt(parent.Root)
	if err != nil {
		return nil, err
	}
	if err := e.BeginRasterBlock(parent, child, view); err != nil {
		return nil, err
	}
	return view, view.Error()
}

func (e *rasterEngine) transactionHeader(parent *types.Header) *types.Header {
	return &types.Header{
		ParentHash: parent.Hash(),
		Number:     new(big.Int).Add(parent.Number, big.NewInt(1)),
		Time:       parent.Time + 1,
		GasLimit:   runtimeGas,
		BaseFee:    eip1559.CalcBaseFee(e.chain.Config(), parent),
	}
}

func (p *transactionPool) prune(view *state.StateDB, now time.Time) {
	kept := p.entries[:0]
	for _, entry := range p.entries {
		nonce := view.GetNonce(entry.sender)
		if !now.Before(entry.expires) || (view.Error() == nil && entry.tx.Nonce() < nonce) {
			p.bytes -= entry.tx.Size()
			continue
		}
		kept = append(kept, entry)
	}
	clear(p.entries[len(kept):])
	p.entries = kept
}

func localSenderIsEOA(view *state.StateDB, sender common.Address) bool {
	code := view.GetCodeHash(sender)
	return code == (common.Hash{}) || code == types.EmptyCodeHash
}

func (e *rasterEngine) queueTransaction(tx *types.Transaction) error {
	if err := validateTransactions(types.Transactions{tx}); err != nil {
		return err
	}
	pool := &e.txPool
	pool.mu.Lock()
	defer pool.mu.Unlock()
	parent := e.chain.CurrentBlock()
	child := e.transactionHeader(parent)
	config := e.chain.Config()
	signer := types.MakeSigner(config, child.Number, child.Time)
	options := txpool.ValidationOptions{
		Config:  config,
		Accept:  1<<types.LegacyTxType | 1<<types.AccessListTxType | 1<<types.DynamicFeeTxType,
		MaxSize: maxLocalTxBytes,
		MinTip:  new(big.Int),
	}
	if err := txpool.ValidateTransaction(tx, child, signer, &options); err != nil {
		return err
	}
	if tx.Nonce() == ^uint64(0) {
		return core.ErrNonceMax
	}
	if tx.GasFeeCapIntCmp(child.BaseFee) < 0 {
		return core.ErrFeeCapTooLow
	}
	sender, err := types.Sender(signer, tx)
	if err != nil {
		return err
	}
	view, err := e.transactionView(parent, child)
	if err != nil {
		return err
	}
	if !localSenderIsEOA(view, sender) {
		return core.ErrSenderNoEOA
	}
	next, remaining := view.GetNonce(sender), view.GetBalance(sender).ToBig()
	if tx.Nonce() < next {
		return core.ErrNonceTooLow
	}

	now := time.Now()
	pool.prune(view, now)
	if err := view.Error(); err != nil {
		return err
	}
	for _, entry := range pool.entries {
		if entry.sender != sender || entry.tx.Nonce() > tx.Nonce() {
			continue
		}
		if entry.tx.Nonce() == tx.Nonce() {
			if entry.tx.Hash() == tx.Hash() {
				return nil
			}
			return errLocalNonceOccupied
		}
		if entry.tx.Nonce() == next && entry.tx.GasFeeCapIntCmp(child.BaseFee) >= 0 {
			next++
			remaining.Sub(remaining, entry.cost)
		}
	}
	if tx.Nonce() != next {
		return core.ErrNonceTooHigh
	}
	cost, size := tx.Cost(), tx.Size()
	if remaining.Cmp(cost) < 0 {
		return core.ErrInsufficientFunds
	}
	if len(pool.entries) >= maxLocalTransactions || size > maxLocalPoolBytes-pool.bytes {
		return errors.New("local transaction pool is full")
	}
	if e.chain.CurrentBlock().Hash() != parent.Hash() {
		return errStaleWork
	}
	pool.entries = append(pool.entries, localTransaction{tx, sender, cost, now.Add(localTxLifetime)})
	pool.bytes += size
	sort.Slice(pool.entries, func(i, j int) bool {
		a, b := pool.entries[i], pool.entries[j]
		if a.sender != b.sender {
			return bytes.Compare(a.sender[:], b.sender[:]) < 0
		}
		return a.tx.Nonce() < b.tx.Nonce()
	})
	e.outgoing.Send(announcement{Tx: tx})
	return nil
}

func (e *rasterEngine) pendingTransactions(parent *types.Header) types.Transactions {
	if parent == nil {
		return nil
	}
	pool := &e.txPool
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if len(pool.entries) == 0 {
		return nil
	}

	child := e.transactionHeader(parent)
	view, err := e.transactionView(parent, child)
	if err != nil {
		return nil
	}
	now := time.Now()
	if parent.Hash() == e.chain.CurrentBlock().Hash() {
		pool.prune(view, now)
	}
	var selected types.Transactions
	var sender common.Address
	var remaining *big.Int
	var next uint64
	gas := uint64(runtimeGas)
	for _, entry := range pool.entries {
		if remaining == nil || sender != entry.sender {
			sender = entry.sender
			next, remaining = view.GetNonce(sender), view.GetBalance(sender).ToBig()
			if !localSenderIsEOA(view, sender) {
				remaining.SetInt64(-1)
			}
		}
		tx := entry.tx
		if !now.Before(entry.expires) || tx.Nonce() != next || tx.Gas() > gas ||
			tx.GasFeeCapIntCmp(child.BaseFee) < 0 || remaining.Cmp(entry.cost) < 0 {
			continue
		}
		selected = append(selected, tx)
		next++
		remaining.Sub(remaining, entry.cost)
		gas -= tx.Gas()
	}
	if view.Error() != nil {
		return nil
	}
	return selected
}
