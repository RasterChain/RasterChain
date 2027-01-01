package main

import (
	"encoding/binary"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// The caller supplies the checked parent, predecessor and network identity.
// Only the two seal fields are excluded from the candidate commitment.
func rasterWorkID(domain string, chainID uint64, genesis common.Hash, founder common.Address, parent, header *types.Header, target *big.Int, priorTip common.Hash) common.Hash {
	pre := types.CopyHeader(header)
	pre.MixDigest = common.Hash{}
	pre.Nonce = types.BlockNonce{}
	return crypto.Keccak256Hash([]byte(domain), binary.BigEndian.AppendUint64(nil, chainID),
		genesis[:], parent.Root[:], priorTip[:], common.BigToHash(target).Bytes(), founder[:], pre.Hash().Bytes())
}

// Both bounds are exclusive. The weak interval may end at 2^256.
func verifyRasterSeal(header *types.Header, workID common.Hash, target *big.Int, weakBound *big.Int, wantWeak bool) (common.Hash, error) {
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Sign() == 0 ||
		target == nil || target.Sign() <= 0 || target.BitLen() > 256 || weakBound == nil ||
		weakBound.Cmp(target) <= 0 || weakBound.Cmp(new(big.Int).Lsh(big.NewInt(1), 256)) > 0 {
		return common.Hash{}, errors.New("invalid RasterPoW height or bounds")
	}
	mix, result, err := rasterEvaluate(header.Number.Uint64(), workID, header.Nonce.Uint64())
	if err != nil {
		return common.Hash{}, err
	}
	value := new(big.Int).SetBytes(result[:])
	if header.MixDigest != mix || value.Cmp(weakBound) >= 0 || (value.Cmp(target) >= 0) != wantWeak {
		return common.Hash{}, errors.New("RasterPoW seal or class mismatch")
	}
	return result, nil
}

func rasterChildTarget(anchor *big.Int, openingTime, halfLife uint64, parent *types.Header) (*big.Int, error) {
	if parent == nil || parent.Number == nil || !parent.Number.IsUint64() || parent.Number.Uint64() == ^uint64(0) {
		return nil, errors.New("invalid RasterPoW parent height")
	}
	return labTarget(anchor, parent.Number.Uint64(), parent.Time, openingTime, halfLife)
}
