package main

import (
    "context"
    "errors"
    "math/big"
    "net"
    "net/http"
    "net/netip"
    "slices"
    "time"

    "github.com/ethereum/go-ethereum/common"
    "github.com/ethereum/go-ethereum/common/hexutil"
    "github.com/ethereum/go-ethereum/core/rawdb"
    "github.com/ethereum/go-ethereum/rpc"
    "golang.org/x/net/netutil"
)

// This endpoint is for the local indexer only. Its methods are deliberately
// absent from the wallet endpoint and an ordinary node has no index listener.
type activityRPC struct {
    e *rasterEngine
    slot chan struct{}
}

type accountDelta struct {
    Address common.Address `json:"address"`
    Before string `json:"beforeWei"`
    After string `json:"afterWei"`
}

type workContribution struct {
    ID common.Hash `json:"id"`
    Owner common.Address `json:"owner"`
    Pooled bool `json:"pooled"`
    JobHeight uint64 `json:"jobHeight"`
    Late bool `json:"late"`
    Weight string `json:"weight"`
}

type blockActivity struct {
    Number hexutil.Uint64 `json:"number"`
    Hash common.Hash `json:"hash"`
    Parent common.Hash `json:"parentHash"`
    Miner common.Address `json:"miner"`
    Pooled bool `json:"pooled"`
    StrongWeight string `json:"strongWeight"`
    Proofs []workContribution `json:"proofs"`
    Credits []nativeCredit `json:"credits"`
    Balances []accountDelta `json:"balances"`
    Calls []internalCall `json:"calls"`
    Issued string `json:"issuedWei"`
    Burned string `json:"burnedWei"`
    Escrow string `json:"escrowWei"`
}

func (a *activityRPC) GetHead() map[string]any {
    h := a.e.chain.CurrentBlock()
    return map[string]any{"number":hexutil.Uint64(h.Number.Uint64()),"hash":h.Hash(),
        "genesis":a.e.genesis,"chainId":openingChainID}
}

func (a *activityRPC) GetBlockActivity(ctx context.Context, number hexutil.Uint64, expected common.Hash) (*blockActivity,error) {
    select {
    case a.slot <- struct{}{}:
        defer func(){ <-a.slot }()
    case <-ctx.Done():
        return nil, ctx.Err()
    }
    height := uint64(number)
    e := a.e
    b := e.chain.GetBlockByNumber(height)
    if b == nil || b.Hash() != expected {
        return nil, errStaleWork
    }
    result := &blockActivity{Number:number, Hash:expected, Parent:b.ParentHash(), Miner:b.Coinbase(),
        StrongWeight:"0",Proofs:[]workContribution{},
        Credits:[]nativeCredit{}, Balances:[]accountDelta{}, Calls:[]internalCall{}, Issued:"0",Burned:"0",Escrow:"0"}
    if height == 0 {
        if expected != e.genesis { return nil, errOpeningIdentity }
        return result,nil
    }
    parent := e.chain.GetHeader(b.ParentHash(), height-1)
    if parent == nil || len(b.Extra()) != 32 { return nil,errInvalidBlock }
    evidence,err:=e.evidence(b.Header())
    if err!=nil {return nil,err}
    terms,err:=e.work(parent)
    if err!=nil {return nil,err}
    if b.Difficulty().Cmp(terms.score(len(evidence.Weak)))!=0 {return nil,errInvalidBlock}
    result.StrongWeight=terms.weight.String()
    proofs,err:=e.contributions(parent,terms,evidence)
    if err!=nil {return nil,err}
    for _,proof:=range proofs {
        result.Proofs=append(result.Proofs,workContribution{proof.ID,proof.Owner,proof.Pooled,
            proof.Height,proof.Height<height,proof.Weight.String()})
    }
    before,err := e.chain.StateAt(parent.Root)
    if err != nil { return nil,err }
    after,err := e.chain.StateAt(b.Root())
    if err != nil { return nil,err }
    credits, owners, err := e.nativeActivity(b)
    if err != nil { return nil,err }
    result.Credits = credits
    result.Pooled = b.Extra()[0] == 1
    owners = append(owners,b.Coinbase(),rewardBook)
    if len(b.Transactions()) > 0 {
        calls, touched, err := e.replayActivity(ctx,b)
        if err != nil { return nil,err }
        result.Calls = append(result.Calls,calls...)
        owners = append(owners,touched...)
    }
    slices.SortFunc(owners,func(x,y common.Address)int{return x.Cmp(y)})
    delta := new(big.Int)
    for _, address := range slices.Compact(owners) {
        if ctx.Err()!=nil {return nil,ctx.Err()}
        old := before.GetBalance(address).ToBig()
        current := after.GetBalance(address).ToBig()
        if current.Cmp(old) != 0 {
            result.Balances = append(result.Balances,accountDelta{address,old.String(),current.String()})
            delta.Add(delta,new(big.Int).Sub(current,old))
        }
    }
    priorReserve := (rewardLedger{before}).get("escrow").Big()
    reserve := (rewardLedger{after}).get("escrow").Big()
    if err := errors.Join(before.Error(),after.Error()); err != nil { return nil,err }
    issued := rewardUint(rewardStrong+rewardWeak+rewardFounder)
    burned := new(big.Int).Mul(b.BaseFee(),rewardUint(b.GasUsed()))
    delta.Add(delta,reserve).Sub(delta,priorReserve).Add(delta,burned)
    if delta.Cmp(issued)!=0 {return nil,errors.New("account changes do not reconcile with issuance and fees")}
    result.Issued, result.Burned, result.Escrow = issued.String(),burned.String(),reserve.String()
    if e.chain.GetCanonicalHash(height)!=expected {return nil,errStaleWork}
    return result,nil
}

type forkHeader struct {
    Hash common.Hash `json:"hash"`
    Parent common.Hash `json:"parentHash"`
    Miner common.Address `json:"miner"`
    Timestamp hexutil.Uint64 `json:"timestamp"`
    Canonical bool `json:"canonical"`
}

func (a *activityRPC) GetBlockForks(number hexutil.Uint64) (map[string]any,error) {
    n:=uint64(number)
    chain:=a.e.chain
    canonical:=chain.GetCanonicalHash(n)
    if canonical==(common.Hash{}) {return nil,errStaleWork}
    hashes:=rawdb.ReadAllHashes(a.e.db,n)
    if len(hashes)>256 {return nil,errors.New("too many archived branches at this height")}
    headers:=[]forkHeader{}
    for _,h:= range hashes {
        header:=chain.GetHeader(h,n)
        if header==nil || !chain.HasBlock(h,n) {continue}
        headers=append(headers,forkHeader{h,header.ParentHash,header.Coinbase,hexutil.Uint64(header.Time),h==canonical})
    }
    if chain.GetCanonicalHash(n)!=canonical {return nil,errStaleWork}
    return map[string]any{"number":number,"canonicalHash":canonical,"headers":headers},nil
}

func startActivityRPC(e *rasterEngine,address string) (func(),error) {
    addr,err:=netip.ParseAddrPort(address)
    if err!=nil || !addr.Addr().IsLoopback() || addr.Addr().Zone()!="" || addr.Port()==0 {
        return nil,errors.New("indexer RPC requires a literal loopback IP and port")
    }
    api:=rpc.NewServer()
    api.SetHTTPBodyLimit(4096)
    api.SetBatchLimits(1,8<<20)
    if err:=api.RegisterName("xrc",&activityRPC{e,make(chan struct{},1)});err!=nil{return nil,err}
    ln,err:=net.ListenTCP("tcp",net.TCPAddrFromAddrPort(addr))
    if err!=nil{return nil,err}
    server:=&http.Server{ReadHeaderTimeout:3*time.Second,ReadTimeout:5*time.Second,
        WriteTimeout:30*time.Second,IdleTimeout:15*time.Second,MaxHeaderBytes:8192,
        Handler:http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
            if r.Method!=http.MethodPost || r.RequestURI!="/" || r.Host!=addr.String() || len(r.Header.Values("Origin"))!=0 {
                http.Error(w,"local requests only",http.StatusForbidden)
                return
            }
            ctx,cancel:=context.WithTimeout(r.Context(),20*time.Second)
            defer cancel()
            api.ServeHTTP(w,r.WithContext(ctx))
        })}
    go server.Serve(netutil.LimitListener(ln,4))
    return func(){_ = server.Shutdown(context.Background());api.Stop()},nil
}
