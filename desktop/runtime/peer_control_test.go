package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
)

const testControlEnode = "enode://79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798483ada7726a3c4655da4fbfc0e1108a8fd17b448a68554199c47d08ffb10d4b8@127.0.0.1:30303"

func TestParentPeerCommandValidation(t *testing.T) {
	node, _, err := parseParentPeerCommand("+" + testControlEnode)
	if err != nil || node == nil || node.TCP() != 30303 {
		t.Fatalf("add: %v, %v", node, err)
	}
	for _, command := range []string{"-" + node.ID().String(), "-" + testControlEnode} {
		remove, id, err := parseParentPeerCommand(command)
		if err != nil || remove != nil || id != node.ID() {
			t.Fatalf("remove: %v, %v, %v", remove, id, err)
		}
	}
	for _, command := range []string{
		"", "+", "+" + node.ID().String(), "-" + strings.ToUpper(node.ID().String()),
		"-0x" + node.ID().String(), "-" + strings.Repeat("0", 64), "=" + testControlEnode,
		"+" + strings.Replace(testControlEnode, "127.0.0.1", "localhost", 1),
		"+" + strings.Replace(testControlEnode, ":30303", ":0", 1),
		"+" + testControlEnode + "\r", "+" + testControlEnode + strings.Repeat("a", 256),
	} {
		if _, _, err := parseParentPeerCommand(command); err == nil {
			t.Errorf("accepted malformed command %q", command)
		}
	}
}

func TestParentPipeStopIgnoresCommandBacklog(t *testing.T) {
	first := "+" + testControlEnode
	oversized := strings.Repeat("a", parentPeerCommandBytes+1)
	for name, end := range map[string]string{"EOF": "", "byte": "\x01" + first + "\n"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			commands := make(chan string, 1)
			input := strings.NewReader(oversized + "\n" + first + "\n" + first + "\npartial" + end)
			go readParentPipe(input, cancel, commands)
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("full command queue delayed shutdown")
			}
			if got := <-commands; got != first {
				t.Fatalf("queued command = %q", got)
			}
			if got, ok := <-commands; ok {
				t.Fatalf("accepted command after shutdown: %q", got)
			}
		})
	}
}

func TestPeerControlReadOnlyRPC(t *testing.T) {
	api := rpc.NewServer()
	defer api.Stop()
	client := rpc.DialInProc(api)
	defer client.Close()
	self := strings.Repeat("a", 64)
	var snapshot peerControlStatus
	if err := client.Call(&snapshot, "xrc_peerStatus"); err == nil {
		t.Fatal("peer status available without registration")
	}
	if err := api.RegisterName("xrc", &peerControlRPC{e: new(rasterEngine), port: 30303, self: self}); err != nil {
		t.Fatal(err)
	}
	if err := client.Call(&snapshot, "xrc_peerStatus"); err != nil {
		t.Fatal(err)
	}
	if !snapshot.Listening || snapshot.Port != 30303 || snapshot.SelfID != self || snapshot.Peers == nil || len(snapshot.Peers) != 0 {
		t.Fatalf("unexpected status: %+v", snapshot)
	}
	for _, method := range []string{"xrc_addPeer", "xrc_removePeer"} {
		if err := client.Call(nil, method, testControlEnode); err == nil {
			t.Fatalf("unexpected peer mutation method %s", method)
		}
	}
}
