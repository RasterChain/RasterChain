// Private archive replay only. No state commit, consensus changes or public
// tracing endpoints. Internal frames come from the pinned EVM, never logs.
package main

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/trie"
)

// CallIndex is zero-based in transaction entry order. Depth 1 is an
// immediate child of the outer transaction. Success describes this frame
// alone. Reverted includes rollback by any ancestor or the transaction.
type internalCall struct {
	TransactionHash  common.Hash    `json:"transactionHash"`
	TransactionIndex uint64         `json:"transactionIndex"`
	CallIndex        uint64         `json:"callIndex"`
	Depth            uint64         `json:"depth"`
	Type             string         `json:"type"`
	From             common.Address `json:"from"`
	To               common.Address `json:"to"`
	ValueWei         string         `json:"valueWei"`
	TransferredWei   string         `json:"transferredWei"`
	GasUsed          uint64         `json:"gasUsed"`
	Success          bool           `json:"success"`
	Reverted         bool           `json:"reverted"`
	Error            string         `json:"error,omitempty"`
}

// A warm call costs at least 100 gas in the pinned London profile, with
// at most 1/5 of spent gas refunded. Never return a partial block on limits.
const (
	maxActivityFrames = runtimeGas / 80
	maxActivityTxs    = runtimeGas / (21000 * 4 / 5)
)

type activityTracer struct {
	ctx      context.Context
	env      *vm.EVM
	detach   func() bool
	err      error
	txHash   common.Hash
	txIndex  uint64
	start    int
	stack    []int
	calls    []internalCall
	seen     map[common.Address]bool
	accounts []common.Address
}

var _ vm.EVMLogger = (*activityTracer)(nil)

func (t *activityTracer) touch(a common.Address) {
	if !t.seen[a] {
		t.seen[a] = true
		t.accounts = append(t.accounts, a)
	}
}

func (*activityTracer) CaptureTxStart(uint64) {}
func (*activityTracer) CaptureTxEnd(uint64)   {}
func (*activityTracer) CaptureState(uint64, vm.OpCode, uint64, uint64, *vm.ScopeContext, []byte, int, error) {
}
func (*activityTracer) CaptureFault(uint64, vm.OpCode, uint64, uint64, *vm.ScopeContext, int, error) {
}

func (t *activityTracer) CaptureStart(env *vm.EVM, from, to common.Address, _ bool, _ []byte, _ uint64, _ *big.Int) {
	t.env = env
	t.detach = context.AfterFunc(t.ctx, env.Cancel)
	t.touch(from)
	t.touch(to)
}

func (t *activityTracer) CaptureEnd([]byte, uint64, error) {
	t.detach()
	t.env, t.detach = nil, nil
}

func (t *activityTracer) CaptureEnter(op vm.OpCode, from, to common.Address, _ []byte, _ uint64, value *big.Int) {
	if t.err != nil {
		return
	}
	if len(t.calls) >= maxActivityFrames {
		t.err = errors.New("internal activity exceeds block replay bounds")
		t.env.Cancel()
		return
	}
	row := internalCall{
		TransactionHash: t.txHash, TransactionIndex: t.txIndex,
		CallIndex: uint64(len(t.calls) - t.start), Depth: uint64(len(t.stack) + 1),
		Type: op.String(), From: from, To: to, ValueWei: "0", TransferredWei: "0",
	}
	// DELEGATECALL inherits the caller's value. CALLCODE runs foreign
	// code in the caller's account. Neither moves value to the code owner.
	switch op {
	case vm.CALL, vm.CREATE, vm.CREATE2, vm.SELFDESTRUCT:
		if value != nil {
			row.ValueWei = value.String()
		}
	case vm.STATICCALL, vm.DELEGATECALL, vm.CALLCODE:
	default:
		t.err = errors.New("unrecognized EVM call frame")
		t.env.Cancel()
		return
	}
	t.touch(from)
	t.touch(to)
	t.stack = append(t.stack, len(t.calls))
	t.calls = append(t.calls, row)
}

func (t *activityTracer) CaptureExit(_ []byte, gasUsed uint64, err error) {
	if t.err != nil {
		return
	}
	n := len(t.stack)
	if n == 0 {
		t.err = errors.New("unbalanced EVM call trace")
		return
	}
	row := &t.calls[t.stack[n-1]]
	t.stack = t.stack[:n-1]
	row.GasUsed, row.Success = gasUsed, err == nil
	if err != nil {
		row.Error = err.Error()
	}
}

// A single forward pass propagates failures to descendants without
// rescanning deep subtrees on every exit. Sibling calls remain independent.
func (t *activityTracer) finish(receipt *types.Receipt) error {
	if t.err != nil {
		return t.err
	}
	if len(t.stack) != 0 || t.env != nil || receipt == nil ||
		receipt.TxHash != t.txHash || uint64(receipt.TransactionIndex) != t.txIndex {
		return errInvalidBlock
	}
	var failedDepth uint64
	for i := t.start; i < len(t.calls); i++ {
		row := &t.calls[i]
		if row.Depth <= failedDepth {
			failedDepth = 0
		}
		if !row.Success && failedDepth == 0 {
			failedDepth = row.Depth
		}
		row.Reverted = receipt.Status != types.ReceiptStatusSuccessful || failedDepth != 0
		// A self-call cannot transfer to a different account. A London
		// self-destruct to self deletes the funds instead of paying them.
		if !row.Reverted && row.From != row.To {
			row.TransferredWei = row.ValueWei
		}
	}
	return nil
}

// The second result is a deduplicated list of EVM accounts to refresh
// from the final canonical state, including fee payers and the tip recipient.
// Native maturity credits are indexed separately. Never infer a balance
// from the sum of call values, especially for destroyed or reverted accounts.
func (e *rasterEngine) replayActivity(ctx context.Context, block *types.Block) ([]internalCall, []common.Address, error) {
	if ctx == nil || e == nil || e.chain == nil || block == nil {
		return nil, nil, errInvalidBlock
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	h := block.Header()
	txs := block.Transactions()
	if h.Number == nil || !h.Number.IsUint64() || h.Number.Sign() == 0 ||
		h.GasLimit != runtimeGas || h.GasUsed > h.GasLimit || len(txs) > maxActivityTxs {
		return nil, nil, errInvalidBlock
	}
	number, digest := h.Number.Uint64(), h.Hash()
	if e.chain.GetCanonicalHash(number) != digest {
		return nil, nil, errStaleWork
	}
	if err := e.VerifyUncles(e.chain, block); err != nil {
		return nil, nil, err
	}
	if types.DeriveSha(txs, trie.NewStackTrie(nil)) != h.TxHash {
		return nil, nil, errInvalidBlock
	}
	parent := e.chain.GetHeader(h.ParentHash, number-1)
	if parent == nil || e.chain.GetCanonicalHash(number-1) != h.ParentHash {
		return nil, nil, errStaleWork
	}
	view, err := e.chain.StateAt(parent.Root)
	if err != nil {
		return nil, nil, err
	}
	if err := e.BeginRasterBlock(parent, h, view); err != nil {
		return nil, nil, err
	}
	trace := &activityTracer{ctx: ctx, calls: []internalCall{}, seen: make(map[common.Address]bool)}
	trace.touch(h.Coinbase)
	config := e.chain.Config()
	signer := types.MakeSigner(config, h.Number, h.Time)
	gas := new(core.GasPool).AddGas(h.GasLimit)
	receipts := make(types.Receipts, 0, len(txs))
	var used uint64
	for i, tx := range txs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		// The VM can reject a creation before CaptureStart. The sender
		// still pays for execution, including when the receipt failed.
		from, err := types.Sender(signer, tx)
		if err != nil {
			return nil, nil, err
		}
		trace.touch(from)
		trace.txHash, trace.txIndex, trace.start = tx.Hash(), uint64(i), len(trace.calls)
		view.SetTxContext(trace.txHash, i)
		receipt, err := core.ApplyTransaction(config, e.chain, &h.Coinbase, gas, view,
			h, tx, &used, vm.Config{Tracer: trace})
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if err != nil {
			return nil, nil, err
		}
		if err := trace.finish(receipt); err != nil {
			return nil, nil, err
		}
		if to := tx.To(); to != nil {
			trace.touch(*to)
		} else {
			trace.touch(receipt.ContractAddress)
		}
		receipts = append(receipts, receipt)
	}
	if err := e.CompleteRasterBlock(h, view); err != nil {
		return nil, nil, err
	}
	root := view.IntermediateRoot(true)
	if err := view.Error(); err != nil {
		return nil, nil, err
	}
	if root != h.Root || used != h.GasUsed || gas.Gas() != h.GasLimit-used ||
		types.CreateBloom(receipts) != h.Bloom || types.DeriveSha(receipts, trie.NewStackTrie(nil)) != h.ReceiptHash {
		return nil, nil, errInvalidBlock
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if e.chain.GetCanonicalHash(number) != digest {
		return nil, nil, errStaleWork
	}
	return trace.calls, trace.accounts, nil
}
