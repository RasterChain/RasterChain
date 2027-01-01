# RasterChain

RasterChain is a proof-of-work network built on Core-Geth. The headless client runs an archive node and can use explicitly selected NVIDIA GPUs for RasterPoW. The verifier runs independently of the mining hardware.

| Network parameter | Value |
| --- | --- |
| Asset | XRC · 18 decimals |
| Chain and peer network ID | 45780 (`0xb2d4`) |
| Genesis | 1 January 2027, 14:00 UTC |
| Genesis hash | `0xa985b5600739efbcbf66ae28f0d80a99be407e1610acc463a15b3b3a9af2d5fb` |
| Initial allocation | 0 XRC |
| Block gas limit | 50,000,000 |
| Difficulty adjustment | ASERT · 5 second target · 600 second half-life |
| Block subsidy | 10 XRC · 6 strong · 2 weak · 2 founder |

## Run a node

Extract the client for your platform. Use PowerShell on Windows or a terminal on Linux. The archive-only Linux build requires no GPU. Run one process per data directory.

### Windows

```powershell
$peer = 'enode://a6a01db97d095bc84a950cec56e0dd42d634c35826eb597e2762c8549a4a583c6dd4cfe181ff8ab6efa4a1aa7febf43be659ab903eeb6c2b236bdd727fc426bb@15.235.162.235:30303?discport=0'
.\RasterChain.exe node --datadir .\data --peer $peer --rpc 127.0.0.1:8545
```

### Linux

```sh
peer='enode://a6a01db97d095bc84a950cec56e0dd42d634c35826eb597e2762c8549a4a583c6dd4cfe181ff8ab6efa4a1aa7febf43be659ab903eeb6c2b236bdd727fc426bb@15.235.162.235:30303?discport=0'
./RasterChain node --datadir ./data --peer "$peer" --rpc 127.0.0.1:8545
```

Use `--peer` once per additional trusted connection address. Each peer must present the RasterChain chain ID, peer network ID and genesis. Set `--listen 0.0.0.0:30303` to accept incoming connections. RPC is optional and accepts loopback connections only. The [service unit](deployment/rasterchain.service) runs an archive node.

## Mine

Use the GPU build with a supported NVIDIA driver, OpenCL 1.2 and `nvidia-smi`. Run `nvidia-smi -L` to find the device UUIDs. Replace the example address and UUIDs with your public payout address and selected devices. Keep the peer variable from the node instructions. Stop the node first if you are reusing its data directory.

```powershell
.\RasterChain.exe mine --datadir .\data --peer $peer --beneficiary 0xYOUR_ADDRESS --gpu GPU-UUID-1,GPU-UUID-2 --cutoff 84
```

```sh
./RasterChain mine --datadir ./data --peer "$peer" --beneficiary 0xYOUR_ADDRESS --gpu GPU-UUID-1,GPU-UUID-2 --cutoff 84
```

Add `--pool` to join cooperative mining. Each selected GPU receives its own nonce range. The miner waits for the genesis time and a synchronized peer before preparing the dataset. The initial dataset is about 2 GiB. Device temperature readings must be current and below the configured cutoff. Press Ctrl+C to stop.

## Consensus and rewards

The client checks time, ancestry, RasterPoW results, transaction execution, receipt roots, state roots and native rewards on import. It selects the branch with the greatest cumulative verified work. Equal work uses the lower tip hash. Confirmations can reverse when a heavier branch arrives.

Solo and founder income matures after 720 blocks. The [founder address](ops/founder.json) receives 2 XRC from the block subsidy. Weak and cooperative rewards use work-weighted periods of 120 blocks. Late standalone proofs can earn credit for the original period through the fifth following height. Delayed proofs add no historical work. The base fee is burned.

## Release status

These unsigned builds have not completed live GPU or independent network qualification. The UTC rule limits when nodes accept blocks. With a public genesis it cannot establish when a miner computed a proof. Omission of a weak proof through its full eligibility window can still affect payouts.

[Build from source](BUILD.md) · [Network settings](ops/network.json) · [Genesis](ops/genesis.json) · [Runtime](desktop/runtime/) · [RasterPoW](research/rasterpow/)
