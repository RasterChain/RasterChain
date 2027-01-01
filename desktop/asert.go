// Parent-based ASERT for five-second blocks.
package main

import (
	"errors"
	"math/big"
)

// labTarget derives the child target using the parent's height and timestamp.
// The first reward block uses the anchor. The caller supplies the half-life.
func labTarget(anchor *big.Int, height, parentTime, genesisTime, halfLife uint64) (*big.Int, error) {
	if anchor == nil || anchor.Sign() <= 0 || anchor.BitLen() > 256 || halfLife == 0 ||
		parentTime < genesisTime || (height == 0 && parentTime != genesisTime) {
		return nil, errors.New("invalid ASERT inputs")
	}
	if height == 0 {
		return new(big.Int).Set(anchor), nil
	}
	// Convert before multiplying by five. Both drift and the fixed-point
	// exponent can exceed the signed and unsigned limits of machine integers.
	expected := new(big.Int).SetUint64(height)
	expected.Mul(expected, big.NewInt(5))
	drift := new(big.Int).SetUint64(parentTime - genesisTime)
	drift.Sub(drift, expected)
	exponent := new(big.Int).Lsh(drift, 16)
	exponent.Quo(exponent, new(big.Int).SetUint64(halfLife)) // truncate toward zero
	radix := big.NewInt(1 << 16)
	whole, fraction := new(big.Int), new(big.Int)
	whole.DivMod(exponent, radix, fraction) // floor, remainder in [0, 65536)
	maximum := new(big.Int).Lsh(big.NewInt(1), 256)
	maximum.Sub(maximum, big.NewInt(1))
	if whole.Cmp(big.NewInt(256)) >= 0 {
		return maximum, nil
	}
	if whole.Cmp(big.NewInt(-256)) < 0 {
		return big.NewInt(1), nil
	}

	// Evaluate the pilot polynomial with wide intermediate values. Saturate
	// before converting the bounded shift to a platform-sized count.
	scale := big.NewInt(5127)
	scale.Mul(scale, fraction).Add(scale, big.NewInt(971821376))
	scale.Mul(scale, fraction).Add(scale, big.NewInt(195766423245049))
	scale.Mul(scale, fraction).Add(scale, big.NewInt(1<<47))
	scale.Rsh(scale, 48).Add(scale, radix)
	target := new(big.Int).Mul(anchor, scale)
	if shift := whole.Int64() - 16; shift < 0 {
		target.Rsh(target, uint(-shift))
	} else {
		target.Lsh(target, uint(shift))
	}
	if target.Sign() == 0 {
		return big.NewInt(1), nil
	}
	if target.BitLen() > 256 {
		return maximum, nil
	}
	return target, nil
}
