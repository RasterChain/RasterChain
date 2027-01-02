# RasterChain

RasterChain is a proof-of-work network. Its native currency is **XRC**. You can use the explorer without installing anything, run an archive node to verify the chain yourself, or use the GPU client to mine.

[Block explorer](https://explorer.rasterchain.org/) · [Backup explorer](https://rasterchain.org/explorer/) · [Downloads](https://github.com/RasterChain/RasterChain/releases) · [Mining guide](https://rasterchain.org/mining/)

## Choose your download

For a wallet and graphical mining controls, use [Desktop releases](https://github.com/RasterChain/Desktop/releases). For the command line, open [CLI releases](https://github.com/RasterChain/RasterChain/releases), find the release marked **Latest** and expand **Assets**.

| Platform and use | File |
| --- | --- |
| Windows x64 node or NVIDIA miner | `RasterChain-windows-amd64.zip` |
| Linux x64 node or NVIDIA miner | `RasterChain-linux-amd64.zip` |
| Linux x64 archive server without mining | `RasterChain-archive-linux-amd64.zip` |

Download your ZIP and `SHA256SUMS` from the same release. The source archives and Desktop compatibility manifest are not needed to run the CLI.

Before extracting, compare the SHA-256 hash with the line for that exact filename in `SHA256SUMS`. In PowerShell, run `Get-FileHash .\RasterChain-windows-amd64.zip`. On Linux, run `sha256sum RasterChain-linux-amd64.zip` or substitute the archive server filename. If the hashes differ, stop and download the files again.

Extract the full ZIP into a new folder. Open a terminal there to run the client. The binaries are unsigned.

## Checking and updating your version

Run `./RasterChain --version` on Linux or `.\RasterChain.exe --version` on Windows. This prints the version without starting a node, opening chain data or using a GPU.

Desktop manages its own CLI. Compatible versions of Desktop can download a verified update from the official GitHub release while you mine. The running node or miner keeps its current executable until you stop it. The staged CLI takes effect on your next manual start. An update never starts mining.

For a standalone CLI, verify the ZIP with SHA256SUMS, extract it to a fresh directory and switch after the current process exits. Keep your data directory. The Desktop compatibility manifest is for automated updates and does not need to be installed manually.

## Run a node

### Peer discovery and bulk sync

The official archive address below also selects a second RasterChain bootstrap on TCP 30304. Both currently run on the same host. You can instead pass one or more independent RasterChain addresses with repeated `--peer` options. Use the full public enode address for each. Only RasterChain peers with the matching chain, network and genesis participate in sync. Do not use Ethereum or Ethereum Classic peers.

Compatible peers exchange recently observed public listener addresses and retrieve up to 64 consecutive blocks per request. Larger blocks or proof-heavy ranges use smaller responses. Older peers still work one block at a time. Your node checks every block, proof and state transition locally. A small cache of connected peer addresses allows reconnection after a restart.

To serve other nodes, add `--listen 0.0.0.0:30303` to a CLI node or mining command. Without this option the CLI makes outbound connections only. Desktop enables incoming connections by default, with an opt-out under **Node**. A listener can be announced to connected peers. Other users still need a reachable TCP port. Neither the CLI nor Desktop changes your router or firewall. Keep wallet RPC on loopback.

The second bootstrap can also be specified directly.

```text
enode://6a5f38eece9257d2347d3133bca0ffc50a486d75fb05f4f8c0f55d7409eb59de944910b480da7c1279e9c6817408f2922f7ac638dd5c4cc7c758d79aeca8123a@15.235.162.235:30304?discport=0
```


A node checks and stores blocks. It can run without mining. Use a dedicated data directory with space for the growing archive. If you're here to mine, you can [skip directly to mining](#mine). The miner starts its own node.

### Windows

Right-click inside the extracted folder and choose **Open in Terminal**. Select PowerShell. Paste the complete block.

```powershell
.\RasterChain.exe node --datadir .\data --peer 'enode://a6a01db97d095bc84a950cec56e0dd42d634c35826eb597e2762c8549a4a583c6dd4cfe181ff8ab6efa4a1aa7febf43be659ab903eeb6c2b236bdd727fc426bb@15.235.162.235:30303?discport=0' --rpc 127.0.0.1:8545
```

### Linux

```sh
chmod +x ./RasterChain
./RasterChain node --datadir ./data --peer 'enode://a6a01db97d095bc84a950cec56e0dd42d634c35826eb597e2762c8549a4a583c6dd4cfe181ff8ab6efa4a1aa7febf43be659ab903eeb6c2b236bdd727fc426bb@15.235.162.235:30303?discport=0' --rpc 127.0.0.1:8545
```

The startup line shows your chain ID, genesis hash and local height. A new archive starts at block zero. Compare your local height with the explorer as it syncs. Use **Ctrl+C** and let the process exit before starting another command with the same data directory.

## Mine

You need a supported NVIDIA GPU, an OpenCL driver, and a **public 0x receiving address** from a wallet you control. Only the receiving address is needed. Never enter your recovery phrase or private key.

The commands below show the NVIDIA cards and ask for a GPU UUID and payout address. Copy the full identifier starting with `GPU-`. For multiple cards, enter their UUIDs separated by commas without spaces. Run all lines in the same terminal.

### Windows mining

```powershell
nvidia-smi -L
$gpu = (Read-Host 'GPU UUID or comma-separated UUIDs').Trim()
$address = (Read-Host 'Public 0x payout address').Trim()
if ($address -notmatch '^0x[0-9a-f]{40}$' -or $address -match '^0x0{40}$') { throw 'Enter a nonzero public 0x address' }
.\RasterChain.exe mine --datadir .\data --peer 'enode://a6a01db97d095bc84a950cec56e0dd42d634c35826eb597e2762c8549a4a583c6dd4cfe181ff8ab6efa4a1aa7febf43be659ab903eeb6c2b236bdd727fc426bb@15.235.162.235:30303?discport=0' --beneficiary "$address" --gpu "$gpu" --cutoff 84
```

### Linux mining

```sh
chmod +x ./RasterChain
nvidia-smi -L
printf 'GPU UUID or comma-separated UUIDs: '
read -r gpu
printf 'Public 0x payout address: '
read -r address
./RasterChain mine --datadir ./data --peer 'enode://a6a01db97d095bc84a950cec56e0dd42d634c35826eb597e2762c8549a4a583c6dd4cfe181ff8ab6efa4a1aa7febf43be659ab903eeb6c2b236bdd727fc426bb@15.235.162.235:30303?discport=0' --beneficiary "$address" --gpu "$gpu" --cutoff 84
```

The miner waits for a synchronized peer, then builds a dataset of about 2 GiB on first use. Each GPU gets a different range of work. The maximum supported temperature cutoff is 84 °C. You can choose a lower value. Stop with **Ctrl+C**.

**RasterPool is the default.** Running an existing mining command without a mode flag now shares the 6 XRC strong reward from pooled blocks according to eligible work. To keep mining solo, append `--solo` before restarting. The global weak reward applies in both modes.

For scripts that also run on older clients, use `--pool` for RasterPool or `--pool=false` for Solo. Use only one mode flag. Stop the miner before switching modes and check the reward mode in the startup log on this version.

### Optional mining statistics

To share statistics for one run, append `--report-mining` to your usual `mine` command. Sharing is off by default. Restart without the flag to stop sharing. No account or separate pool registration is required.

About once a minute, the miner sends completed GPU attempts, the expected and observed number of strong results, elapsed seconds, mode, chain ID, a sequence number and a random session ID to https://explorer.rasterchain.org/api/v1/mining-report. The server sees the connection IP. Reports contain no wallet address or GPU identifiers. The explorer retains only the latest interval per active session for up to 150 seconds in memory.

Completed attempts include stale results and results discarded after another GPU finds a candidate. Strong results are target matches, not guaranteed block wins. Reports are voluntary, unverified and independent of rewards. The explorer cannot count attempts from clients that do not report.

### Sync and live mining status

Mining waits until a peer confirms the same verified chain head. During a first sync, compare the local block and peer target in the log. If the local block keeps rising, leave the node running. If there are no peers, check your configured RasterChain peer and network connection. A temporary loss of sync makes the miner wait for a matching head again. A GPU safety stop still requires attention.

Desktop can read a local temperature for each selected GPU while sync is in progress. During mining, the displayed rate comes from completed GPU work over elapsed time. A missing or expired reading is unavailable. These local readings do not require optional statistics sharing.

## Common problems

| Symptom | What to do |
| --- | --- |
| “Unexpected arguments or mining options without the mine command” | Paste the complete mining example above. Earlier examples depended on a shell variable called `$peer`. The new examples include the address directly. |
| The command is missing or a window closes immediately | Extract the ZIP, then run the command from PowerShell or a Linux terminal in the extracted folder. |
| Waiting for a synchronized peer | Check the complete enode address and outbound TCP access to port 30303. You can add another RasterChain peer with a second `--peer`. |
| GPU detection fails | Check that `nvidia-smi -L` lists your GPU and that the driver provides OpenCL. The archive-only build cannot mine. |
| Temperature sample expired | The first stale startup reading gets one retry. Check that `nvidia-smi` responds promptly. Restart mining once readings are current. |
| Missing temperature, hot GPU or dispatch timeout | Check the driver, cooling and device load. The miner pauses on unsafe readings. Restart the command explicitly once the issue is resolved. |
| The data directory is locked | Stop the other node or miner using that folder and wait for it to exit. |

## Network and rewards

| Setting | Value |
| --- | --- |
| Public RPC | `https://rpc.rasterchain.org/` |
| Chain ID and peer network ID | 45780 (`0xb2d4`) |
| Currency | XRC · 18 decimals |
| Genesis | 1 January 2027, 14:00 UTC · zero premine |
| Genesis hash | `0xa985b5600739efbcbf66ae28f0d80a99be407e1610acc463a15b3b3a9af2d5fb` |
| Gas limit | 50,000,000 per block |
| Block target | Five seconds on average, adjusted by ASERT with a 600-second half-life |

Each canonical block after genesis issues 10 XRC. Strong work receives 6 XRC, weak work shares 2 XRC and the [founder](ops/founder.json) receives 2 XRC. Solo and founder payments mature after 720 blocks. Weak and cooperative work use 120-block reward periods. A standalone weak proof can still earn credit through the fifth following height. Proofs omitted throughout the window expire unpaid, which can affect the other miners’ shares. The base fee is burned. A heavier branch can reverse confirmations.

## Operators and developers

The node uses explicit peer addresses. To accept incoming peers, add `--listen 0.0.0.0:30303`. The [Linux service](deployment/rasterchain.service) runs an archive node. Keep the node's local RPC bound to loopback.

The public RPC supports canonical chain reads and submission of signed transactions. Version 1.0.0 lacks gas estimation, contract calls and local signing. See the [RPC guide](https://rasterchain.org/developers/#rpc) for the method list.

[Build from source](BUILD.md) · [Network configuration](ops/network.json) · [Genesis](ops/genesis.json) · [Client source](desktop/runtime/) · [RasterPoW](research/rasterpow/)
