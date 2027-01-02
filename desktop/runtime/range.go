package main

import (
	"bytes"
	"context"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/rlp"
	"time"
)

const (
	maxBatchBlocks = 64
	maxBatchBytes  = 2 << 20
	maxBatchProofs = 256
)

// Range mode is negotiated only by raster/2. Each element is a complete
// legacy packet. A single large block can still use the legacy envelope.
func (e *rasterEngine) serveRange(rw p2p.MsgReadWriter, first *blockPacket, data []byte) error {
	packets := []rlp.RawValue{data}
	total := len(data)
	proofs := len(first.Weak) + len(first.Late)
	prev := first.Block
	for len(packets) < maxBatchBlocks && total+9 < maxBatchBytes && proofs < maxBatchProofs {
		if prev.NumberU64() >= e.chain.CurrentBlock().Number.Uint64() {
			break
		}
		packet, err := e.exportBlock(prev.NumberU64() + 1)
		if err != nil || packet.Block.ParentHash() != prev.Hash() {
			break
		}
		count := len(packet.Weak) + len(packet.Late)
		if proofs+count > maxBatchProofs {
			break
		}
		raw, err := rlp.EncodeToBytes(packet)
		if err != nil || total+len(raw)+9 > maxBatchBytes {
			break
		}
		total += len(raw)
		proofs += count
		packets = append(packets, raw)
		prev = packet.Block
	}
	if len(packets) == 1 {
		return rw.WriteMsg(p2p.Msg{Code: rasterBlock, Size: uint32(len(data)), Payload: bytes.NewReader(data)})
	}
	return p2p.Send(rw, rasterBatch, packets)
}

func decodeRange(data []byte, parents []rasterTip) ([]blockPacket, error) {
	if len(data) > maxBatchBytes || len(parents) == 0 {
		return nil, errRasterPeer
	}
	body, tail, err := rlp.SplitList(data)
	if err != nil || len(tail) != 0 || len(body) == 0 {
		return nil, errRasterPeer
	}
	var packets []blockPacket
	proofs := 0
	for len(body) > 0 {
		if len(packets) >= maxBatchBlocks {
			return nil, errRasterPeer
		}
		_, rest, err := rlp.SplitList(body)
		if err != nil {
			return nil, errRasterPeer
		}
		var p blockPacket
		if rlp.DecodeBytes(body[:len(body)-len(rest)], &p) != nil || p.Block == nil || !p.Block.Number().IsUint64() || p.Block.NumberU64() == 0 {
			return nil, errRasterPeer
		}
		parent := rasterTip{p.Block.NumberU64() - 1, p.Block.ParentHash()}
		if len(packets) == 0 {
			found := false
			for _, v := range parents {
				if v == parent {
					found = true
					break
				}
			}
			if !found {
				return nil, errRasterPeer
			}
		} else {
			prev := packets[len(packets)-1].Block
			if parent.Height != prev.NumberU64() || parent.Hash != prev.Hash() {
				return nil, errRasterPeer
			}
		}
		proofs += len(p.Weak) + len(p.Late)
		if proofs > maxBatchProofs {
			return nil, errRasterPeer
		}
		packets = append(packets, p)
		body = rest
	}
	return packets, nil
}

func (e *rasterEngine) acceptRange(ctx context.Context, rw p2p.MsgReadWriter, data []byte, parents []rasterTip) (rasterTip, error) {
	packets, err := decodeRange(data, parents)
	if err != nil {
		return rasterTip{}, err
	}
	last := time.Now()
	var tip rasterTip
	for i := range packets {
		if ctx.Err() != nil {
			return rasterTip{}, ctx.Err()
		}
		b := packets[i].Block
		tip = rasterTip{b.NumberU64(), b.Hash()}
		if !e.chain.HasBlockAndState(tip.Hash, tip.Height) {
			if err := e.importBlock(&packets[i]); err != nil {
				return rasterTip{}, err
			}
			if e.chain.CurrentBlock().Hash() == tip.Hash {
				e.fastProgress.Store(time.Now().UnixMilli())
			}
		}
		if time.Since(last) >= 2*time.Second {
			if err := p2p.Send(rw, rasterStatus, e.peerStatus()); err != nil {
				return rasterTip{}, err
			}
			last = time.Now()
		}
	}
	return tip, nil
}

// A legacy peer remains connected and takes over if bulk progress stops.
func (e *rasterEngine) preferFast(version uint, target uint64) bool {
	if version != 1 {
		return false
	}
	height := e.chain.CurrentBlock().Number.Uint64()
	age := time.Now().UnixMilli() - e.fastProgress.Load()
	return target > height && target-height > maxBatchBlocks && age >= 0 && age < 5000
}
