// Verifier-only build. The GPU build supplies the same interface via gpu.go.
package main

import (
    "context"
    "errors"
    "math/big"

    "github.com/ethereum/go-ethereum/common"
)

var errNoMiner = errors.New("this executable contains the verifier only, use the GPU build for mining")

type gpuMiner struct{ attempts *attemptCounter }

func openGPUMiner(context.Context, []string, string, int) (*gpuMiner, error) {
    return nil, errNoMiner
}
func (*gpuMiner) Prepare(context.Context, uint64) error { return errNoMiner }
func (*gpuMiner) Search(context.Context, uint64, common.Hash, *big.Int, *big.Int) (uint64, common.Hash, error) {
    return 0, common.Hash{}, errNoMiner
}
func (*gpuMiner) Close() {}
