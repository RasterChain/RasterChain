package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"io"
	"log"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

const (
	parentPeerCommandBytes = 256
	parentPeerCommandQueue = 16
)

// Read the shutdown byte even while a peer operation is in flight. Ignore
// oversized lines and excess queued commands rather than blocking the pipe.
func readParentPipe(input io.Reader, cancel context.CancelFunc, commands chan<- string) {
	defer close(commands)
	defer cancel()

	reader := bufio.NewReader(input)
	var line [parentPeerCommandBytes]byte
	length := 0
	for {
		b, err := reader.ReadByte()
		if err != nil || b == 1 {
			return
		}
		if b == '\n' {
			if length != 0 && length <= len(line) {
				select {
				case commands <- string(line[:length]):
				default:
				}
			}
			length = 0
			continue
		}
		if length < len(line) {
			line[length] = b
		}
		if length <= len(line) {
			length++
		}
	}
}

func applyParentPeerCommands(ctx context.Context, commands <-chan string, book *peerBook) {
	for {
		select {
		case <-ctx.Done():
			return
		case command, ok := <-commands:
			if !ok || ctx.Err() != nil {
				return
			}
			node, id, err := parseParentPeerCommand(command)
			if err == nil {
				if node != nil {
					err = book.addManual(node)
				} else {
					err = book.removeManual(id)
				}
			}
			if err != nil {
				log.Print("Desktop peer change rejected: ", err)
			}
		}
	}
}

// A plus requires an enode; a minus accepts an enode or a canonical peer ID.
// Return the node only for additions.
func parseParentPeerCommand(command string) (*enode.Node, enode.ID, error) {
	var id enode.ID
	if len(command) < 2 || len(command) > parentPeerCommandBytes {
		return nil, id, errRasterPeer
	}
	value := command[1:]
	switch command[0] {
	case '+':
		node, err := parseRasterPeer(value)
		return node, id, err
	case '-':
		if strings.HasPrefix(value, "enode://") {
			node, err := parseRasterPeer(value)
			if err != nil {
				return nil, id, err
			}
			return nil, node.ID(), nil
		}
		if len(value) == 2*len(id) && value == strings.ToLower(value) {
			if _, err := hex.Decode(id[:], []byte(value)); err == nil && id != (enode.ID{}) {
				return nil, id, nil
			}
		}
	}
	return nil, enode.ID{}, errRasterPeer
}

type peerControlRPC struct {
	e         *rasterEngine
	port      uint16
	self      string
	publicKey string
}

type peerConnectionStatus struct {
	ID               string `json:"id"`
	Address          string `json:"address"`
	Inbound          bool   `json:"inbound"`
	Version          uint   `json:"version"`
	Height           uint64 `json:"height"`
	Synced           bool   `json:"synced"`
	Source           string `json:"source"`
	ConnectedSeconds int64  `json:"connectedSeconds"`
}

type peerControlStatus struct {
	Listening bool                   `json:"listening"`
	Port      uint16                 `json:"port"`
	SelfID    string                 `json:"selfId"`
	SelfKey   string                 `json:"selfKey"`
	Peers     []peerConnectionStatus `json:"peers"`
}

func newPeerControlRPC(e *rasterEngine, server *p2p.Server) *peerControlRPC {
	addr, _ := netip.ParseAddrPort(server.ListenAddr)
	return &peerControlRPC{e: e, port: addr.Port(), self: server.Self().ID().String(),
		publicKey: hex.EncodeToString(crypto.FromECDSAPub(&server.PrivateKey.PublicKey)[1:])}
}

func (r *peerControlRPC) PeerStatus() peerControlStatus {
	out := peerControlStatus{
		Listening: r.port != 0,
		Port:      r.port,
		SelfID:    r.self,
		SelfKey:   r.publicKey,
		Peers:     make([]peerConnectionStatus, 0),
	}
	now := time.Now()
	r.e.activePeers.Range(func(key, value any) bool {
		peer, ok := key.(*p2p.Peer)
		if !ok {
			return true
		}
		progress := value.(peerProgress)
		source, _ := r.e.book.describe(peer.ID())
		switch {
		case source == "manual" || source == "configured":
			source = "configured"
		case peer.Inbound():
			source = "incoming"
		default:
			source = "discovered"
		}
		match, matched := r.e.peerHeads.Load(peer)
		out.Peers = append(out.Peers, peerConnectionStatus{
			ID:               peer.ID().String(),
			Address:          peer.RemoteAddr().String(),
			Inbound:          peer.Inbound(),
			Version:          progress.version,
			Height:           progress.height,
			Synced:           matched && r.e.matchesHead(match.(rasterMatch)),
			Source:           source,
			ConnectedSeconds: int64(max(time.Duration(0), now.Sub(progress.connected)) / time.Second),
		})
		return true
	})
	sort.Slice(out.Peers, func(i, j int) bool { return out.Peers[i].ID < out.Peers[j].ID })
	return out
}
