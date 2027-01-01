package main

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/types"
)

type nativeCredit struct {
	Role       string         `json:"role"`
	Owner      common.Address `json:"owner"`
	AmountWei  string         `json:"amountWei"`
	EarnedFrom uint64         `json:"earnedFrom"`
	EarnedTo   uint64         `json:"earnedTo"`
}

// nativeActivity describes pre-transaction reward credits on the given branch.
// The replay uses the parent root and never commits its disposable state.
func (e *rasterEngine) nativeActivity(block *types.Block) ([]nativeCredit, []common.Address, error) {
	if block == nil || !block.Number().IsUint64() {
		return nil, nil, errInvalidBlock
	}
	height := block.NumberU64()
	credits := []nativeCredit{}
	owners := []common.Address{}
	if height <= rewardMaturity {
		return credits, owners, nil
	}
	parent := e.chain.GetHeader(block.ParentHash(), height-1)
	if parent == nil {
		return nil, nil, consensus.ErrUnknownAncestor
	}
	view, err := e.chain.StateAt(parent.Root)
	if err != nil {
		return nil, nil, err
	}
	ledger := rewardLedger{s: view}
	expected := make(map[common.Address]*big.Int)
	total := new(big.Int)
	record := func(role string, owner common.Address, amount *big.Int, first, last uint64) {
		if expected[owner] == nil {
			expected[owner] = new(big.Int)
			owners = append(owners, owner)
		}
		expected[owner].Add(expected[owner], amount)
		total.Add(total, amount)
		if amount.Sign() > 0 {
			credits = append(credits, nativeCredit{role, owner, amount.String(), first, last})
		}
	}

	earned := height - rewardMaturity
	direct := common.BytesToAddress(ledger.get("direct/" + rewardIndex(earned)).Bytes())
	if direct != rewardBook {
		if !rewardOwner(direct) {
			return nil, nil, errRewardState
		}
		record("solo", direct, rewardUint(rewardStrong), earned, earned)
	}
	record("founder", rewardPayee, rewardUint(rewardFounder), earned, earned)
	if earned >= rewardPeriod+rewardWindow-1 {
		elapsed := earned - (rewardPeriod + rewardWindow - 1)
		cohort, offset := elapsed/rewardPeriod, elapsed%rewardPeriod
		if err := nativeSettlement(ledger, "weak", cohort, offset, rewardRate, record); err != nil {
			return nil, nil, err
		}
		if err := nativeSettlement(ledger, "pool", cohort, offset, rewardRate+1, record); err != nil {
			return nil, nil, err
		}
	}

	before := make(map[common.Address]*big.Int, len(owners))
	for _, owner := range owners {
		before[owner] = view.GetBalance(owner).ToBig()
	}
	escrow := ledger.get("escrow").Big()
	if err := beginRewards(view, height, rewardPayee); err != nil {
		return nil, nil, err
	}
	for _, owner := range owners {
		delta := new(big.Int).Sub(view.GetBalance(owner).ToBig(), before[owner])
		if delta.Cmp(expected[owner]) != 0 {
			return nil, nil, errRewardState
		}
	}
	if escrow.Sub(escrow, ledger.get("escrow").Big()).Cmp(total) != 0 {
		return nil, nil, errRewardState
	}
	if err := view.Error(); err != nil {
		return nil, nil, err
	}
	return credits, owners, nil
}

// Read just the rows due at this height. Prefix differences preserve the same
// integer rounding as settlement. Earned heights describe the owner's cohort.
func nativeSettlement(l rewardLedger, role string, cohort, offset, rate uint64,
	record func(string, common.Address, *big.Int, uint64, uint64)) error {
	group := role + "/" + rewardIndex(cohort) + "/"
	count := l.get(group + "count").Big()
	if !count.IsUint64() || count.Uint64() > rate*rewardPeriod {
		return errRewardState
	}
	if count.Sign() == 0 {
		return nil
	}
	start := offset * rate
	total, prefix := l.weight(group+"total"), l.weight(group+"prefix")
	budget := l.get(group + "budget").Big()
	if start >= count.Uint64() || total.Sign() <= 0 || prefix.Cmp(total) >= 0 {
		return errRewardState
	}
	share := func() *big.Int {
		value := new(big.Int).Mul(budget, prefix)
		return value.Quo(value, total)
	}
	prior := share()
	first, last := cohort*rewardPeriod+1, (cohort+1)*rewardPeriod
	for i := start; i < count.Uint64() && i < start+rate; i++ {
		row := group + "row/" + rewardIndex(i)
		owner := common.BytesToAddress(l.get(row).Bytes())
		weight := l.weight(group + "owner/" + owner.Hex())
		prefix.Add(prefix, weight)
		if !rewardOwner(owner) || weight.Sign() == 0 || prefix.Cmp(total) > 0 {
			return errRewardState
		}
		next := share()
		record(role, owner, new(big.Int).Sub(next, prior), first, last)
		prior = next
	}
	return nil
}
