package main

import (
	"net/netip"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
)

func exchangeTestNode(t *testing.T, ip string) *enode.Node {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return enode.NewV4(&key.PublicKey, netip.MustParseAddr(ip).AsSlice(), 30303, 0)
}

func exchangeTestBook(t *testing.T, dir string, seeds ...*enode.Node) *peerBook {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	b := newPeerBook(&p2p.Server{Config: p2p.Config{PrivateKey: key}}, dir, seeds, "0.0.0.0:30304")
	b.add = func(*enode.Node) {}
	b.drop = func(*enode.Node) {}
	b.peers = func() []*p2p.Peer { return nil }
	return b
}

func exchangeData(t *testing.T, msg peerExchange) []byte {
	t.Helper()
	data, err := rlp.EncodeToBytes(msg)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestExchangeScope(t *testing.T) {
	for _, ip := range []string{"0.0.0.1", "127.0.0.1", "10.0.0.1", "100.100.100.200", "169.254.169.254", "172.16.0.1", "192.168.1.2", "192.0.2.1", "198.18.1.1", "224.0.0.1", "240.0.0.1", "168.63.129.16", "::", "::1", "fd00::1", "fe80::1", "2001:db8::1", "2002:a00:1::", "::ffff:127.0.0.1", "64:ff9b::a00:1"} {
		if exchangePublic(netip.MustParseAddr(ip)) {
			t.Errorf("accepted %s", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		if !exchangePublic(netip.MustParseAddr(ip)) {
			t.Errorf("rejected %s", ip)
		}
	}
}

func TestExchangeDirectOnly(t *testing.T) {
	dir := t.TempDir()
	seed := exchangeTestNode(t, "9.9.9.9")
	b := exchangeTestBook(t, dir, seed)
	peer := exchangeTestNode(t, "127.0.0.1")
	hint := exchangeTestNode(t, "8.8.8.8")
	a := exchangeWire(hint)
	private := exchangeWire(exchangeTestNode(t, "192.168.0.1"))
	bad := a
	bad.Key = [33]byte{}
	msg := peerExchange{30305, []exchangeEndpoint{a, a, bad, private, exchangeWire(seed)}}
	now := time.Now()
	ip := netip.MustParseAddr("1.1.1.1")
	for _, raw := range [][]byte{nil, make([]byte, 4097), exchangeData(t, peerExchange{Peers: make([]exchangeEndpoint, exchangeLimit+1)})} {
		if b.accept(peer, ip, raw, now) == nil {
			t.Fatal("invalid envelope accepted")
		}
	}
	if err := b.accept(peer, ip, exchangeData(t, msg), now); err != nil || len(b.entries) != 2 {
		t.Fatalf("admitted %d entries: %v", len(b.entries), err)
	}
	dst := p2p.NewPeer(seed.ID(), "raster", nil)
	out := b.announce(dst)
	if out.Port != 30304 || len(out.Peers) != 1 || exchangeAddress(b.parse(out.Peers[0])).String() != "1.1.1.1:30305" {
		t.Fatalf("incorrect relay %+v", out)
	}
	var added []*enode.Node
	b.add = func(n *enode.Node) { added = append(added, n) }
	b.rotate(now)
	if len(added) != 1 || added[0].ID() != hint.ID() {
		t.Fatal("duplicate dial or missing hint")
	}
	restart := exchangeTestBook(t, dir, seed)
	if len(restart.entries) != 1 || restart.entries[peer.ID()] == nil || len(restart.announce(dst).Peers) != 0 {
		t.Fatal("restart leaked a hint or advertised a stale entry")
	}
	if err := b.accept(peer, ip, exchangeData(t, peerExchange{}), now.Add(30*time.Second)); err != nil || len(b.announce(dst).Peers) != 0 {
		t.Fatal("withdrawn port still relayed")
	}
}

func TestExchangeDialBudget(t *testing.T) {
	b := exchangeTestBook(t, "")
	now := time.Now()
	for i, source := range []string{"1.1.1.1", "2.2.2.2", "3.3.3.3"} {
		var msg peerExchange
		for j := 0; j < 5; j++ {
			ip := netip.AddrFrom4([4]byte{8, byte(i), byte(j), 1})
			msg.Peers = append(msg.Peers, exchangeWire(exchangeTestNode(t, ip.String())))
		}
		if err := b.accept(exchangeTestNode(t, source), netip.MustParseAddr(source), exchangeData(t, msg), now); err != nil {
			t.Fatal(err)
		}
	}
	if len(b.entries) != 9 {
		t.Fatal("per-source limit failed")
	}
	active, dropped := 0, 0
	b.add = func(*enode.Node) {
		active++
		if active > exchangeSlots {
			t.Fatal("too many dials")
		}
	}
	b.drop = func(*enode.Node) { active--; dropped++ }
	b.rotate(now)
	if active != 6 {
		t.Fatal(active)
	}
	b.rotate(now.Add(91 * time.Second))
	if active != 3 || dropped != 6 {
		t.Fatal(active, dropped)
	}
}

func TestExchangeManualOverride(t *testing.T) {
	dir := t.TempDir()
	n := exchangeTestNode(t, "1.1.1.1")
	b := exchangeTestBook(t, dir)
	b.remember(n, exchangeGroup(exchangeAddress(n).Addr()), true, time.Now())
	b.drop = func(peer *enode.Node) {
		if !b.blockedID(peer.ID()) {
			t.Fatal("disconnect before exclusion")
		}
	}
	if b.removeManual(n.ID()) != nil {
		t.Fatal("remove")
	}
	b = exchangeTestBook(t, dir)
	b.remember(n, exchangeGroup(exchangeAddress(n).Addr()), false, time.Now())
	if !b.blockedID(n.ID()) || len(b.entries) != 0 {
		t.Fatal("removed peer recovered through gossip")
	}
	if b.addManual(n) != nil || b.addManual(n) == nil || b.blockedID(n.ID()) {
		t.Fatal("manual override or deduplication failed")
	}
	if source, addr := b.describe(n.ID()); source != "manual" || addr != n.URLv4() {
		t.Fatal(source, addr)
	}
	if exchangeTestBook(t, dir).blockedID(n.ID()) {
		t.Fatal("manual re-add failed to clear persistent exclusion")
	}
}
