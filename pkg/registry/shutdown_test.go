// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 BoanLab @ Dankook University

package registry_test

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	pb "github.com/boanlab/OutRelay/lib/control/v1"
	"github.com/boanlab/OutRelay/pkg/registry"
	"github.com/boanlab/OutRelay/pkg/registry/store"
)

// A relay keeps its registry Watch stream open for its whole lifetime, so
// grpc.Server.GracefulStop would otherwise wait on it forever (in the
// testbed: until systemd's stop timeout SIGKILLed the controller, 90 s
// after SIGTERM). Server.Close must end every open Watch so the graceful
// stop completes promptly and the relay sees a clean stream error.
func TestCloseEndsOpenWatchSoGracefulStopReturns(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := registry.New(st, nil)
	gs := grpc.NewServer()
	pb.RegisterRegistryServer(gs, srv)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)

	cc, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	stream, err := pb.NewRegistryClient(cc).Watch(ctx, &pb.WatchRequest{Tenant: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	// Registry Watch sends nothing until an event; give the handler a
	// moment to register itself before we shut down.
	time.Sleep(200 * time.Millisecond)

	srv.Close()
	stopped := make(chan struct{})
	go func() { gs.GracefulStop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("GracefulStop still blocked 3s after Server.Close with a Watch open")
	}
	if _, err := stream.Recv(); err == nil {
		t.Fatal("watch stream still delivering after Close")
	}
}
