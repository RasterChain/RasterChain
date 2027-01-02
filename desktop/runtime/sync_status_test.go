package main

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

// Use a disposable genesis database without dialing a peer or opening a GPU.
func TestMiningWaitAndRejoin(t *testing.T) {
	opening, err := readOpening()
	if err != nil { t.Fatal(err) }
	e, err := openArchive(t.TempDir(), opening)
	if err != nil { t.Fatal(err) }
	defer e.shutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status := &miningStatus{ctx: ctx, started: time.Now(), ids: []string{"test"}}
	api := rpc.NewServer()
	defer api.Stop()
	if err := api.RegisterName("xrc", &miningRPC{e, status}); err != nil { t.Fatal(err) }
	client := rpc.DialInProc(api)
	defer client.Close()
	var snapshot miningStatusSnapshot
	if err := client.CallContext(ctx, &snapshot, "xrc_miningStatus"); err != nil || snapshot.Phase != "waiting" || snapshot.HashesPerSecond != nil {
		t.Fatalf("unsynced RPC: %+v, %v", snapshot, err)
	}
	e.activePeers.Store("test", peerProgress{pulling:true,target:100})
	info := (&archiveRPC{e}).Syncing().(map[string]hexutil.Uint64)
	if info["currentBlock"] != 0 || info["highestBlock"] != 100 || e.hasSyncedPeer() { t.Fatal("sync progress") }
	e.synced.Store(1)
	e.peerHeads.Store("test", rasterMatch{rasterTip{0,common.Hash{}},time.Now()})
	if e.hasSyncedPeer() { t.Fatal("wrong hash accepted") }
	e.peerHeads.Store("test", rasterMatch{e.peerStatus().Head,time.Now().Add(-time.Minute)})
	if e.hasSyncedPeer() { t.Fatal("stale peer accepted") }
	ready := make(chan error, 1)
	go func(){ready<-e.waitForMiningPeer(ctx)}()
	select {
	case <-time.After(20*time.Millisecond):
	case <-ready: t.Fatal("started without a current matching peer")
	}
	e.peerHeads.Store("test",rasterMatch{e.peerStatus().Head,time.Now()})
	if err := <-ready; err!=nil { t.Fatal(err) }
	e.peerHeads.Delete("test")
	if e.hasSyncedPeer() { t.Fatal("retained disconnected peer") }
	cancel()
	if e.waitForMiningPeer(ctx)!=context.Canceled {t.Fatal("stop did not end wait")}
}
