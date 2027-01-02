package main

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
)

func TestImportVerificationBoundToOneAttempt(t *testing.T) {
	e := new(rasterEngine)
	p := &types.Header{Number: big.NewInt(1), Difficulty: big.NewInt(1), BaseFee: big.NewInt(1)}
	h := &types.Header{Number: big.NewInt(2), ParentHash: p.Hash(), Difficulty: big.NewInt(2), BaseFee: big.NewInt(1)}
	weak := types.CopyHeader(h)
	weak.Extra = make([]byte, 32)
	b := blockEvidence{Weak: []*types.Header{weak}}
	headers, err := rlp.EncodeToBytes([2]*types.Header{p, h})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := rlp.EncodeToBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	first := &verifiedImport{headers, raw}
	e.inserting.Store(first)
	p.Root[0]++
	if e.consumeImport(first, p, h, b) {
		t.Fatal("changed parent reused verification")
	}
	p.Root[0]--
	h.Nonce[0]++
	if e.consumeImport(first, p, h, b) {
		t.Fatal("changed header reused verification")
	}
	h.Nonce[0]--
	weak.Extra[1]++
	if e.consumeImport(first, p, h, b) {
		t.Fatal("changed evidence reused verification")
	}
	weak.Extra[1]--
	e.inserting.Store(nil)
	if e.consumeImport(first, p, h, b) {
		t.Fatal("verification survived insertion")
	}
	next := &verifiedImport{headers, raw}
	e.inserting.Store(next)
	if e.consumeImport(first, p, h, b) || e.consumeImport(nil, p, h, b) {
		t.Fatal("unrelated callback reused verification")
	}
	if !e.consumeImport(next, types.CopyHeader(p), types.CopyHeader(h), b) ||
		e.consumeImport(next, p, h, b) {
		t.Fatal("expected exactly one matching callback")
	}
}
