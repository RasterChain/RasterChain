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
    "regexp"
    "strconv"
    "strings"
    "syscall"
    "time"

    "github.com/ethereum/go-ethereum/common"
    "github.com/ethereum/go-ethereum/rlp"
)

const clientVersion = "1.0.7"
const missingPeerValue = "--peer requires a RasterChain enode. In PowerShell, set $peer before using it"

var miningUUID = regexp.MustCompile(`^GPU-[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

type peerList struct {
    values []string
    err    error
}

func (p *peerList) String() string { return strings.Join(p.values, ",") }
func (p *peerList) Set(raw string) error {
    if strings.TrimSpace(raw) == "" || strings.HasPrefix(raw, "-") {
        p.err = errors.New(missingPeerValue)
        return p.err
    }
    if len(p.values) >= 8 {
        p.err = errors.New("use at most eight --peer options")
        return p.err
    }
    p.values = append(p.values, raw)
    return nil
}

func miningGPUList(raw string) ([]string, error) {
    if strings.TrimSpace(raw) == "" || strings.HasPrefix(raw, "-") {
        return nil, errors.New("mine requires --gpu with an NVIDIA GPU UUID")
    }
    ids := strings.Split(raw, ",")
    seen := make(map[string]bool)
    for i, id := range ids {
        if !miningUUID.MatchString(id) {
            return nil, fmt.Errorf("--gpu entry %d must be a full NVIDIA GPU UUID with the GPU- prefix", i+1)
        }
        key := strings.ToLower(id)
        if key == "gpu-00000000-0000-0000-0000-000000000000" {
            return nil, fmt.Errorf("--gpu entry %d must be a nonzero NVIDIA GPU UUID", i+1)
        }
        if seen[key] {
            return nil, fmt.Errorf("--gpu entry %d duplicates an earlier NVIDIA GPU UUID", i+1)
        }
        seen[key] = true
    }
    return ids, nil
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
    if len(args) == 1 && (args[0] == "--version" || args[0] == "version") {
        _, err := fmt.Fprintln(os.Stdout, "RasterChain v"+clientVersion)
        return err
    }
    if len(args) == 0 {
        return errors.New("choose status, node, mine, import or export")
    }
    cmd := args[0]
    switch cmd {
    case "status", "node", "mine", "import", "export":
    default:
        return errors.New("unknown command. Choose status, node, mine, import or export")
    }
    flags := flag.NewFlagSet("RasterChain "+cmd, flag.ContinueOnError)
    flags.SetOutput(io.Discard)
    supervised := flags.Bool("parent-pipe", false, "stop the child node when the desktop control pipe closes")
    var peers peerList
    flags.Var(&peers, "peer", "explicit RasterChain enode (repeat for more peers)")
    listen := flags.String("listen", "", "local IP:port for incoming RasterChain peers")
    endpoint := flags.String("rpc", "", "loopback IP:port for wallet RPC")
    activity := flags.String("index-rpc", "", "separate loopback endpoint for archive indexing")
    dir := flags.String("datadir", "", "dedicated archive directory")
    height := flags.Uint64("height", 0, "canonical height to export")
    gpu := flags.String("gpu", "", "comma-separated NVIDIA GPU UUIDs")
    payout := flags.String("beneficiary", "", "public XRC payout address")
    pooled := flags.Bool("pool", true, "share eligible work through RasterPool (use --solo for solo mining)")
    solo := flags.Bool("solo", false, "mine solo and keep the strong reward on your winning blocks")
    cutoff := flags.String("cutoff", "84", "device temperature cutoff in Celsius, maximum 84")
    var reportMining bool
    if cmd == "mine" {
        flags.BoolVar(&reportMining, "report-mining", false, "send per-minute attempts, mode and strong result statistics with a random session ID to explorer.rasterchain.org (server sees your IP)")
    }
    if err := flags.Parse(args[1:]); err != nil {
        if errors.Is(err, flag.ErrHelp) {
            flags.SetOutput(os.Stderr)
            flags.Usage()
            return err
        }
        if peers.err != nil {
            return peers.err
        }
        if name, ok := strings.CutPrefix(err.Error(), "flag needs an argument: -"); ok && flags.Lookup(name) != nil {
            if name == "peer" {
                return errors.New(missingPeerValue)
            }
            return fmt.Errorf("--%s requires a value", name)
        }
        return errors.New("invalid command options. Use --help for the available options")
    }
    var peerCommands <-chan string
    var cancelParent context.CancelFunc
    if *supervised {
        if cmd != "node" && cmd != "mine" {
            return errors.New("--parent-pipe requires node or mine")
        }
        info, err := os.Stdin.Stat()
        if err != nil || info.Mode()&(os.ModeNamedPipe|os.ModeSocket) == 0 {
            return errors.New("missing desktop control pipe")
        }
        child, cancel := context.WithCancel(ctx)
        defer cancel()
        cancelParent = cancel
        ctx = child
        commands := make(chan string, parentPeerCommandQueue)
        go readParentPipe(os.Stdin, cancel, commands)
        peerCommands = commands
    }
    if cmd == "mine" && strings.HasPrefix(*payout, "-") {
        return errors.New("--beneficiary requires a public XRC receiving address")
    }
    if cmd == "mine" && strings.HasPrefix(*gpu, "-") {
        return errors.New("--gpu requires a full NVIDIA GPU UUID")
    }
    if flags.NArg() != 0 {
        return errors.New("unexpected positional arguments. Provide values using the named options")
    }
    var miningOption, poolSet, soloSet bool
    flags.Visit(func(option *flag.Flag) {
        switch option.Name {
        case "beneficiary", "gpu", "pool", "solo", "cutoff":
            miningOption = true
        }
        poolSet = poolSet || option.Name == "pool"
        soloSet = soloSet || option.Name == "solo"
    })
    if cmd != "mine" && miningOption {
        return errors.New("--beneficiary, --gpu, --pool, --solo and --cutoff require the mine command")
    }
    if poolSet && soloSet {
        return errors.New("choose only one mining mode flag: --pool or --solo")
    }
    if soloSet {
        *pooled = !*solo
    }
    var gpuIDs []string
    var payoutAddress common.Address
    var cutoffC int64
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
        if strings.TrimSpace(*payout) == "" {
            return errors.New("mine requires --beneficiary with a public XRC receiving address")
        }
        if !common.IsHexAddress(*payout) {
            return errors.New("--beneficiary must be a public XRC receiving address with 40 hexadecimal digits")
        }
        payoutAddress = common.HexToAddress(*payout)
        if !rewardOwner(payoutAddress) {
            return errors.New("--beneficiary must use a nonzero, non-reserved XRC receiving address")
        }
        gpuIDs, err = miningGPUList(*gpu)
        if err != nil {
            return err
        }
        cutoffC, err = strconv.ParseInt(*cutoff, 0, strconv.IntSize)
        if err != nil || cutoffC < 2 || cutoffC > 84 {
            return errors.New("--cutoff must be a whole number from 2 to 84 Celsius")
        }
    }
    if *dir == "" {
        return errors.New("provide --datadir for the node archive")
    }
    if *activity != "" && cmd != "node" {
        return errors.New("--index-rpc requires the node command")
    }
    if (cmd == "node" || cmd == "mine") && len(peers.values) == 0 && *listen == "" {
        return errors.New("provide a RasterChain --peer or --listen address")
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
    peerCtx, cancelPeers := context.WithCancel(ctx)
    server, err := startPeers(peerCtx, e, filepath.Join(root, opening.hash.Hex()), *listen, peers.values)
    if err != nil {
        cancelPeers()
        return err
    }
    defer server.Stop()
    defer cancelPeers()
    var peerControl *peerControlRPC
    if *supervised {
        // Cancel before stopping the peer server, including on a startup error.
        defer cancelParent()
        peerControl = newPeerControlRPC(e, server)
        go applyParentPeerCommands(ctx, peerCommands, e.book)
    }
    if *activity != "" {
        closeIndex, err := startActivityRPC(e, *activity)
        if err != nil {
            return err
        }
        defer closeIndex()
        log.Printf("Archive indexing RPC listening on %s", *activity)
    }
    log.Printf("Node chain=%d genesis=%s head=%d peer=%s listen=%s", openingChainID, e.genesis,
        e.chain.CurrentBlock().Number.Uint64(), server.Self().URLv4(), server.ListenAddr)
    var display *miningStatus
    if *endpoint != "" {
        if cmd == "mine" && *supervised {
            display = newMiningStatus(ctx, gpuIDs)
            defer display.close()
        }
        closeRPC, err := startRPC(ctx, e, *endpoint, display, peerControl)
        if err != nil {
            return err
        }
        defer closeRPC()
        log.Print("Local RPC ready")
    }
    if cmd == "node" {
        <-ctx.Done()
        return nil
    }
    if *pooled {
        log.Print("Mining reward mode: RasterPool (shared strong rewards). Use --solo to mine solo.")
    } else {
        log.Print("Mining reward mode: Solo")
    }
    if e.waitForMiningPeer(ctx) != nil {
        return nil
    }
    if display != nil {
        display.stopWaiting()
    }
    log.Print("Preparing GPU dataset")
    e.miner, err = openGPUMiner(ctx, gpuIDs, filepath.Join(root, "dataset"), int(cutoffC))
    if err != nil {
        return err
    }
    defer e.miner.Close()
    if display != nil {
        display.attach(e.miner)
    }
    if err := e.mine(ctx, payoutAddress, *pooled, reportMining); err != context.Canceled {
        return err
    }
    return nil
}

func main() {
    log.SetFlags(log.Ldate | log.Ltime | log.LUTC)
    ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    err := runClient(ctx, os.Args[1:])
    cancel()
    if err != nil && !errors.Is(err, flag.ErrHelp) {
        log.Print(err)
        os.Exit(1)
    }
}
