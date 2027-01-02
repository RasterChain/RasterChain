package main

import (
    "bytes"
    "errors"
    "fmt"
    "math/big"
    "os"
    "path/filepath"
    "time"

    "github.com/ethereum/go-ethereum/common"
    "github.com/ethereum/go-ethereum/consensus"
    "github.com/ethereum/go-ethereum/core"
    "github.com/ethereum/go-ethereum/core/rawdb"
    "github.com/ethereum/go-ethereum/core/types"
    "github.com/ethereum/go-ethereum/core/vm"
    "github.com/ethereum/go-ethereum/rlp"
    "github.com/ethereum/go-ethereum/trie"
)

// The block body keeps normal EVM encoding. Headers commit to the entire
// ordered proof list, stored by block hash in the same archive.
func evidenceKey(hash common.Hash) []byte {
    return append([]byte("xrc/45780/work/1/"), hash[:]...)
}

func openArchive(base string, opening *openingRecord) (*rasterEngine, error) {
    dir := filepath.Join(base, opening.hash.Hex(), "chaindata")
    if err := os.MkdirAll(dir, 0700); err != nil {
        return nil, err
    }
    db, err := rawdb.NewLevelDBDatabase(dir, 64, 32, "rasterchain/", false)
    if err != nil {
        return nil, err
    }
    e := &rasterEngine{genesis: opening.hash, network: opening.network, terms: opening.terms,
        config: opening.genesis.Config, db: db}
    cache := core.DefaultCacheConfigWithScheme(rawdb.HashScheme)
    cache.TrieDirtyDisabled = true
    cache.SnapshotLimit = 0
    bc, err := core.NewBlockChain(db, cache, opening.genesis, nil, e, vm.Config{}, nil, nil)
    if err != nil {
        return nil, errors.Join(err, db.Close())
    }
    e.chain = bc
    if bc.Genesis().Hash() != e.genesis || bc.Config().GetChainID().Cmp(big.NewInt(openingChainID)) != 0 {
        return nil, errors.Join(errOpeningIdentity, e.shutdown())
    }
    if head := bc.CurrentBlock(); head.Number.Sign() != 0 {
        if err := e.VerifyHeader(bc, head, true); err != nil {
            return nil, errors.Join(err, e.shutdown())
        }
    }
    return e, nil
}

func (e *rasterEngine) shutdown() error {
    e.chain.Stop()
    return e.db.Close()
}

func validateEvidence(b blockEvidence) error {
    if len(b.Weak)+len(b.Late) > rewardProofCap {
        return errInvalidBlock
    }
    for _, h := range b.Weak {
        if h == nil || h.Number == nil || h.Difficulty == nil || h.BaseFee == nil || len(h.Extra) != 32 {
            return errInvalidBlock
        }
    }
    for _, block := range b.Late {
        if block == nil || len(block.Extra()) != 32 || block.Withdrawals() != nil || len(block.Uncles()) != 0 {
            return errInvalidBlock
        }
    }
    return nil
}

func (e *rasterEngine) evidence(h *types.Header) (blockEvidence, error) {
    var data blockEvidence
    if h == nil || len(h.Extra) != 32 || h.Extra[0] > 1 {
        return data, errInvalidBlock
    }
    if bytes.Equal(h.Extra, data.commit(h.Extra[0] == 1)) {
        return data, nil
    }
    raw, err := e.db.Get(evidenceKey(h.Hash()))
    if err != nil {
        return data, fmt.Errorf("%w: %v", errMissingWork, err)
    }
    if len(raw) > maxPacketBytes || rlp.DecodeBytes(raw, &data) != nil || validateEvidence(data) != nil ||
        !bytes.Equal(h.Extra, data.commit(h.Extra[0] == 1)) {
        return blockEvidence{}, errInvalidBlock
    }
    return data, nil
}

func (e *rasterEngine) exportBlock(height uint64) (*blockPacket, error) {
    block := e.chain.GetBlockByNumber(height)
    if block == nil || height == 0 {
        return nil, consensus.ErrUnknownAncestor
    }
    b, err := e.evidence(block.Header())
    if err != nil {
        return nil, err
    }
    if e.chain.GetCanonicalHash(height) != block.Hash() {
        return nil, errStaleWork
    }
    return &blockPacket{block, b.Weak, b.Late}, nil
}

// Admission is serialized with local mining. Evidence is written before the
// chain head can advance. Only canonical blocks are served to other peers.
func (e *rasterEngine) importBlock(packet *blockPacket) error {
    e.importMu.Lock()
    defer e.importMu.Unlock()
    if packet == nil || packet.Block == nil {
        return errInvalidBlock
    }
    block := packet.Block
    h := block.Header()
    if err := checkHeaderTime(time.Now(), h); err != nil {
        return err
    }
    if h.Time > uint64(time.Now().Unix()) {
        return consensus.ErrFutureBlock
    }
    if err := e.VerifyUncles(e.chain, block); err != nil {
        return err
    }
    b := blockEvidence{packet.Weak, packet.Late}
    if err := validateEvidence(b); err != nil {
        return err
    }
    parent := e.chain.GetHeader(h.ParentHash, h.Number.Uint64()-1)
    if parent == nil {
        return consensus.ErrUnknownAncestor
    }
    raw, err := rlp.EncodeToBytes(b)
    if err != nil || len(raw)+int(block.Size())+16 > maxPacketBytes {
        return errInvalidBlock
    }
    if err := e.verifyChain(parent, h, b); err != nil {
        return err
    }
    if err := e.verifyWeakBodies(parent, block, b); err != nil {
        return err
    }
    if e.chain.HasBlockAndState(block.Hash(), block.NumberU64()) {
        return nil
    }
    if len(b.Weak)+len(b.Late) > 0 {
        if err := e.db.Put(evidenceKey(block.Hash()), raw); err != nil {
            return err
        }
    }
    if err := e.insertVerified(block, parent, h, raw); err != nil {
        return err
    }
    if !e.chain.HasBlockAndState(block.Hash(), block.NumberU64()) {
        return errors.New("block was not committed to the archive")
    }
    return nil
}

// Called under importMu only after verifyChain and verifyWeakBodies succeed.
// Snapshot canonical bytes, never caller-owned header pointers. An encoding
// failure simply leaves Core-Geth on its normal full verification path.
func (e *rasterEngine) insertVerified(block *types.Block, parent, h *types.Header, raw []byte) error {
    if headers, err := rlp.EncodeToBytes([2]*types.Header{parent, h}); err == nil {
        e.inserting.Store(&verifiedImport{headers, raw})
        defer e.inserting.Store(nil)
    }
    _, err := e.chain.InsertChain(types.Blocks{block})
    return err
}

// Late proofs must belong to an actual ancestor of this exact parent.
// The reward ledger rejects reuse, even if a different peer relays the job.
func (e *rasterEngine) lateParent(p *types.Header, h *types.Header) (*types.Header, error) {
    if h.Number == nil || !h.Number.IsUint64() || h.Number.Sign() == 0 {
        return nil, errInvalidBlock
    }
    job := h.Number.Uint64()
    if job > p.Number.Uint64() || p.Number.Uint64()-job >= rewardWindow-1 {
        return nil, errInvalidBlock
    }
    for p.Number.Uint64() >= job {
        p = e.chain.GetHeader(p.ParentHash, p.Number.Uint64()-1)
        if p == nil {
            return nil, consensus.ErrUnknownAncestor
        }
    }
    if p.Hash() != h.ParentHash {
        return nil, errInvalidBlock
    }
    return p, nil
}

func (e *rasterEngine) contributions(parent *types.Header, w workTerms, b blockEvidence) ([]rewardProof, error) {
    proofs := make([]rewardProof, 0, len(b.Weak)+len(b.Late))
    appendProof := func(h *types.Header, unit *big.Int) {
        proofs = append(proofs, rewardProof{ID: h.Hash(), Height: h.Number.Uint64(),
            Owner: h.Coinbase, Pooled: h.Extra[0] == 1, Weight: unit})
    }
    for _, h := range b.Weak {
        appendProof(h, w.weight)
    }
    for _, block := range b.Late {
        h := block.Header()
        p, err := e.lateParent(parent, h)
        if err != nil {
            return nil, err
        }
        original, err := e.work(p)
        if err != nil {
            return nil, err
        }
        appendProof(h, original.weight)
    }
    return proofs, nil
}

// Reconstruct EVM and reward roots for every weak template. Work on a copy
// at the actual parent root, so a hypothetical transfer never becomes liquid.
func (e *rasterEngine) buildBlock(parent, h *types.Header, txs types.Transactions, b blockEvidence) (*types.Block, error) {
    view, err := e.chain.StateAt(parent.Root)
    if err != nil {
        return nil, err
    }
    if err := e.BeginRasterBlock(parent, h, view); err != nil {
        return nil, err
    }
    w, err := e.work(parent)
    if err != nil {
        return nil, err
    }
    if err := validateTransactions(txs); err != nil {
        return nil, err
    }
    working := types.CopyHeader(h)
    working.GasUsed = 0
    working.Bloom = types.Bloom{}
    gas := new(core.GasPool).AddGas(runtimeGas)
    receipts := make(types.Receipts, 0, len(txs))
    for i, tx := range txs {
        view.SetTxContext(tx.Hash(), i)
        receipt, err := core.ApplyTransaction(e.chain.Config(), e.chain, &working.Coinbase, gas, view,
            working, tx, &working.GasUsed, vm.Config{})
        if err != nil {
            return nil, err
        }
        receipts = append(receipts, receipt)
    }
    proofs, err := e.contributions(parent, w, b)
    if err != nil {
        return nil, err
    }
    if err := accrueRewards(view, working.Number.Uint64(), working.Coinbase, working.Extra[0] == 1, w.weight, proofs); err != nil {
        return nil, err
    }
    working.Root = view.IntermediateRoot(true)
    if err := view.Error(); err != nil {
        return nil, err
    }
    return types.NewBlock(working, txs, nil, receipts, trie.NewStackTrie(nil)), nil
}

func (e *rasterEngine) verifyWeakBodies(parent *types.Header, block *types.Block, b blockEvidence) error {
    for _, late := range b.Late {
        h := late.Header()
        p, err := e.lateParent(parent, h)
        if err != nil {
            return err
        }
        w, err := e.work(p)
        if err != nil {
            return err
        }
        empty := blockEvidence{}
        if err := e.checkFields(p, h, empty, w); err != nil || h.Time > block.Time() {
            return errInvalidBlock
        }
        if _, err := verifyRasterSeal(h, e.jobID(p, h, empty, w), w.target, w.bound, true); err != nil {
            return err
        }
        actual, err := e.buildBlock(p, h, late.Transactions(), empty)
        if err != nil || actual.Hash() != h.Hash() {
            return errInvalidBlock
        }
    }
    for i, h := range b.Weak {
        prefix := blockEvidence{Weak: b.Weak[:i], Late: b.Late}
        actual, err := e.buildBlock(parent, h, block.Transactions(), prefix)
        if err != nil || actual.Hash() != h.Hash() {
            return errInvalidBlock
        }
    }
    return nil
}
