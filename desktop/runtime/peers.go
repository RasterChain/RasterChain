// Private review candidate. Only the RasterChain protocol is negotiated.
// Discovery, DNS dial targets, NAT mapping and upstream ETH sync stay off.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
)

const (
	rasterStatus = iota
	rasterPull
	rasterBlock
	rasterChanged
	rasterSignedTx
	rasterWeak
	rasterMessages
)

var errRasterPeer = errors.New("invalid RasterChain peer or archive message")

type rasterTip struct {
	Height uint64
	Hash   common.Hash
}

type rasterHello struct {
	Chain, Network uint64
	Genesis        common.Hash
	Head           rasterTip
}

type rasterMatch struct {
	tip rasterTip
	at  time.Time
}

type peerProgress struct {
	start, target uint64
	pulling bool
}

func (e *rasterEngine) peerStatus() rasterHello {
	head := e.chain.CurrentBlock()
	return rasterHello{45780, e.network, e.genesis, rasterTip{head.Number.Uint64(), head.Hash()}}
}

// Only a recently advertised exact match earns a short one-block grace
// period. Repeating an old head cannot keep a disconnected miner working.
func (e *rasterEngine) matchesHead(m rasterMatch) bool {
	head := e.chain.CurrentBlock()
	n := head.Number.Uint64()
	return time.Since(m.at) <= 8*time.Second &&
		((m.tip.Height == n && m.tip.Hash == head.Hash()) ||
			(n > 0 && m.tip.Height == n-1 && m.tip.Hash == head.ParentHash))
}

func (e *rasterEngine) hasSyncedPeer() bool {
	if e.synced.Load() <= 0 {
		return false
	}
	found := false
	e.peerHeads.Range(func(_, value any) bool {
		found = e.matchesHead(value.(rasterMatch))
		return !found
	})
	return found
}

// Offer progressively older canonical parents down to genesis. Once a
// branch is selected, request only the child of the last verified block,
// even if that branch has not overtaken our own cumulative work yet.
func (e *rasterEngine) parents(remote rasterTip) []rasterTip {
	n := e.chain.CurrentBlock().Number.Uint64()
	if n >= remote.Height {
		n = remote.Height - 1
	}
	var out []rasterTip
	for step := uint64(1); ; step *= 2 {
		out = append(out, rasterTip{n, e.chain.GetCanonicalHash(n)})
		if n == 0 {
			return out
		}
		if n <= step {
			n = 0
		} else {
			n -= step
		}
	}
}

func (e *rasterEngine) serveChild(rw p2p.MsgReadWriter, raw []byte) error {
	var parents []rasterTip
	if rlp.DecodeBytes(raw, &parents) != nil || len(parents) == 0 || len(parents) > 65 {
		return errRasterPeer
	}
	for _, p := range parents {
		if p.Height >= e.chain.CurrentBlock().Number.Uint64() || p.Hash == (common.Hash{}) ||
			e.chain.GetCanonicalHash(p.Height) != p.Hash {
			continue
		}
		packet, err := e.exportBlock(p.Height + 1)
		if err != nil {
			return err
		}
		if packet == nil || packet.Block == nil || packet.Block.ParentHash() != p.Hash ||
			packet.Block.Hash() != e.chain.GetCanonicalHash(p.Height+1) {
			break
		}
		data, err := rlp.EncodeToBytes(packet)
		if err != nil || len(data) > maxPacketBytes {
			return errRasterPeer
		}
		return rw.WriteMsg(p2p.Msg{Code: rasterBlock, Size: uint32(len(data)), Payload: bytes.NewReader(data)})
	}
	return p2p.Send(rw, rasterChanged, e.peerStatus())
}

type rasterFrame struct {
	code uint64
	data []byte
}

func rasterFrameLimit(code uint64) uint32 {
	switch code {
	case rasterSignedTx:
		return 128 << 10
	case rasterBlock, rasterWeak:
		return maxPacketBytes
	case rasterStatus, rasterChanged, rasterPull:
		return 4096
	}
	return 0
}

// Signed transactions use their ordinary binary envelope, including the
// type byte where applicable. Standalone weak blocks use canonical RLP.
func relayAnnouncement(rw p2p.MsgReadWriter, a announcement) error {
	var f rasterFrame
	var err error
	switch {
	case a.Tx != nil && a.Weak == nil:
		f.code = rasterSignedTx
		f.data, err = a.Tx.MarshalBinary()
	case a.Weak != nil && a.Tx == nil:
		f.code = rasterWeak
		f.data, err = rlp.EncodeToBytes(a.Weak)
	default:
		return nil
	}
	if err != nil || len(f.data) == 0 || len(f.data) > int(rasterFrameLimit(f.code)) {
		return nil
	}
	return rw.WriteMsg(p2p.Msg{Code: f.code, Size: uint32(len(f.data)), Payload: bytes.NewReader(f.data)})
}

func readRasterFrames(ctx context.Context, rw p2p.MsgReadWriter, frames chan<- rasterFrame) {
	defer close(frames)
	for first := true; ; first = false {
		msg, err := rw.ReadMsg()
		if err != nil || (first && msg.Code != rasterStatus) || msg.Size == 0 || msg.Size > rasterFrameLimit(msg.Code) {
			return
		}
		f := rasterFrame{msg.Code, make([]byte, msg.Size)}
		if _, err := io.ReadFull(msg.Payload, f.data); err != nil {
			return
		}
		select {
		case frames <- f:
		case <-ctx.Done():
			return
		}
	}
}

func (e *rasterEngine) runPeer(ctx context.Context, peer *p2p.Peer, rw p2p.MsgReadWriter) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	frames := make(chan rasterFrame)
	go readRasterFrames(ctx, rw, frames)
	if err := p2p.Send(rw, rasterStatus, e.peerStatus()); err != nil {
		return err
	}
	// Coalesce events without holding up synchronous chain import or
	// blocking chain notifications on network writes.
	heads := make(chan core.ChainHeadEvent)
	sub := e.chain.SubscribeChainHeadEvent(heads)
	defer sub.Unsubscribe()
	changed := make(chan struct{}, 1)
	// InsertChain sends the head synchronously. Keep draining until the
	// subscription ends, even if shutdown cancels this peer mid-import.
	go func() {
		for {
			select {
			case <-sub.Err():
				cancel()
				return
			case <-heads:
				select {
				case changed <- struct{}{}:
				default:
				}
			}
		}
	}()
	counted := false
	defer func() {
		if counted {
			e.peerHeads.Delete(peer)
			e.synced.Add(-1)
		}
	}()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	var remote, match rasterMatch
	var progress peerProgress
	defer e.activePeers.Delete(peer)
	var pending []rasterTip
	var sent time.Time
	var outgoing chan announcement
	last := time.Now()
	for {
		var child rasterTip
		select {
		case <-ctx.Done():
			return ctx.Err()
		case a, ok := <-outgoing:
			if !ok {
				return errRasterPeer
			}
			if err := relayAnnouncement(rw, a); err != nil {
				return err
			}
		case <-tick.C:
			if time.Since(last) > 15*time.Second || (len(pending) > 0 && time.Since(sent) > 30*time.Second) {
				return errRasterPeer
			}
			if err := p2p.Send(rw, rasterStatus, e.peerStatus()); err != nil {
				return err
			}
		case <-changed:
			if err := p2p.Send(rw, rasterStatus, e.peerStatus()); err != nil {
				return err
			}
		case f, ok := <-frames:
			if !ok || (remote.at.IsZero() && f.code != rasterStatus) {
				return errRasterPeer
			}
			switch f.code {
			case rasterStatus, rasterChanged:
				var h rasterHello
				if rlp.DecodeBytes(f.data, &h) != nil || h.Chain != 45780 || h.Network != e.network ||
					h.Genesis != e.genesis || h.Head.Hash == (common.Hash{}) ||
					(h.Head.Height == 0) != (h.Head.Hash == e.genesis) {
					return errRasterPeer
				}
				if f.code == rasterChanged {
					if len(pending) == 0 {
						return errRasterPeer
					}
					pending = nil
				}
				if outgoing == nil {
					// The dispatcher skips full queues. Socket writes run only
					// in this peer's loop, never in the announcing goroutine.
					outgoing = make(chan announcement, 4)
					relay := e.outgoing.Subscribe(outgoing)
					defer relay.Unsubscribe()
				}
				last = time.Now()
				remote = rasterMatch{h.Head, last}
			case rasterSignedTx:
				var tx types.Transaction
				if tx.UnmarshalBinary(f.data) == nil {
					_ = e.queueTransaction(&tx)
				}
			case rasterWeak:
				var weak types.Block
				if rlp.DecodeBytes(f.data, &weak) == nil {
					_ = e.queueWeak(&weak)
				}
			case rasterPull:
				if err := e.serveChild(rw, f.data); err != nil {
					return err
				}
			case rasterBlock:
				var packet blockPacket
				if len(pending) == 0 || rlp.DecodeBytes(f.data, &packet) != nil || packet.Block == nil ||
					!packet.Block.Number().IsUint64() || packet.Block.NumberU64() == 0 {
					return errRasterPeer
				}
				child = rasterTip{packet.Block.NumberU64(), packet.Block.Hash()}
				for _, p := range pending {
					if child.Height-1 == p.Height && packet.Block.ParentHash() == p.Hash {
						pending = nil
						break
					}
				}
				if len(pending) != 0 {
					return errRasterPeer
				}
				// During catch-up overlap one network round trip with local
				// verification. The response cannot be consumed before this
				// import succeeds. A bad parent still closes the peer.
				if child.Height < remote.tip.Height && child.Height > e.chain.CurrentBlock().Number.Uint64() {
					pending = []rasterTip{child}
					if err := p2p.Send(rw, rasterPull, pending); err != nil {
						return err
					}
					sent = time.Now()
				}
				if e.chain.GetBlock(child.Hash, child.Height) == nil {
					if err := e.importBlock(&packet); err != nil {
						return err
					}
				}
			}
		}
		if remote.at.IsZero() {
			continue
		}
		if remote.tip == e.peerStatus().Head {
			match = remote
		}
		ready := match.tip == remote.tip && e.matchesHead(match)
		if ready {
			e.peerHeads.Store(peer, match)
			if !counted {
				e.synced.Add(1)
			}
		} else if counted {
			e.peerHeads.Delete(peer)
			e.synced.Add(-1)
		}
		counted = ready
		if len(pending) == 0 && remote.tip.Height != 0 && e.chain.GetBlock(remote.tip.Hash, remote.tip.Height) == nil {
			if child.Height != 0 && child.Height < remote.tip.Height {
				pending = []rasterTip{child}
			} else {
				pending = e.parents(remote.tip)
			}
			sent = time.Now()
			if err := p2p.Send(rw, rasterPull, pending); err != nil {
				return err
			}
		}
		if len(pending) == 0 {
			progress = peerProgress{}
		} else {
			if !progress.pulling {
				progress.start = e.chain.CurrentBlock().Number.Uint64()
			}
			progress.pulling = true
			progress.target = remote.tip.Height
		}
		e.activePeers.Store(peer, progress)
	}
}

// A dedicated devp2p identity only. Never replace an existing or damaged key.
func rasterIdentity(dir string) (*ecdsa.PrivateKey, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "raster-nodekey")
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return nil, errRasterPeer
		}
		return crypto.LoadECDSA(path)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".raster-nodekey-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := crypto.SaveECDSA(tmp.Name(), key); err != nil {
		return nil, err
	}
	return key, os.Link(tmp.Name(), path)
}

func startPeers(ctx context.Context, e *rasterEngine, dataDir, listen string, peers []string) (*p2p.Server, error) {
	if ctx == nil || ctx.Err() != nil || e == nil || e.chain == nil || e.network == 0 || dataDir == "" ||
		e.genesis == (common.Hash{}) || e.chain.Genesis().Hash() != e.genesis || len(peers) > 8 {
		return nil, errRasterPeer
	}
	id := e.chain.Config().GetChainID()
	if id == nil || !id.IsUint64() || id.Uint64() != 45780 {
		return nil, errRasterPeer
	}
	if listen != "" {
		if _, err := netip.ParseAddrPort(listen); err != nil {
			return nil, errRasterPeer
		}
	}
	key, err := rasterIdentity(dataDir)
	if err != nil {
		return nil, err
	}
	seen := map[enode.ID]bool{enode.PubkeyToIDV4(&key.PublicKey): true}
	var nodes []*enode.Node
	for _, raw := range peers {
		pub, addr, ok := strings.Cut(strings.TrimPrefix(raw, "enode://"), "@")
		if !ok || !strings.HasPrefix(raw, "enode://") || len(pub) != 128 {
			return nil, errRasterPeer
		}
		endpoint, err := netip.ParseAddrPort(strings.TrimSuffix(addr, "?discport=0"))
		if err != nil || endpoint.Port() == 0 || endpoint.Addr().Zone() != "" ||
			endpoint.Addr().IsUnspecified() || endpoint.Addr().IsMulticast() {
			return nil, errRasterPeer
		}
		rawKey, err := hex.DecodeString(pub)
		if err != nil {
			return nil, errRasterPeer
		}
		public, err := crypto.UnmarshalPubkey(append([]byte{4}, rawKey...))
		if err != nil {
			return nil, errRasterPeer
		}
		node := enode.NewV4(public, endpoint.Addr().AsSlice(), int(endpoint.Port()), 0)
		if seen[node.ID()] {
			return nil, errRasterPeer
		}
		seen[node.ID()] = true
		nodes = append(nodes, node)
	}
	srv := &p2p.Server{Config: p2p.Config{
		Name: "RasterChain", PrivateKey: key, ListenAddr: listen, MaxPeers: 16, DialRatio: 2,
		NoDiscovery: true, NoDial: len(nodes) == 0, StaticNodes: nodes,
		Protocols: []p2p.Protocol{{Name: "raster", Version: 1, Length: rasterMessages,
			Run: func(peer *p2p.Peer, rw p2p.MsgReadWriter) error { return e.runPeer(ctx, peer, rw) }}},
	}}
	if err := srv.Start(); err != nil {
		return nil, err
	}
	// The owner calls Stop synchronously before shutting down the database.
	return srv, nil
}
