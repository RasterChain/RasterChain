// Review candidate only. Reward state belongs to the same branch and state
// root as execution. Neither hook reads the current seal or a local index.
package main

import (
	"errors"
	"math/big"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

const (
	rewardMaturity = 720
	rewardPeriod   = 120
	rewardWindow   = 6
	rewardProofCap = 64
	// Up to 125 inclusion heights can feed a 120-height cohort.
	rewardWeakRows = rewardProofCap * (rewardPeriod + rewardWindow - 1)
	rewardRate     = (rewardWeakRows + rewardPeriod - 1) / rewardPeriod
	rewardStrong   = uint64(6_000_000_000_000_000_000)
	rewardWeak     = uint64(2_000_000_000_000_000_000)
	rewardFounder  = uint64(2_000_000_000_000_000_000)
)

var (
	rewardBook     = common.BytesToAddress(crypto.Keccak256([]byte("RasterChain/45780/rewards/1")))
	rewardPayee    = common.HexToAddress("0xeBA9F25bc24d0AAe71Dc36A8d1867c03F225169E")
	errRewardState = errors.New("invalid RasterChain reward transition")
)

// The caller verifies the complete job, parent, seal, beneficiary, pool flag
// and target-derived common work unit. ID must commit to the original job.
type rewardProof struct {
	ID     common.Hash
	Height uint64
	Owner  common.Address
	Pooled bool
	Weight *big.Int
}

type rewardLedger struct {
	s *state.StateDB
}

func rewardIndex(n uint64) string       { return strconv.FormatUint(n, 10) }
func rewardUint(n uint64) *big.Int      { return new(big.Int).SetUint64(n) }
func rewardSlot(key string) common.Hash { return crypto.Keccak256Hash([]byte(key)) }

func (l rewardLedger) get(key string) common.Hash {
	return l.s.GetState(rewardBook, rewardSlot(key))
}

func (l rewardLedger) set(key string, value common.Hash) {
	l.s.SetState(rewardBook, rewardSlot(key), value)
}

func (l rewardLedger) put(key string, n uint64) {
	l.set(key, common.BigToHash(rewardUint(n)))
}

func (l rewardLedger) adjust(key string, delta *big.Int) error {
	v := new(big.Int).Add(l.get(key).Big(), delta)
	if v.Sign() < 0 || v.BitLen() > 256 {
		return errRewardState
	}
	l.set(key, common.BigToHash(v))
	return nil
}

// Individual verified weights are uint256. Aggregates may require 269 bits
// for 8,120 contributions. Keep both limbs and multiply before dividing.
func (l rewardLedger) weight(key string) *big.Int {
	hi := l.get(key + "/hi").Big()
	hi.Lsh(hi, 256)
	return hi.Add(hi, l.get(key).Big())
}

func (l rewardLedger) putWeight(key string, v *big.Int) error {
	if v.Sign() < 0 || v.BitLen() > 269 {
		return errRewardState
	}
	var limbs [64]byte
	v.FillBytes(limbs[:])
	l.set(key, common.BytesToHash(limbs[32:]))
	l.set(key+"/hi", common.BytesToHash(limbs[:32]))
	return nil
}

func rewardOwner(owner common.Address) bool {
	return owner != (common.Address{}) && owner != rewardBook
}

func rewardUnit(w *big.Int) bool {
	return w != nil && w.Sign() > 0 && w.BitLen() <= 256
}

// Never span ApplyTransaction or Finalise with a snapshot. The caller uses
// a disposable block state and discards it on ANY rejected block. Each hook
// also reverts its own writes on failure before returning to the caller.
func rewardStep(s *state.StateDB, apply func(rewardLedger) error) error {
	if s == nil {
		return errRewardState
	}
	revision := s.Snapshot()
	err := apply(rewardLedger{s})
	if err == nil {
		err = s.Error()
	}
	if err != nil {
		s.RevertToSnapshot(revision)
	}
	return err
}

// Automatic release to a fixed owner. Debit outstanding issuance first.
// No account code runs, including for contract beneficiaries.
func (l rewardLedger) credit(owner common.Address, amount *big.Int) error {
	if !rewardOwner(owner) || amount.Sign() < 0 || amount.BitLen() > 256 {
		return errRewardState
	}
	if amount.Sign() == 0 {
		return nil
	}
	balance := l.s.GetBalance(owner).ToBig()
	if balance.Add(balance, amount).BitLen() > 256 {
		return errRewardState
	}
	if err := l.adjust("escrow", new(big.Int).Neg(amount)); err != nil {
		return err
	}
	l.s.AddBalance(owner, uint256.MustFromBig(amount))
	return nil
}

func (l rewardLedger) contribute(group string, owner common.Address, w *big.Int, limit uint64) error {
	key := group + "owner/" + owner.Hex()
	units := l.weight(key)
	if units.Sign() == 0 {
		count := l.get(group + "count").Big()
		if !count.IsUint64() || count.Uint64() >= limit {
			return errRewardState
		}
		l.set(group+"row/"+rewardIndex(count.Uint64()), common.BytesToHash(owner[:]))
		l.put(group+"count", count.Uint64()+1)
	}
	if err := l.putWeight(key, units.Add(units, w)); err != nil {
		return err
	}
	total := l.weight(group + "total")
	return l.putWeight(group+"total", total.Add(total, w))
}

// The height determines the cursor. Process each owner exactly once in
// order of first contribution, clearing only rows whose credit is complete.
func (l rewardLedger) settle(group string, offset, rate uint64) error {
	count := l.get(group + "count").Big()
	if !count.IsUint64() || count.Uint64() > rate*rewardPeriod {
		return errRewardState
	}
	n := count.Uint64()
	if n == 0 {
		return nil
	}
	start := offset * rate
	total, prefix := l.weight(group+"total"), l.weight(group+"prefix")
	budget := l.get(group + "budget").Big()
	if start >= n || total.Sign() <= 0 || prefix.Cmp(total) >= 0 {
		return errRewardState
	}
	share := func() *big.Int {
		value := new(big.Int).Mul(budget, prefix)
		return value.Quo(value, total)
	}
	prior := share()
	for i := start; i < n && i < start+rate; i++ {
		row := group + "row/" + rewardIndex(i)
		owner := common.BytesToAddress(l.get(row).Bytes())
		key := group + "owner/" + owner.Hex()
		w := l.weight(key)
		prefix.Add(prefix, w)
		if w.Sign() == 0 || prefix.Cmp(total) > 0 {
			return errRewardState
		}
		next := share()
		if err := l.credit(owner, new(big.Int).Sub(next, prior)); err != nil {
			return err
		}
		prior = next
		l.set(row, common.Hash{})
		if err := l.putWeight(key, new(big.Int)); err != nil {
			return err
		}
	}
	if start+rate >= n {
		if prefix.Cmp(total) != 0 || prior.Cmp(budget) != 0 {
			return errRewardState
		}
		l.put(group+"count", 0)
		l.put(group+"budget", 0)
		if err := l.putWeight(group+"total", new(big.Int)); err != nil {
			return err
		}
		prefix.SetUint64(0)
	}
	return l.putWeight(group+"prefix", prefix)
}

func beginRewards(s *state.StateDB, height uint64, founder common.Address) error {
	if height == 0 || founder != rewardPayee {
		return errRewardState
	}
	return rewardStep(s, func(l rewardLedger) error {
		if height == 1 {
			// Empty genesis. Reserve the storage account before the first
			// transaction. STOP makes it inert and prevents code deployment.
			if s.Exist(rewardBook) {
				return errRewardState
			}
			s.SetNonce(rewardBook, 1)
			s.SetCode(rewardBook, []byte{0})
			l.set("founder", common.BytesToHash(founder[:]))
		}
		if l.get("founder") != common.BytesToHash(founder[:]) ||
			l.get("height") != common.BigToHash(rewardUint(height-1)) || l.get("executing") != (common.Hash{}) {
			return errRewardState
		}
		l.put("executing", height)
		if height <= rewardMaturity {
			return nil
		}
		earned := height - rewardMaturity
		direct := "direct/" + rewardIndex(earned)
		owner := common.BytesToAddress(l.get(direct).Bytes())
		// The reserved account marks pooled blocks. It receives no funds.
		if owner != rewardBook {
			if err := l.credit(owner, rewardUint(rewardStrong)); err != nil {
				return err
			}
		}
		l.set(direct, common.Hash{})
		if err := l.credit(founder, rewardUint(rewardFounder)); err != nil {
			return err
		}
		if err := l.adjust("founderPaid", rewardUint(rewardFounder)); err != nil {
			return err
		}
		if earned < rewardPeriod+rewardWindow-1 {
			return nil
		}
		elapsed := earned - (rewardPeriod + rewardWindow - 1)
		group := rewardIndex(elapsed/rewardPeriod) + "/"
		offset := elapsed % rewardPeriod
		if err := l.settle("weak/"+group, offset, rewardRate); err != nil {
			return err
		}
		return l.settle("pool/"+group, offset, rewardRate+1)
	})
}

// Keep duplicate protection until even a timely proof can no longer arrive.
// The archival body and any unsettled ownership survive cache removal.
func (l rewardLedger) expire(height uint64) error {
	if height <= rewardWindow {
		return nil
	}
	key := "admitted/" + rewardIndex(height-rewardWindow) + "/"
	count := l.get(key + "count").Big()
	if !count.IsUint64() || count.Uint64() > rewardProofCap {
		return errRewardState
	}
	for i := uint64(0); i < count.Uint64(); i++ {
		row := key + rewardIndex(i)
		id := l.get(row)
		if id == (common.Hash{}) {
			return errRewardState
		}
		l.set("seen/"+id.Hex(), common.Hash{})
		l.set(row, common.Hash{})
	}
	l.put(key+"count", 0)
	return nil
}

func accrueRewards(s *state.StateDB, height uint64, producer common.Address, pooled bool, strongWeight *big.Int, proofs []rewardProof) error {
	if height == 0 || !rewardOwner(producer) || !rewardUnit(strongWeight) || len(proofs) > rewardProofCap {
		return errRewardState
	}
	return rewardStep(s, func(l rewardLedger) error {
		if l.get("executing") != common.BigToHash(rewardUint(height)) ||
			l.get("height") != common.BigToHash(rewardUint(height-1)) {
			return errRewardState
		}
		if err := l.expire(height); err != nil {
			return err
		}
		group := rewardIndex((height-1)/rewardPeriod) + "/"
		direct := producer
		if pooled {
			direct = rewardBook
			if err := l.adjust("pool/"+group+"budget", rewardUint(rewardStrong)); err != nil {
				return err
			}
			if err := l.contribute("pool/"+group, producer, strongWeight, rewardWeakRows+rewardPeriod); err != nil {
				return err
			}
		}
		l.set("direct/"+rewardIndex(height), common.BytesToHash(direct[:]))
		if err := l.adjust("weak/"+group+"budget", rewardUint(rewardWeak)); err != nil {
			return err
		}
		admitted := "admitted/" + rewardIndex(height) + "/"
		for i, proof := range proofs {
			if proof.Height == 0 || proof.Height > height || height-proof.Height >= rewardWindow ||
				!rewardOwner(proof.Owner) || !rewardUnit(proof.Weight) || proof.ID == (common.Hash{}) ||
				l.get("seen/"+proof.ID.Hex()) != (common.Hash{}) {
				return errRewardState
			}
			l.put("seen/"+proof.ID.Hex(), height)
			l.set(admitted+rewardIndex(uint64(i)), proof.ID)
			origin := rewardIndex((proof.Height-1)/rewardPeriod) + "/"
			if err := l.contribute("weak/"+origin, proof.Owner, proof.Weight, rewardWeakRows); err != nil {
				return err
			}
			if proof.Pooled {
				if err := l.contribute("pool/"+origin, proof.Owner, proof.Weight, rewardWeakRows+rewardPeriod); err != nil {
					return err
				}
			}
		}
		l.put(admitted+"count", uint64(len(proofs)))
		// Close after the last eligible delivery. Empty weak budgets carry
		// forward. A zero-funded cooperative cohort drains with zero payout.
		if height >= rewardPeriod+rewardWindow-1 && (height-(rewardWindow-1))%rewardPeriod == 0 {
			closing := "weak/" + rewardIndex((height-(rewardWindow-1))/rewardPeriod-1) + "/"
			if l.weight(closing+"total").Sign() == 0 {
				if err := l.adjust("carry", l.get(closing+"budget").Big()); err != nil {
					return err
				}
				l.put(closing+"budget", 0)
			} else {
				if err := l.adjust(closing+"budget", l.get("carry").Big()); err != nil {
					return err
				}
				l.put("carry", 0)
			}
		}
		// The sole subsidy entry. No gas fees, second mint or seal credit.
		if err := l.adjust("escrow", rewardUint(rewardStrong+rewardWeak+rewardFounder)); err != nil {
			return err
		}
		l.put("height", height)
		l.put("executing", 0)
		return nil
	})
}
