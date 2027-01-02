package main

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"golang.org/x/net/netutil"
)

// Only these receivers are registered. Never expose the engine's methods,
// account manager, signing facilities, peer mutations or miner over RPC.
type archiveRPC struct{ e *rasterEngine }
type networkRPC struct{ e *rasterEngine }

type miningRPC struct {
	e *rasterEngine
	display *miningStatus
}

func (m *miningRPC) MiningStatus() miningStatusSnapshot {
	s := m.display.MiningStatus()
	if s.Phase != "paused" && !m.e.hasSyncedPeer() {
		s.Phase, s.HashesPerSecond = "waiting", nil
		for i := range s.Devices {
			s.Devices[i].HashesPerSecond = nil
			if s.Devices[i].State != "unavailable" {
				s.Devices[i].State = "waiting"
			}
		}
	}
	return s
}

func startRPC(ctx context.Context, e *rasterEngine, address string, display *miningStatus, peerControl *peerControlRPC) (func(), error) {
	if address == "" {
		return func() {}, nil
	}
	addr, err := netip.ParseAddrPort(address)
	if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" || addr.Port() == 0 {
		return nil, errors.New("RPC requires a literal loopback IP and port")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e == nil || e.chain == nil || e.network == 0 || e.chain.Genesis().Hash() != e.genesis ||
		e.chain.Config().GetChainID().Cmp(big.NewInt(openingChainID)) != 0 {
		return nil, errOpeningIdentity
	}
	api := rpc.NewServer()
	api.SetHTTPBodyLimit(2*maxLocalTxBytes + 4096)
	api.SetBatchLimits(8, 8<<20)
	if err := api.RegisterName("eth", &archiveRPC{e}); err != nil {
		return nil, err
	}
	if err := api.RegisterName("net", &networkRPC{e}); err != nil {
		return nil, err
	}
	if display != nil {
		if err := api.RegisterName("xrc", &miningRPC{e, display}); err != nil {
			return nil, err
		}
	}
	if peerControl != nil {
		if err := api.RegisterName("xrc", peerControl); err != nil {
			return nil, err
		}
	}
	listener, err := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(addr))
	if err != nil {
		return nil, err
	}
	server := &http.Server{
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 20 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8192,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.RequestURI != "/" || r.Host != addr.String() ||
				len(r.Header.Values("Origin")) != 0 || ctx.Err() != nil {
				http.Error(w, "local JSON-RPC POST required", http.StatusForbidden)
				return
			}
			api.ServeHTTP(w, r)
		}),
	}
	go server.Serve(netutil.LimitListener(listener, 8))
	stop := sync.OnceFunc(func() {
		// Drain handlers before the caller closes the underlying archive.
		_ = server.Shutdown(context.Background())
		api.Stop()
	})
	detach := context.AfterFunc(ctx, stop)
	return func() { detach(); stop() }, nil
}

func (n *networkRPC) Version() string { return strconv.FormatUint(n.e.network, 10) }

func (n *networkRPC) PeerCount() hexutil.Uint64 {
	var count hexutil.Uint64
	n.e.activePeers.Range(func(_, _ any) bool {
		count++
		return true
	})
	return count
}

// A remote height is a progress estimate. Only locally imported blocks
// determine currentBlock. An idle node can have zero connected peers.
func (a *archiveRPC) Syncing() any {
	height := a.e.chain.CurrentBlock().Number.Uint64()
	var best peerProgress
	a.e.activePeers.Range(func(_, value any) bool {
		p := value.(peerProgress)
		if p.pulling && (!best.pulling || p.target > best.target) {
			best = p
		}
		return true
	})
	if !best.pulling {
		return false
	}
	return map[string]hexutil.Uint64{
		"startingBlock": hexutil.Uint64(best.start),
		"currentBlock": hexutil.Uint64(height),
		"highestBlock": hexutil.Uint64(max(height, best.target)),
	}
}

func (a *archiveRPC) ChainId() *hexutil.Big {
	return (*hexutil.Big)(a.e.chain.Config().GetChainID())
}

func (a *archiveRPC) BlockNumber() hexutil.Uint64 {
	return hexutil.Uint64(a.e.chain.CurrentBlock().Number.Uint64())
}

// The local pool accepts a zero tip. Quote its next-block minimum, with
// no prediction of inclusion or future fee changes.
func (a *archiveRPC) GasPrice() *hexutil.Big {
	return (*hexutil.Big)(a.e.transactionHeader(a.e.chain.CurrentBlock()).BaseFee)
}

func (a *archiveRPC) header(n rpc.BlockNumber) (*types.Header, error) {
	if n == rpc.LatestBlockNumber {
		return a.e.chain.CurrentBlock(), nil
	}
	if n < 0 {
		return nil, errors.New("use latest, earliest or a canonical block height")
	}
	return a.e.chain.GetHeaderByNumber(uint64(n)), nil
}

func (a *archiveRPC) account(n rpc.BlockNumber, read func(*state.StateDB) any) (any, error) {
	h, err := a.header(n)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return nil, errors.New("block unavailable")
	}
	view, err := a.e.chain.StateAt(h.Root)
	if err != nil {
		return nil, err
	}
	result := read(view)
	if a.e.chain.GetCanonicalHash(h.Number.Uint64()) != h.Hash() {
		return nil, errStaleWork
	}
	return result, view.Error()
}

func (a *archiveRPC) GetBalance(addr common.Address, n rpc.BlockNumber) (any, error) {
	return a.account(n, func(s *state.StateDB) any { return (*hexutil.Big)(s.GetBalance(addr).ToBig()) })
}

func (a *archiveRPC) GetTransactionCount(addr common.Address, n rpc.BlockNumber) (any, error) {
	return a.account(n, func(s *state.StateDB) any { return hexutil.Uint64(s.GetNonce(addr)) })
}

func (a *archiveRPC) GetCode(addr common.Address, n rpc.BlockNumber) (any, error) {
	return a.account(n, func(s *state.StateDB) any { return hexutil.Bytes(s.GetCode(addr)) })
}

// Keep the pinned client's hex encodings. Add canonical location and derived
// fields to the existing header, receipt and transaction JSON representations.
func rpcFields(v json.Marshaler) (map[string]any, error) {
	data, err := v.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	err = json.Unmarshal(data, &fields)
	return fields, err
}

func (a *archiveRPC) transaction(b *types.Block, index uint64, receipt *types.Receipt) (map[string]any, error) {
	tx := b.Transactions()[index]
	from, err := types.Sender(types.MakeSigner(a.e.chain.Config(), b.Number(), b.Time()), tx)
	if err != nil {
		return nil, err
	}
	if receipt != nil {
		out, err := rpcFields(receipt)
		if err != nil {
			return nil, err
		}
		delete(out, "root")
		out["from"], out["to"], out["type"] = from, tx.To(), hexutil.Uint64(tx.Type())
		if receipt.ContractAddress == (common.Address{}) {
			out["contractAddress"] = nil
		}
		if receipt.Logs == nil {
			out["logs"] = []*types.Log{}
		}
		return out, nil
	}
	out, err := rpcFields(tx)
	if err != nil {
		return nil, err
	}
	out["from"], out["blockHash"] = from, b.Hash()
	out["blockNumber"], out["transactionIndex"] = hexutil.Uint64(b.NumberU64()), hexutil.Uint64(index)
	if tx.Type() == types.DynamicFeeTxType {
		price := new(big.Int).Add(b.BaseFee(), tx.GasTipCap())
		if price.Cmp(tx.GasFeeCap()) > 0 {
			price = tx.GasFeeCap()
		}
		out["gasPrice"] = (*hexutil.Big)(price)
	}
	return out, nil
}

func (a *archiveRPC) GetBlockByNumber(n rpc.BlockNumber, full bool) (map[string]any, error) {
	h, err := a.header(n)
	if err != nil || h == nil {
		return nil, err
	}
	return a.GetBlockByHash(h.Hash(), full)
}

func (a *archiveRPC) GetBlockByHash(hash common.Hash, full bool) (map[string]any, error) {
	b := a.e.chain.GetBlockByHash(hash)
	if b == nil || a.e.chain.GetCanonicalHash(b.NumberU64()) != hash {
		return nil, nil
	}
	out, err := rpcFields(b.Header())
	if err != nil {
		return nil, err
	}
	txs := make([]any, len(b.Transactions()))
	for i, tx := range b.Transactions() {
		if full {
			txs[i], err = a.transaction(b, uint64(i), nil)
			if err != nil {
				return nil, err
			}
		} else {
			txs[i] = tx.Hash()
		}
	}
	out["transactions"], out["uncles"] = txs, []common.Hash{}
	out["size"] = hexutil.Uint64(b.Size())
	out["totalDifficulty"] = (*hexutil.Big)(a.e.chain.GetTd(hash, b.NumberU64()))
	if a.e.chain.GetCanonicalHash(b.NumberU64()) != hash {
		return nil, errStaleWork
	}
	return out, nil
}

func (a *archiveRPC) lookup(hash common.Hash, wantReceipt bool) (map[string]any, error) {
	where, tx, err := a.e.chain.GetTransactionLookup(hash)
	if err != nil || (where == nil && tx == nil) {
		return nil, err
	}
	if where == nil || tx == nil || tx.Hash() != hash {
		return nil, errInvalidBlock
	}
	b := a.e.chain.GetBlockByHash(where.BlockHash)
	if b == nil || b.NumberU64() != where.BlockIndex || where.Index >= uint64(len(b.Transactions())) ||
		b.Transactions()[where.Index].Hash() != hash {
		return nil, errInvalidBlock
	}
	var receipt *types.Receipt
	if wantReceipt {
		receipts := a.e.chain.GetReceiptsByHash(where.BlockHash)
		if len(receipts) != len(b.Transactions()) {
			return nil, errInvalidBlock
		}
		receipt = receipts[where.Index]
		if receipt == nil || receipt.TxHash != hash || receipt.BlockHash != where.BlockHash ||
			receipt.BlockNumber == nil || receipt.BlockNumber.Cmp(b.Number()) != 0 ||
			uint64(receipt.TransactionIndex) != where.Index || receipt.EffectiveGasPrice == nil {
			return nil, errInvalidBlock
		}
	}
	out, err := a.transaction(b, where.Index, receipt)
	if a.e.chain.GetCanonicalHash(where.BlockIndex) != where.BlockHash {
		return nil, errStaleWork
	}
	return out, err
}

func (a *archiveRPC) GetTransactionByHash(hash common.Hash) (map[string]any, error) {
	return a.lookup(hash, false)
}

func (a *archiveRPC) GetTransactionReceipt(hash common.Hash) (map[string]any, error) {
	return a.lookup(hash, true)
}

func (a *archiveRPC) SendRawTransaction(raw hexutil.Bytes) (common.Hash, error) {
	if len(raw) == 0 || len(raw) > maxLocalTxBytes {
		return common.Hash{}, errors.New("invalid signed transaction size")
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return common.Hash{}, err
	}
	if err := a.e.queueTransaction(tx); err != nil {
		return common.Hash{}, err
	}
	return tx.Hash(), nil
}
