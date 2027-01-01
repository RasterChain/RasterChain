// RasterChain's headless Core-Geth client. Running a node never selects a GPU.
package main

import (
    "context"
    "encoding/json"
    "errors"
    "flag"
    "fmt"
    "io"
    "log"
    "os"
    "os/signal"
    "path/filepath"
    "strings"
    "syscall"
    "time"

    "github.com/ethereum/go-ethereum/common"
    "github.com/ethereum/go-ethereum/rlp"
)

type peerList []string

func (p *peerList) String() string { return strings.Join(*p, ",") }
func (p *peerList) Set(raw string) error {
    if raw == "" || len(*p) >= 8 {
        return errRasterPeer
    }
    *p = append(*p, raw)
    return nil
}

func readPacket(input io.Reader) (*blockPacket, error) {
    data, err := io.ReadAll(io.LimitReader(input, maxPacketBytes+1))
    if err != nil {
        return nil, err
    }
    var packet blockPacket
    if len(data) > maxPacketBytes || rlp.DecodeBytes(data, &packet) != nil || packet.Block == nil {
        return nil, errInvalidBlock
    }
    return &packet, nil
}

func runClient(ctx context.Context, args []string) (err error) {
    if len(args) == 0 {
        return errors.New("choose status, node, mine, import or export")
    }
    cmd := args[0]
    flags := flag.NewFlagSet("RasterChain "+cmd, flag.ContinueOnError)
    var peers peerList
    flags.Var(&peers, "peer", "explicit RasterChain enode (repeat for more peers)")
    listen := flags.String("listen", "", "local IP:port for incoming RasterChain peers")
    endpoint := flags.String("rpc", "", "loopback IP:port for wallet RPC")
    dir := flags.String("datadir", "", "dedicated archive directory")
    height := flags.Uint64("height", 0, "canonical height to export")
    gpu := flags.String("gpu", "", "comma-separated NVIDIA GPU UUIDs")
    payout := flags.String("beneficiary", "", "public XRC payout address")
    pooled := flags.Bool("pool", false, "join the native cooperative reward pool")
    cutoff := flags.Int("cutoff", 84, "device temperature cutoff in Celsius, maximum 84")
    if err := flags.Parse(args[1:]); err != nil {
        return err
    }
    if flags.NArg() != 0 || (cmd != "mine" && (*gpu != "" || *payout != "" || *pooled)) {
        return errors.New("unexpected arguments or mining options without the mine command")
    }
    switch cmd {
    case "status":
        if *dir == "" {
            block, err := openDraftGenesis()
            if err != nil {
                return err
            }
            return json.NewEncoder(os.Stdout).Encode(map[string]any{
                "chainId": openingChainID, "genesis": block.Hash(), "time": block.Time(),
                "gasLimit": block.GasLimit(), "miningTimeReached": time.Now().Unix() >= openingUnix,
            })
        }
    case "mine":
        if *gpu == "" || !common.IsHexAddress(*payout) || !rewardOwner(common.HexToAddress(*payout)) ||
            *cutoff < 2 || *cutoff > 84 {
            return errors.New("mine requires --gpu, a valid --beneficiary and a cutoff from 2 to 84")
        }
    case "node", "import", "export":
    default:
        return fmt.Errorf("unknown command %q", cmd)
    }
    if *dir == "" {
        return errors.New("provide --datadir for the node archive")
    }
    root, err := filepath.Abs(*dir)
    if err != nil {
        return err
    }
    opening, err := readOpening()
    if err != nil {
        return err
    }
    e, err := openArchive(root, opening)
    if err != nil {
        return err
    }
    defer func() { err = errors.Join(err, e.shutdown()) }()
    switch cmd {
    case "status":
        return json.NewEncoder(os.Stdout).Encode(e.peerStatus())
    case "import":
        packet, err := readPacket(os.Stdin)
        if err != nil {
            return err
        }
        if err := e.importBlock(packet); err != nil {
            return err
        }
        return json.NewEncoder(os.Stdout).Encode(e.peerStatus())
    case "export":
        packet, err := e.exportBlock(*height)
        if err != nil {
            return err
        }
        return rlp.Encode(os.Stdout, packet)
    }
    if len(peers) == 0 && *listen == "" {
        return errors.New("provide a RasterChain --peer or --listen address")
    }
    server, err := startPeers(ctx, e, filepath.Join(root, opening.hash.Hex()), *listen, peers)
    if err != nil {
        return err
    }
    defer server.Stop()
    log.Printf("Node chain=%d genesis=%s head=%d peer=%s listen=%s", openingChainID, e.genesis,
        e.chain.CurrentBlock().Number.Uint64(), server.Self().URLv4(), server.ListenAddr)
    if *endpoint != "" {
        closeRPC, err := startRPC(ctx, e, *endpoint)
        if err != nil {
            return err
        }
        defer closeRPC()
    }
    if cmd == "node" {
        <-ctx.Done()
        return nil
    }
    log.Print("Miner waiting for the opening time and a synchronized peer")
    tick := time.NewTicker(500*time.Millisecond)
    defer tick.Stop()
    for time.Now().Unix() < openingUnix || !e.hasSyncedPeer() {
        select {
        case <-ctx.Done():
            return nil
        case <-tick.C:
        }
    }
    e.miner, err = openGPUMiner(ctx, strings.Split(*gpu, ","), filepath.Join(root, "dataset"), *cutoff)
    if err != nil {
        return err
    }
    defer e.miner.Close()
    return e.mine(ctx, common.HexToAddress(*payout), *pooled)
}

func main() {
    log.SetFlags(log.Ldate | log.Ltime | log.LUTC)
    ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    err := runClient(ctx, os.Args[1:])
    cancel()
    if err != nil && !errors.Is(err, flag.ErrHelp) && !errors.Is(err, context.Canceled) {
        log.Print(err)
        os.Exit(1)
    }
}
