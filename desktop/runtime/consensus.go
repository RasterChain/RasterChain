package main

import (
    "bytes"
    "errors"
    "math/big"
    "sync"
    "sync/atomic"
    "time"

    "github.com/ethereum/go-ethereum/common"
    "github.com/ethereum/go-ethereum/consensus"
    "github.com/ethereum/go-ethereum/consensus/misc/eip1559"
    "github.com/ethereum/go-ethereum/core"
    "github.com/ethereum/go-ethereum/core/state"
    "github.com/ethereum/go-ethereum/core/types"
    "github.com/ethereum/go-ethereum/crypto"
    "github.com/ethereum/go-ethereum/ethdb"
    "github.com/ethereum/go-ethereum/params/types/ctypes"
    "github.com/ethereum/go-ethereum/rlp"
    "github.com/ethereum/go-ethereum/rpc"
    "github.com/ethereum/go-ethereum/trie"
)

const (
    runtimeGas = 50_000_000
    workDomain = "RasterChain/45780/direct/1"
    maxPacketBytes = 12 << 20
)

var (
    errInvalidBlock = errors.New("invalid RasterChain block")
    errMissingWork = errors.New("missing block evidence")
    errStaleWork = errors.New("mining parent changed")
)

type rasterEngine struct {
    genesis common.Hash
    network uint64
    terms launchTerms
    config ctypes.ChainConfigurator
    db ethdb.Database
    chain *core.BlockChain
    importMu sync.Mutex
    inserting atomic.Pointer[verifiedImport]
    peerHeads sync.Map
    activePeers sync.Map // authenticated RasterChain peers and in-flight pulls
    book *peerBook
    fastProgress atomic.Int64
    synced atomic.Int64
    txPool transactionPool
    outgoing announcementFeed
    weakMu sync.Mutex
    waiting map[common.Hash]*types.Block
    miner *gpuMiner
}

var _ consensus.Engine = (*rasterEngine)(nil)

// Timely work seals an ordered prefix. Late standalone jobs can earn a share
// on their original ancestry but never add fork weight.
type blockEvidence struct {
    Weak []*types.Header
    Late []*types.Block
}

type blockPacket struct {
    Block *types.Block
    Weak []*types.Header
    Late []*types.Block
}

func (b blockEvidence) commit(pooled bool) []byte {
    raw, err := rlp.EncodeToBytes(b)
    if err != nil {
        return nil
    }
    out := crypto.Keccak256([]byte("RasterChain/evidence/1"), raw)
    out[0] = 0
    if pooled {
        out[0] = 1
    }
    return out
}

func (b blockEvidence) tip(parent *types.Header) common.Hash {
    if len(b.Weak) == 0 {
        return parent.Hash()
    }
    return b.Weak[len(b.Weak)-1].Hash()
}

type workTerms struct {
    target, bound, weight *big.Int
}

func (e *rasterEngine) work(parent *types.Header) (workTerms, error) {
    target, err := rasterChildTarget(e.terms.FirstTarget.Big(), uint64(openingUnix), e.terms.HalfLife, parent)
    if err != nil {
        return workTerms{}, err
    }
    limit := new(big.Int).Lsh(big.NewInt(1), 256)
    bound := new(big.Int).Lsh(target, 4)
    if bound.Cmp(limit) > 0 {
        bound.Set(limit)
    }
    unit := new(big.Int).Quo(new(big.Int).Lsh(limit, 32), bound)
    if !rewardUnit(unit) {
        return workTerms{}, errInvalidBlock
    }
    return workTerms{target, bound, unit}, nil
}

func (w workTerms) score(prior int) *big.Int {
    return new(big.Int).Mul(w.weight, big.NewInt(int64(prior+1)))
}

func (e *rasterEngine) jobID(p, h *types.Header, b blockEvidence, w workTerms) common.Hash {
    return rasterWorkID(workDomain, openingChainID, e.genesis, rewardPayee, p, h, w.target, b.tip(p))
}

func (e *rasterEngine) checkFields(parent, h *types.Header, b blockEvidence, w workTerms) error {
    if parent == nil || parent.Number == nil || !parent.Number.IsUint64() ||
        parent.Number.Uint64() == ^uint64(0) || h == nil || h.Number == nil || !h.Number.IsUint64() ||
        h.Number.Uint64() != parent.Number.Uint64()+1 || h.ParentHash != parent.Hash() ||
        (parent.Number.Sign() == 0 && parent.Hash() != e.genesis) || !rewardOwner(h.Coinbase) ||
        h.Time <= parent.Time || h.GasLimit != runtimeGas || h.GasUsed > runtimeGas ||
        h.UncleHash != types.EmptyUncleHash || h.WithdrawalsHash != nil || h.BlobGasUsed != nil ||
        h.ExcessBlobGas != nil || h.ParentBeaconRoot != nil || h.Difficulty == nil ||
        h.Difficulty.Cmp(w.score(len(b.Weak))) != 0 || h.BaseFee == nil ||
        h.BaseFee.Cmp(eip1559.CalcBaseFee(e.config, parent)) != 0 ||
        len(h.Extra) != 32 || h.Extra[0] > 1 || !bytes.Equal(h.Extra, b.commit(h.Extra[0] == 1)) {
        return errInvalidBlock
    }
    return nil
}

func (e *rasterEngine) verifyChain(p, h *types.Header, b blockEvidence) error {
    if len(b.Weak)+len(b.Late) > rewardProofCap {
        return errInvalidBlock
    }
    w, err := e.work(p)
    if err != nil {
        return err
    }
    for i, item := range b.Weak {
        prefix := blockEvidence{Weak: b.Weak[:i], Late: b.Late}
        if err := e.checkFields(p, item, prefix, w); err != nil {
            return err
        }
        if item.Time > h.Time || item.TxHash != h.TxHash {
            return errInvalidBlock
        }
        if _, err := verifyRasterSeal(item, e.jobID(p, item, prefix, w), w.target, w.bound, true); err != nil {
            return err
        }
    }
    if err := e.checkFields(p, h, b, w); err != nil {
        return err
    }
    _, err = verifyRasterSeal(h, e.jobID(p, h, b, w), w.target, w.bound, false)
    return err
}

func (e *rasterEngine) Author(h *types.Header) (common.Address, error) {
    if h == nil || !rewardOwner(h.Coinbase) {
        return common.Address{}, errInvalidBlock
    }
    return h.Coinbase, nil
}

// Only the serialized InsertChain call publishes a successful verification.
// Core-Geth checks headers on another goroutine, so capture the attempt at
// batch entry and consume it at most once, while that same call is active.
type verifiedImport struct {
    headers, evidence []byte
}

func (e *rasterEngine) consumeImport(attempt *verifiedImport, p, h *types.Header, b blockEvidence) bool {
    if attempt == nil || p == nil || p.Number == nil || h == nil || h.Number == nil ||
        h.Difficulty == nil || h.BaseFee == nil {
        return false
    }
    headers, err := rlp.EncodeToBytes([2]*types.Header{p, h})
    if err != nil || !bytes.Equal(headers, attempt.headers) {
        return false
    }
    evidence, err := rlp.EncodeToBytes(b)
    return err == nil && bytes.Equal(evidence, attempt.evidence) && e.inserting.CompareAndSwap(attempt, nil)
}

func (e *rasterEngine) VerifyHeader(c consensus.ChainHeaderReader, h *types.Header, _ bool) error {
    return e.verifyHeader(c, h, nil)
}

func (e *rasterEngine) verifyHeader(c consensus.ChainHeaderReader, h *types.Header, attempt *verifiedImport) error {
    if err := checkHeaderTime(time.Now(), h); err != nil {
        return err
    }
    if h.Time > uint64(time.Now().Unix()) {
        return consensus.ErrFutureBlock
    }
    if c.Config().GetChainID().Cmp(big.NewInt(openingChainID)) != 0 {
        return errOpeningIdentity
    }
    p := c.GetHeader(h.ParentHash, h.Number.Uint64()-1)
    if p == nil {
        return consensus.ErrUnknownAncestor
    }
    b, err := e.evidence(h)
    if err != nil {
        return err
    }
    if e.consumeImport(attempt, p, h, b) {
        return nil
    }
    return e.verifyChain(p, h, b)
}

func (e *rasterEngine) VerifyHeaders(c consensus.ChainHeaderReader, headers []*types.Header, _ []bool) (chan<- struct{}, <-chan error) {
    abort, results := make(chan struct{}), make(chan error, 1)
    var attempt *verifiedImport
    if bc, ok := c.(*core.BlockChain); ok && bc == e.chain && len(headers) == 1 {
        attempt = e.inserting.Load()
    }
    go func() {
        defer close(results)
        var err error
        for i, h := range headers {
            if err == nil && i == 0 {
                err = e.verifyHeader(c, h, attempt)
            } else if err == nil {
                err = checkHeaderTime(time.Now(), h)
                if err == nil && h.Time > uint64(time.Now().Unix()) {
                    err = consensus.ErrFutureBlock
                }
                if err == nil {
                    var b blockEvidence
                    b, err = e.evidence(h)
                    if err == nil {
                        err = e.verifyChain(headers[i-1], h, b)
                    }
                }
            }
            select {
            case results <- err:
            case <-abort:
                return
            }
        }
    }()
    return abort, results
}

func validateTransactions(txs types.Transactions) error {
    for _, tx := range txs {
        if tx == nil || tx.Type() > types.DynamicFeeTxType || !tx.Protected() ||
            tx.ChainId().Cmp(big.NewInt(openingChainID)) != 0 {
            return errors.New("transaction must be signed for RasterChain 45780")
        }
    }
    return nil
}

func (e *rasterEngine) VerifyUncles(_ consensus.ChainReader, b *types.Block) error {
    if b == nil || len(b.Uncles()) != 0 || b.Withdrawals() != nil {
        return errInvalidBlock
    }
    return validateTransactions(b.Transactions())
}

func (e *rasterEngine) CalcDifficulty(_ consensus.ChainHeaderReader, _ uint64, parent *types.Header) *big.Int {
    w, err := e.work(parent)
    if err != nil {
        return nil
    }
    return w.weight
}

func (e *rasterEngine) Prepare(c consensus.ChainHeaderReader, h *types.Header) error {
    if err := checkHeaderTime(time.Now(), h); err != nil {
        return err
    }
    parent := c.GetHeader(h.ParentHash, h.Number.Uint64()-1)
    if parent == nil {
        return consensus.ErrUnknownAncestor
    }
    if !rewardOwner(h.Coinbase) || h.Time <= parent.Time || h.Time > uint64(time.Now().Unix()) {
        return errInvalidBlock
    }
    h.GasLimit, h.UncleHash = runtimeGas, types.EmptyUncleHash
    h.BaseFee = eip1559.CalcBaseFee(c.Config(), parent)
    h.Difficulty = e.CalcDifficulty(c, h.Time, parent)
    if h.Difficulty == nil {
        return errInvalidBlock
    }
    h.Extra = (blockEvidence{}).commit(false)
    return nil
}

func (e *rasterEngine) BeginRasterBlock(parent, h *types.Header, s *state.StateDB) error {
    if parent == nil || h == nil || h.Number == nil || !h.Number.IsUint64() || h.ParentHash != parent.Hash() {
        return errInvalidBlock
    }
    return beginRewards(s, h.Number.Uint64(), rewardPayee)
}

func (e *rasterEngine) CompleteRasterBlock(h *types.Header, s *state.StateDB) error {
    evidence, err := e.evidence(h)
    if err != nil {
        return err
    }
    parent := e.chain.GetHeader(h.ParentHash, h.Number.Uint64()-1)
    if parent == nil {
        return consensus.ErrUnknownAncestor
    }
    w, err := e.work(parent)
    if err != nil {
        return err
    }
    proofs, err := e.contributions(parent, w, evidence)
    if err != nil {
        return err
    }
    return accrueRewards(s, h.Number.Uint64(), h.Coinbase, h.Extra[0] == 1, w.weight, proofs)
}

// The runtime processor uses the error-returning hook above. The Geth
// interface also requires Finalize for externally assembled templates.
func (e *rasterEngine) Finalize(_ consensus.ChainHeaderReader, h *types.Header, s *state.StateDB, _ []*types.Transaction, _ []*types.Header, _ []*types.Withdrawal) {
    if err := e.CompleteRasterBlock(h, s); err != nil {
        panic(err)
    }
}

func (e *rasterEngine) FinalizeAndAssemble(_ consensus.ChainHeaderReader, h *types.Header, s *state.StateDB, txs []*types.Transaction, uncles []*types.Header, receipts []*types.Receipt, withdrawals []*types.Withdrawal) (*types.Block, error) {
    if len(uncles) != 0 || withdrawals != nil || len(txs) != len(receipts) {
        return nil, errInvalidBlock
    }
    if err := validateTransactions(txs); err != nil {
        return nil, err
    }
    if err := e.CompleteRasterBlock(h, s); err != nil {
        return nil, err
    }
    h.Root = s.IntermediateRoot(true)
    return types.NewBlock(h, txs, nil, receipts, trie.NewStackTrie(nil)), s.Error()
}

func (*rasterEngine) APIs(consensus.ChainHeaderReader) []rpc.API { return nil }
func (*rasterEngine) Close() error { return nil }
