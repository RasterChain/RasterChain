package main

import (
    "context"
    "errors"
    "log"
    "math/big"
    "time"

    "github.com/ethereum/go-ethereum/common"
    "github.com/ethereum/go-ethereum/common/hexutil"
    "github.com/ethereum/go-ethereum/consensus"
    "github.com/ethereum/go-ethereum/core/types"
)

var errNoSyncedPeer = errors.New("mining requires a synchronized RasterChain peer")

// Keep the original peer and launch checks on every retry. A peer transition
// must not restart the process or reset any GPU safety state.
func (e *rasterEngine) waitForMiningPeer(ctx context.Context) error {
    tick := time.NewTicker(500 * time.Millisecond)
    defer tick.Stop()
    var next time.Time
    for time.Now().Unix() < openingUnix || !e.hasSyncedPeer() {
        if time.Now().After(next) {
            height := e.chain.CurrentBlock().Number.Uint64()
            net := networkRPC{e}
            view := archiveRPC{e}
            if count := net.PeerCount(); count == 0 {
                log.Printf("Miner waiting for a RasterChain peer · local block %d · check peer address and connection", height)
            } else if sync, ok := view.Syncing().(map[string]hexutil.Uint64); ok {
                log.Printf("Miner waiting for sync · local block %d · peer target %d · peers %d", height, uint64(sync["highestBlock"]), uint64(count))
            } else {
                log.Printf("Miner waiting for a matching chain head · local block %d · peers %d", height, uint64(count))
            }
            next = time.Now().Add(15 * time.Second)
        }
        select {
        case <-ctx.Done():
            return ctx.Err()
        case <-tick.C:
        }
    }
    return ctx.Err()
}

func (e *rasterEngine) SealHash(h *types.Header) common.Hash {
    if h == nil || h.Number == nil || h.Number.Sign() <= 0 || !h.Number.IsUint64() {
        return common.Hash{}
    }
    parent := e.chain.GetHeader(h.ParentHash, h.Number.Uint64()-1)
    w, err := e.work(parent)
    if err != nil {
        return common.Hash{}
    }
    b, err := e.evidence(h)
    if err != nil {
        return common.Hash{}
    }
    return e.jobID(parent, h, b, w)
}

func (e *rasterEngine) miningReady(p *types.Header) error {
    if p == nil || e.chain.CurrentBlock().Hash() != p.Hash() {
        return errStaleWork
    }
    if !e.hasSyncedPeer() {
        return errNoSyncedPeer
    }
    return checkOpeningTime(time.Now(), p.Time)
}

// The node owns job construction. GPU workers can only propose a nonce and
// mix for the assembled job. The light path independently re-evaluates it.
func (e *rasterEngine) search(ctx context.Context, p *types.Header, work *types.Block, b blockEvidence, allowWeak bool) (*types.Block, bool, error) {
    if e.miner == nil {
        return nil, false, errors.New("GPU mining requires explicit device selection")
    }
    if err := e.miningReady(p); err != nil {
        return nil, false, err
    }
    h := work.Header()
    w, err := e.work(p)
    if err != nil {
        return nil, false, err
    }
    if err := e.checkFields(p, h, b, w); err != nil {
        return nil, false, err
    }
    bound := w.target
    if allowWeak && len(b.Weak)+len(b.Late) < rewardProofCap {
        bound = w.bound
    }
    id := e.jobID(p, h, b, w)
    active, cancel := context.WithCancel(ctx)
    defer cancel()
    go func() {
        timer := time.NewTicker(100 * time.Millisecond)
        defer timer.Stop()
        for {
            select {
            case <-active.Done():
                return
            case <-timer.C:
                if e.miningReady(p) != nil {
                    cancel()
                    return
                }
            }
        }
    }()
    nonce, mix, err := e.miner.Search(active, h.Number.Uint64(), id, bound, w.target)
    if current := e.miningReady(p); current != nil {
        return nil, false, current
    }
    if err != nil {
        return nil, false, err
    }
    if err := active.Err(); err != nil {
        return nil, false, err
    }
    checked, value, err := rasterEvaluate(h.Number.Uint64(), id, nonce)
    result := new(big.Int).SetBytes(value[:])
    if err != nil || checked != mix || result.Cmp(bound) >= 0 {
        return nil, false, errors.New("GPU result failed independent RasterPoW verification")
    }
    h.Nonce, h.MixDigest = types.EncodeNonce(nonce), mix
    return work.WithSeal(h), result.Cmp(w.target) >= 0, nil
}

// Geth's sealing API returns strong blocks only. The integrated miner below
// additionally retains intermediate weak results for its next template.
func (e *rasterEngine) Seal(c consensus.ChainHeaderReader, block *types.Block, results chan<- *types.Block, stop <-chan struct{}) error {
    if e.miner == nil || block == nil || block.NumberU64() == 0 || results == nil {
        return errInvalidBlock
    }
    p := c.GetHeader(block.ParentHash(), block.NumberU64()-1)
    if err := e.miningReady(p); err != nil {
        return err
    }
    b, err := e.evidence(block.Header())
    if err != nil {
        return err
    }
    ctx, cancel := context.WithCancel(context.Background())
    go func() {
        select {
        case <-stop:
            cancel()
        case <-ctx.Done():
        }
    }()
    go func() {
        defer cancel()
        sealed, _, err := e.search(ctx, p, block, b, false)
        if err != nil {
            return
        }
        select {
        case results <- sealed:
        case <-ctx.Done():
        }
    }()
    return nil
}

func (e *rasterEngine) mineHeight(ctx context.Context, payee common.Address, pooled bool) error {
    p := e.chain.CurrentBlock()
    if err := e.miningReady(p); err != nil {
        return err
    }
    if time.Now().Unix() <= int64(p.Time) {
        delay := time.Until(time.Unix(int64(p.Time)+1, 0))
        select {
        case <-ctx.Done():
            return ctx.Err()
        case <-time.After(delay):
        }
    }
    b, txs, err := e.selectEvidence(p)
    if err != nil {
        return err
    }
    for {
        if err := ctx.Err(); err != nil {
            return err
        }
        if err := e.miningReady(p); err != nil {
            return err
        }
        h := e.transactionHeader(p)
        h.Time, h.Coinbase = uint64(time.Now().Unix()), payee
        if err := e.Prepare(e.chain, h); err != nil {
            return err
        }
        h.Difficulty.Mul(h.Difficulty, big.NewInt(int64(1+len(b.Weak))))
        h.Extra = b.commit(pooled)
        work, err := e.buildBlock(p, h, txs, b)
        if err != nil {
            return err
        }
        sealed, weak, err := e.search(ctx, p, work, b, true)
        if err != nil {
            return err
        }
        if !weak {
            packet := &blockPacket{sealed, b.Weak, b.Late}
            if err := e.importBlock(packet); err != nil {
                return err
            }
            log.Printf("Imported block %d %s with %d timely and %d late proofs", sealed.NumberU64(), sealed.Hash(), len(b.Weak), len(b.Late))
            return nil
        }
        if len(b.Weak) == 0 && len(b.Late) == 0 {
            if err := e.queueWeak(sealed); err != nil && !errors.Is(err, errStaleWork) {
                log.Printf("Weak proof relay: %v", err)
            }
        }
        b.Weak = append(b.Weak, sealed.Header())
    }
}

func (e *rasterEngine) mine(ctx context.Context, payee common.Address, pooled, reportMining bool) error {
    if !rewardOwner(payee) || e.miner == nil {
        return errors.New("mining requires a payout address and selected GPUs")
    }
    if err := e.miner.Prepare(ctx, e.chain.CurrentBlock().Number.Uint64()+1); err != nil {
        return err
    }
    log.Print("GPU worker ready")
    if reportMining {
        reporting, stop := context.WithCancel(ctx)
        defer stop()
        e.miner.attempts = startAttemptReports(reporting, pooled)
    }
    for ctx.Err() == nil {
        err := e.mineHeight(ctx, payee, pooled)
        if errors.Is(err, errNoSyncedPeer) {
            if err := e.waitForMiningPeer(ctx); err != nil {
                return err
            }
            continue
        }
        if err != nil && !errors.Is(err, errStaleWork) {
            return err
        }
    }
    return ctx.Err()
}
