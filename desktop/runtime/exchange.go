// RasterChain v2 peer exchange. The caller must verify the RasterChain
// status (including network and genesis) before using this protocol.
package main

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
)

const (
	exchangeLimit = 12
	exchangeSlots = 6
	exchangeTTL   = 7 * 24 * time.Hour
)

type exchangeEndpoint struct {
	Key  [33]byte
	IP   []byte
	Port uint16
}

type peerExchange struct {
	Port  uint16
	Peers []exchangeEndpoint
}

// IsGlobalUnicast also accepts special-use ranges. Restrict IPv6 to native
// global space, excluding transition, documentation and protocol prefixes.
var exchangeExcluded = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}

func exchangePublic(ip netip.Addr) bool {
	if ip.Zone() != "" || ip.Is4In6() || !ip.IsGlobalUnicast() || ip.IsPrivate() ||
		(ip.Is6() && ip.As16()[0]&0xe0 != 0x20) {
		return false
	}
	for _, p := range exchangeExcluded {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

func exchangeGroup(ip netip.Addr) netip.Prefix {
	bits := 48
	if ip.Is4() {
		bits = 24
	}
	return netip.PrefixFrom(ip, bits).Masked()
}

type exchangeRecord struct {
	Endpoint exchangeEndpoint
	Seen     uint64
}

type exchangeCache struct {
	Records []exchangeRecord
	Blocked []enode.ID
}

type exchangeCandidate struct {
	node                *enode.Node
	source              netip.Prefix
	seen, dialed, retry time.Time
	direct              bool
}

type peerBook struct {
	mu              sync.Mutex
	ops             sync.Mutex
	port            uint16
	cache           string
	allow           func(netip.Addr) bool
	add, drop       func(*enode.Node)
	peers           func() []*p2p.Peer
	pins            map[enode.ID]*enode.Node
	manual, blocked map[enode.ID]bool
	reserved        map[enode.ID]bool
	seeds           map[netip.AddrPort]bool
	connected       map[enode.ID]time.Time
	entries         map[enode.ID]*exchangeCandidate
	dirty           bool
}

func newPeerBook(server *p2p.Server, dir string, seeds []*enode.Node, listen string) *peerBook {
	b := &peerBook{
		add: server.AddPeer, drop: server.RemovePeer, allow: exchangePublic,
		peers: server.Peers, pins: make(map[enode.ID]*enode.Node),
		manual: make(map[enode.ID]bool), blocked: make(map[enode.ID]bool),
		reserved: map[enode.ID]bool{enode.PubkeyToIDV4(&server.PrivateKey.PublicKey): true},
		seeds:    make(map[netip.AddrPort]bool), connected: make(map[enode.ID]time.Time),
		entries: make(map[enode.ID]*exchangeCandidate),
	}
	if ap, err := netip.ParseAddrPort(listen); err == nil && ap.Port() >= 1024 &&
		(ap.Addr().IsUnspecified() || b.allow(ap.Addr())) {
		b.port = ap.Port()
	}
	for _, node := range seeds {
		b.pins[node.ID()] = node
		b.reserved[node.ID()] = true
		b.seeds[exchangeAddress(node)] = true
	}
	if dir != "" {
		b.cache = filepath.Join(dir, "raster-peers-v2.rlp")
		b.load()
	}
	return b
}

func (b *peerBook) blockedID(id enode.ID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.blocked[id]
}

func (b *peerBook) describe(id enode.ID) (string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n := b.pins[id]; n != nil {
		if b.manual[id] {
			return "manual", n.URLv4()
		}
		return "configured", n.URLv4()
	}
	if c := b.entries[id]; c != nil && (c.direct || !c.dialed.IsZero()) {
		return "exchange", c.node.URLv4()
	}
	return "incoming", ""
}

// Serialize explicit edits with the dial worker, never with protocol exit.
func (b *peerBook) addManual(n *enode.Node) error {
	b.ops.Lock()
	defer b.ops.Unlock()
	b.mu.Lock()
	id, addr := n.ID(), exchangeAddress(n)
	if b.reserved[id] || b.seeds[addr] || len(b.pins) >= 8 {
		b.mu.Unlock()
		return errRasterPeer
	}
	old := b.entries[id]
	delete(b.entries, id)
	delete(b.blocked, id)
	b.pins[id], b.manual[id], b.seeds[addr], b.reserved[id] = n, true, true, true
	b.dirty = true
	b.mu.Unlock()
	if old != nil && !old.dialed.IsZero() && exchangeAddress(old.node) != addr {
		b.drop(old.node)
	}
	b.add(n)
	b.flush()
	return nil
}

func (b *peerBook) removeManual(id enode.ID) error {
	b.ops.Lock()
	defer b.ops.Unlock()
	b.mu.Lock()
	n := b.pins[id]
	if c := b.entries[id]; c != nil {
		n = c.node
	}
	if n == nil {
		b.mu.Unlock()
		for _, p := range b.peers() {
			if p.ID() == id {
				n = p.Node()
				break
			}
		}
		if n == nil {
			return errRasterPeer
		}
		b.mu.Lock()
	}
	if len(b.blocked) >= 32 {
		b.mu.Unlock()
		return errRasterPeer
	}
	delete(b.pins, id)
	delete(b.seeds, exchangeAddress(n))
	delete(b.reserved, id)
	delete(b.manual, id)
	delete(b.entries, id)
	b.blocked[id], b.dirty = true, true
	b.mu.Unlock()
	b.flush()
	b.drop(n)
	return nil
}

func exchangeAddress(n *enode.Node) netip.AddrPort {
	ip, _ := netip.AddrFromSlice(n.IP())
	return netip.AddrPortFrom(ip.Unmap(), uint16(n.TCP()))
}

func exchangeWire(n *enode.Node) exchangeEndpoint {
	ap := exchangeAddress(n)
	var e exchangeEndpoint
	copy(e.Key[:], crypto.CompressPubkey(n.Pubkey()))
	e.IP, e.Port = ap.Addr().AsSlice(), ap.Port()
	return e
}

func (b *peerBook) announce(peer *p2p.Peer) peerExchange {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := peer.ID()
	if _, ok := b.connected[id]; !ok {
		b.connected[id] = time.Time{}
	}
	out := peerExchange{Port: b.port}
	for other, c := range b.entries {
		if observed, live := b.connected[other]; live && other != id && c.direct && observed.Equal(c.seen) {
			out.Peers = append(out.Peers, exchangeWire(c.node))
			if len(out.Peers) == exchangeLimit {
				break
			}
		}
	}
	return out
}

func (b *peerBook) remove(peer *p2p.Peer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.connected, peer.ID())
	if c := b.entries[peer.ID()]; c != nil && c.direct && !c.dialed.IsZero() {
		c.dialed = time.Now()
	}
}

func (b *peerBook) receive(peer *p2p.Peer, data []byte) error {
	addr, ok := peer.RemoteAddr().(*net.TCPAddr)
	if !ok || addr.Zone != "" || peer.Node().Pubkey() == nil {
		return errRasterPeer
	}
	return b.accept(peer.Node(), addr.AddrPort().Addr().Unmap(), data, time.Now())
}

func (b *peerBook) accept(peer *enode.Node, ip netip.Addr, data []byte, now time.Time) error {
	var msg peerExchange
	if len(data) > 4096 || rlp.DecodeBytes(data, &msg) != nil || len(msg.Peers) > exchangeLimit {
		return errRasterPeer
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	id := peer.ID()
	if b.blocked[id] {
		return errRasterPeer
	}
	if last := b.connected[id]; !last.IsZero() && now.Sub(last) < 15*time.Second {
		return nil
	}
	b.connected[id] = now
	group := exchangeGroup(ip)
	if msg.Port >= 1024 && b.allow(ip) {
		b.remember(enode.NewV4(peer.Pubkey(), ip.AsSlice(), int(msg.Port), 0), group, true, now)
	}
	if c := b.entries[id]; c != nil && !c.seen.Equal(now) {
		// Do not forward or save an earlier endpoint after a withdrawal.
		c.direct = false
		c.seen = time.Time{}
		b.dirty = true
	}
	if !b.allow(ip) && !b.reserved[id] {
		return nil
	}
	for _, hint := range msg.Peers {
		if n := b.parse(hint); n != nil && n.ID() != id {
			b.remember(n, group, false, now)
		}
	}
	return nil
}

func (b *peerBook) parse(e exchangeEndpoint) *enode.Node {
	ip, ok := netip.AddrFromSlice(e.IP)
	if !ok || !b.allow(ip) || e.Port < 1024 {
		return nil
	}
	key, err := crypto.DecompressPubkey(e.Key[:])
	if err != nil {
		return nil
	}
	return enode.NewV4(key, ip.AsSlice(), int(e.Port), 0)
}

func (b *peerBook) remember(n *enode.Node, source netip.Prefix, direct bool, now time.Time) {
	id, addr := n.ID(), exchangeAddress(n)
	if b.reserved[id] || b.blocked[id] || b.seeds[addr] {
		return
	}
	old := b.entries[id]
	if old != nil && !direct {
		return // hints cannot replace or extend existing records
	}
	same, from, hints := 0, 0, 0
	group := exchangeGroup(addr.Addr())
	for other, c := range b.entries {
		if other == id {
			continue
		}
		target := exchangeAddress(c.node)
		if target == addr {
			return
		}
		if exchangeGroup(target.Addr()) == group {
			same++
		}
		if !c.direct {
			hints++
			if c.source == source {
				from++
			}
		}
	}
	if same >= 2 || (!direct && (from >= 3 || hints >= 12)) || (old == nil && len(b.entries) >= 32) {
		return
	}
	c := &exchangeCandidate{node: n, source: source, seen: now, direct: direct}
	if old != nil {
		c.dialed = old.dialed
	}
	b.entries[id] = c
	if direct && (old == nil || !old.direct || exchangeAddress(old.node) != addr || old.seen.Hour() != now.Hour()) {
		b.dirty = true
	}
}

// RemovePeer can
// wait for protocol exit, so never invoke it with the book locked.
func (b *peerBook) run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		b.rotate(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (b *peerBook) rotate(now time.Time) {
	b.ops.Lock()
	defer b.ops.Unlock()
	b.mu.Lock()
	var add, drop []*enode.Node
	slots := exchangeSlots
	for id, c := range b.entries {
		_, live := b.connected[id]
		expired := now.Sub(c.seen) >= exchangeTTL || (!c.direct && now.Sub(c.seen) >= 3*time.Minute)
		if !live && (expired || (!c.dialed.IsZero() && now.Sub(c.dialed) >= 90*time.Second)) {
			if !c.dialed.IsZero() {
				drop = append(drop, c.node)
			}
			if c.direct && !expired {
				c.dialed = time.Time{}
				c.retry = now.Add(5 * time.Minute)
			} else {
				delete(b.entries, id)
				b.dirty = b.dirty || c.direct
			}
		} else if !c.dialed.IsZero() {
			slots--
		}
	}
	for _, direct := range []bool{true, false} {
		for id, c := range b.entries {
			if _, live := b.connected[id]; !live && c.direct == direct && c.dialed.IsZero() && !now.Before(c.retry) && slots > 0 {
				c.dialed = now
				add = append(add, c.node)
				slots--
			}
		}
	}
	b.mu.Unlock()
	for _, n := range drop {
		b.drop(n)
	}
	for _, n := range add {
		b.add(n)
	}
	b.flush()
}

func (b *peerBook) flush() {
	b.mu.Lock()
	if !b.dirty || b.cache == "" {
		b.mu.Unlock()
		return
	}
	var state exchangeCache
	for _, c := range b.entries {
		if c.direct {
			state.Records = append(state.Records, exchangeRecord{exchangeWire(c.node), uint64(c.seen.Unix())})
		}
	}
	for id := range b.blocked {
		state.Blocked = append(state.Blocked, id)
	}
	b.dirty = false
	b.mu.Unlock()
	b.save(state)
}

func (b *peerBook) load() {
	info, err := os.Lstat(b.cache)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return
	}
	raw, err := os.ReadFile(b.cache)
	var state exchangeCache
	if err != nil || rlp.DecodeBytes(raw, &state) != nil || len(state.Records) > 32 || len(state.Blocked) > 32 {
		return
	}
	for _, id := range state.Blocked {
		if !b.reserved[id] {
			b.blocked[id] = true
		}
	}
	now := time.Now()
	for _, r := range state.Records {
		seen := time.Unix(int64(r.Seen), 0)
		if seen.After(now) || now.Sub(seen) >= exchangeTTL {
			continue
		}
		if n := b.parse(r.Endpoint); n != nil {
			b.remember(n, exchangeGroup(exchangeAddress(n).Addr()), true, seen)
		}
	}
	b.dirty = false
}

func (b *peerBook) save(records exchangeCache) {
	f, err := os.CreateTemp(filepath.Dir(b.cache), ".raster-peers-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	err = rlp.Encode(f, records)
	if f.Close() == nil && err == nil {
		_ = os.Rename(f.Name(), b.cache)
	}
}
