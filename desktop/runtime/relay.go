package main

import (
    "bytes"
    "errors"
    "sort"
    "sync"
    "time"

    "github.com/ethereum/go-ethereum/common"
    "github.com/ethereum/go-ethereum/core/types"
    "github.com/ethereum/go-ethereum/event"
)

// Gossip is best effort. A slow peer must never stall accepted chain work.
type announcement struct {
    Tx *types.Transaction
    Weak *types.Block
}

type announcementFeed struct {
    mu sync.Mutex
    senders map[chan<- announcement]struct{}
}
func (f *announcementFeed) Subscribe(ch chan<- announcement) event.Subscription {
    f.mu.Lock()
    if f.senders == nil {
        f.senders = make(map[chan<- announcement]struct{})
    }
    f.senders[ch] = struct{}{}
    f.mu.Unlock()
    return event.NewSubscription(func(quit <-chan struct{}) error {
        <-quit
        f.mu.Lock()
        delete(f.senders, ch)
        f.mu.Unlock()
        return nil
    })
}
func (f *announcementFeed) Send(a announcement) {
    f.mu.Lock()
    defer f.mu.Unlock()
    for ch := range f.senders {
        select {
        case ch <- a:
        default:
        }
    }
}

// Only a standalone weak job can be relayed independently. A later result
// retaining a linked sequence travels in the enclosing block packet.
func (e *rasterEngine) queueWeak(block *types.Block) error {
    if block == nil || block.Size() > maxPacketBytes {
        return errInvalidBlock
    }
    h := block.Header()
    if err := checkHeaderTime(time.Now(), h); err != nil {
        return err
    }
    if h.Time > uint64(time.Now().Unix()) || e.VerifyUncles(e.chain, block) != nil {
        return errInvalidBlock
    }
    id := h.Hash()
    e.weakMu.Lock()
    _, exists := e.waiting[id]
    e.weakMu.Unlock()
    if exists {
        return nil
    }
    tip := e.chain.CurrentBlock()
    height := tip.Number.Uint64()+1
    job := h.Number.Uint64()
    if job > height || height-job >= rewardWindow {
        return errStaleWork
    }
    p := e.chain.GetHeaderByNumber(job-1)
    if p == nil || p.Hash() != h.ParentHash {
        return errStaleWork
    }
    w, err := e.work(p)
    if err != nil {
        return err
    }
    empty := blockEvidence{}
    if err := e.checkFields(p, h, empty, w); err != nil {
        return err
    }
    if _, err := verifyRasterSeal(h, e.jobID(p, h, empty, w), w.target, w.bound, true); err != nil {
        return err
    }
    rebuilt, err := e.buildBlock(p, h, block.Transactions(), empty)
    if err != nil || rebuilt.Hash() != id {
        return errInvalidBlock
    }
    if e.chain.CurrentBlock().Hash() != tip.Hash() {
        return errStaleWork
    }
    e.weakMu.Lock()
    defer e.weakMu.Unlock()
    if e.waiting == nil {
        e.waiting = make(map[common.Hash]*types.Block)
    }
    if _, ok := e.waiting[id]; ok {
        return nil
    }
    size := uint64(block.Size())
    for key, pending := range e.waiting {
        if pending.NumberU64() <= height && height-pending.NumberU64() >= rewardWindow {
            delete(e.waiting, key)
        } else {
            size += uint64(pending.Size())
        }
    }
    if len(e.waiting) >= 2*rewardProofCap || size > 2*maxPacketBytes {
        return errors.New("weak proof queue full")
    }
    e.waiting[id] = block
    e.outgoing.Send(announcement{Weak: block})
    return nil
}

func (e *rasterEngine) selectEvidence(parent *types.Header) (blockEvidence, types.Transactions, error) {
    b := blockEvidence{}
    state, err := e.chain.StateAt(parent.Root)
    if err != nil {
        return b, nil, err
    }
    ledger := rewardLedger{state}
    e.weakMu.Lock()
    candidates := make([]*types.Block, 0, len(e.waiting))
    for _, pending := range e.waiting {
        candidates = append(candidates, pending)
    }
    e.weakMu.Unlock()
    sort.Slice(candidates, func(i, j int) bool {
        a, b := candidates[i], candidates[j]
        if a.NumberU64() != b.NumberU64() {
            return a.NumberU64() < b.NumberU64()
        }
        left, right := a.Hash(), b.Hash()
        return bytes.Compare(left[:], right[:]) < 0
    })
    txs := e.pendingTransactions(parent)
    height := parent.Number.Uint64()+1
    budget := uint64(maxPacketBytes / 2)
    for _, pending := range candidates {
        job := pending.NumberU64()
        if job > height || height-job >= rewardWindow || uint64(pending.Size()) > budget ||
            pending.ParentHash() != e.chain.GetCanonicalHash(job-1) ||
            ledger.get("seen/"+pending.Hash().Hex()) != (common.Hash{}) {
            continue
        }
        if job == height {
            // A standalone job already commits to an empty recovery list.
            if len(b.Late) == 0 {
                b.Weak = append(b.Weak, pending.Header())
                txs = pending.Transactions()
            }
            break
        }
        b.Late = append(b.Late, pending)
        budget -= uint64(pending.Size())
        if len(b.Late) == rewardProofCap {
            break
        }
    }
    return b, txs, state.Error()
}
