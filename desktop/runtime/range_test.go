package main

import (
	"context"
	"math/big"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
)

func TestRangeContinuity(t *testing.T) {
	anchor := rasterTip{100, common.Hash{1}}
	parent := anchor.Hash
	var batch []blockPacket
	for i := 1; i <= maxBatchBlocks+1; i++ {
		h := &types.Header{Number: new(big.Int).SetUint64(anchor.Height + uint64(i)), ParentHash: parent, Difficulty: big.NewInt(1)}
		b := types.NewBlockWithHeader(h)
		batch = append(batch, blockPacket{Block: b})
		parent = b.Hash()
	}
	check := func(packets []blockPacket, valid bool) {
		raw, err := rlp.EncodeToBytes(packets)
		if err != nil {
			t.Fatal(err)
		}
		out, err := decodeRange(raw, []rasterTip{anchor})
		if valid != (err == nil) || valid && len(out) != len(packets) {
			t.Fatal("range validation", len(packets), err)
		}
	}
	check(batch[:maxBatchBlocks], true)
	check(batch, false)
	check(batch[1:4], false)
	check([]blockPacket{batch[0], batch[2]}, false)
	check(nil, false)
}

// Exercise authenticated discovery entirely on loopback. The test admission
// function is injected before starting the protocol. No public dial is allowed.
func TestLocalPeerExchangeAndRemoval(t *testing.T) {
	o, err := readOpening()
	if err != nil {
		t.Fatal(err)
	}
	type host struct {
		e    *rasterEngine
		srv  *p2p.Server
		addr *enode.Node
		stop func()
	}
	start := func(seeds ...*enode.Node) *host {
		e, err := openArchive(t.TempDir(), o)
		if err != nil {
			t.Fatal(err)
		}
		key, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		srv := &p2p.Server{Config: p2p.Config{PrivateKey: key, Name: "RasterChain", ListenAddr: "127.0.0.1:0", MaxPeers: 16,
			NoDiscovery: true, StaticNodes: seeds, Protocols: []p2p.Protocol{{Name: "raster", Version: 2, Length: rasterV2Messages,
				Run: func(peer *p2p.Peer, rw p2p.MsgReadWriter) error { return e.runPeer(ctx, peer, rw, 2) }}}}}
		e.book = newPeerBook(srv, t.TempDir(), seeds, "")
		e.book.allow = func(ip netip.Addr) bool { return ip.IsLoopback() }
		if err = srv.Start(); err != nil {
			t.Fatal(err)
		}
		ap := netip.MustParseAddrPort(srv.ListenAddr)
		e.book.mu.Lock()
		e.book.port = ap.Port()
		e.book.mu.Unlock()
		go e.book.run(ctx)
		h := &host{e, srv, enode.NewV4(&key.PublicKey, net.ParseIP("127.0.0.1"), int(ap.Port()), 0), func() { cancel(); srv.Stop(); e.shutdown() }}
		t.Cleanup(func() {
			if h.stop != nil {
				h.stop()
			}
		})
		return h
	}
	wait := func(label string, fn func() bool) {
		deadline := time.Now().Add(12 * time.Second)
		for time.Now().Before(deadline) {
			if fn() {
				return
			}
			time.Sleep(40 * time.Millisecond)
		}
		t.Fatal(label)
	}
	seed := start()
	a := start(seed.addr)
	wait("first listener not announced", func() bool {
		seed.e.book.mu.Lock()
		defer seed.e.book.mu.Unlock()
		return seed.e.book.entries[a.addr.ID()] != nil
	})
	b := start(seed.addr)
	wait("second node did not discover first", func() bool { return a.e.synced.Load() == 2 && b.e.synced.Load() == 2 })
	seed.stop()
	seed.stop = nil
	wait("direct link did not survive seed exit", func() bool {
		return a.e.synced.Load() == 1 && b.e.synced.Load() == 1 && a.e.hasSyncedPeer() && b.e.hasSyncedPeer()
	})
	if err := b.e.book.removeManual(a.addr.ID()); err != nil {
		t.Fatal(err)
	}
	wait("peer still connected after removal", func() bool { return a.e.synced.Load() == 0 && b.e.synced.Load() == 0 })
	if !b.e.book.blockedID(a.addr.ID()) {
		t.Fatal("removed peer can redial")
	}
}
