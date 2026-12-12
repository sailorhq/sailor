// sailor
// Copyright (C) 2025 SailorHQ and Ashish Shekar (codekidX)

// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.

// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

// Package signaltest serves fake plugs over real gRPC.
//
// No harness for this existed before, which is why the plug boundary is where
// this system's worst bug lived: the k8s plug returns Ack.Ok=true when its
// client is nil, and the test asserting that behaviour passed for the same
// reason the bug survived — nothing could reproduce "acked ok but wrote
// nothing" without a plug you could instrument.
//
// # Real listeners, not an injected interface
//
// Each fake is served over an actual gRPC server on 127.0.0.1:0, and Serve
// returns the port the OS picked. PlugManager dials "localhost:"+port exactly
// as it does in production, so the code under test is the production dial
// path: the connection, the codec, the status codes, the Unimplemented reply
// for an unregistered method.
//
// That last one is load-bearing. Capability negotiation is built entirely on
// codes.Unimplemented, which a hand-written mock cannot produce without
// faking the very thing being tested. A fake served over real gRPC produces
// it the same way a real legacy plug does — by not having the method.
//
// It also means no production seam. An injected Dialer would be a hole in the
// production type that exists only for tests, and the only thing it would buy
// is avoiding a loopback connection that costs microseconds.
package signaltest

import (
	"context"
	"net"
	"testing"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FakeRx is a plug whose every behaviour is a function field, matching the
// house MockSail style.
//
// A nil field means the plug does not implement that RPC, and the server
// answers codes.Unimplemented — which is exactly what a protocol-1 plug does.
// So the zero FakeRx is a legacy plug, with no configuration required and no
// way to accidentally give it capabilities it should not have.
type FakeRx struct {
	plugrpc.UnimplementedRxServer

	OnBoot           func(context.Context, *plugrpc.BootRequest) (*plugrpc.AckResponse, error)
	OnProjectCreate  func(context.Context, *plugrpc.ProjectCreateRequest) (*plugrpc.AckResponse, error)
	OnResourceCreate func(context.Context, *plugrpc.ResourceCreateRequest) (*plugrpc.AckResponse, error)
	OnDeployCreate   func(context.Context, *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error)
	OnDeploy         func(context.Context, *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error)
	OnAdmission      func(context.Context, *plugrpc.AdmissionRequest) (*plugrpc.AdmissionResponse, error)

	GetCapabilities       func(context.Context, *plugrpc.CapabilitiesRequest) (*plugrpc.CapabilitiesResponse, error)
	DoDeployPlan          func(context.Context, *plugrpc.DeployRequest) (*plugrpc.DeployPlanResponse, error)
	DoObserve             func(context.Context, *plugrpc.ObserveRequest) (*plugrpc.ObserveResponse, error)
	ListTargets           func(context.Context, *plugrpc.TargetsRequest) (*plugrpc.TargetsResponse, error)
	ListExpectedConsumers func(context.Context, *plugrpc.TargetsRequest) (*plugrpc.ExpectedConsumersResponse, error)

	// Target, when set, is the state this plug writes to and reads back. It
	// is what makes "acked ok but wrote nothing" reproducible rather than
	// hypothetical.
	Target *FakeTarget
}

func unimplemented(method string) error {
	return status.Errorf(codes.Unimplemented, "FakeRx does not implement %s", method)
}

func (f *FakeRx) OnBootSignal(ctx context.Context, r *plugrpc.BootRequest) (*plugrpc.AckResponse, error) {
	if f.OnBoot == nil {
		// Booting is the one signal with a default: a plug that does not
		// override it boots cleanly, because almost every test is about
		// something that happens after boot.
		return &plugrpc.AckResponse{Ok: true}, nil
	}
	return f.OnBoot(ctx, r)
}

func (f *FakeRx) OnProjectCreateSignal(ctx context.Context, r *plugrpc.ProjectCreateRequest) (*plugrpc.AckResponse, error) {
	if f.OnProjectCreate == nil {
		return nil, unimplemented("OnProjectCreateSignal")
	}
	return f.OnProjectCreate(ctx, r)
}

func (f *FakeRx) OnResourceCreateSignal(ctx context.Context, r *plugrpc.ResourceCreateRequest) (*plugrpc.AckResponse, error) {
	if f.OnResourceCreate == nil {
		return nil, unimplemented("OnResourceCreateSignal")
	}
	return f.OnResourceCreate(ctx, r)
}

func (f *FakeRx) OnDeployCreateSignal(ctx context.Context, r *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
	if f.OnDeployCreate == nil {
		return nil, unimplemented("OnDeployCreateSignal")
	}
	return f.OnDeployCreate(ctx, r)
}

func (f *FakeRx) OnDeploySignal(ctx context.Context, r *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
	if f.OnDeploy == nil {
		return nil, unimplemented("OnDeploySignal")
	}
	return f.OnDeploy(ctx, r)
}

func (f *FakeRx) OnAdmissionSignal(ctx context.Context, r *plugrpc.AdmissionRequest) (*plugrpc.AdmissionResponse, error) {
	if f.OnAdmission == nil {
		return nil, unimplemented("OnAdmissionSignal")
	}
	return f.OnAdmission(ctx, r)
}

func (f *FakeRx) Capabilities(ctx context.Context, r *plugrpc.CapabilitiesRequest) (*plugrpc.CapabilitiesResponse, error) {
	if f.GetCapabilities == nil {
		// The default IS the legacy plug. Negotiation reads this exactly as
		// it reads a real v1 plug that has never heard of the method.
		return nil, unimplemented("Capabilities")
	}
	return f.GetCapabilities(ctx, r)
}

func (f *FakeRx) OnDeployPlan(ctx context.Context, r *plugrpc.DeployRequest) (*plugrpc.DeployPlanResponse, error) {
	if f.DoDeployPlan == nil {
		return nil, unimplemented("OnDeployPlan")
	}
	return f.DoDeployPlan(ctx, r)
}

func (f *FakeRx) Observe(ctx context.Context, r *plugrpc.ObserveRequest) (*plugrpc.ObserveResponse, error) {
	if f.DoObserve == nil {
		return nil, unimplemented("Observe")
	}
	return f.DoObserve(ctx, r)
}

func (f *FakeRx) Targets(ctx context.Context, r *plugrpc.TargetsRequest) (*plugrpc.TargetsResponse, error) {
	if f.ListTargets == nil {
		return nil, unimplemented("Targets")
	}
	return f.ListTargets(ctx, r)
}

func (f *FakeRx) ExpectedConsumers(ctx context.Context, r *plugrpc.TargetsRequest) (*plugrpc.ExpectedConsumersResponse, error) {
	if f.ListExpectedConsumers == nil {
		return nil, unimplemented("ExpectedConsumers")
	}
	return f.ListExpectedConsumers(ctx, r)
}

// Serve starts rx on an ephemeral loopback port and returns that port as a
// string, ready to drop into RxSetting.Port.
//
// The server is stopped when the test ends.
func Serve(t *testing.T, rx *FakeRx) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for fake plug: %v", err)
	}

	// The same panic recovery the plug SDK installs on every real plug.
	//
	// It matters more here than it does in production, and for a reason worth
	// stating: a real plug is a separate process, so its panic kills the plug
	// and Sailor merely loses a peer. A fake runs inside the test binary, so
	// an unrecovered panic in a handler would take the test process down —
	// including the assertions about how Sailor copes. Without this, "Sailor
	// survives a panicking plug" is untestable in-process, which is exactly
	// the sort of gap that leaves a failure mode unexamined.
	srv := grpc.NewServer(grpc.UnaryInterceptor(recoverUnary))
	plugrpc.RegisterRxServer(srv, rx)

	go func() {
		// Serve returns when Stop is called; that is not a failure.
		_ = srv.Serve(lis)
	}()

	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})

	_, port, err := net.SplitHostPort(lis.Addr().String())
	if err != nil {
		t.Fatalf("parsing fake plug address %q: %v", lis.Addr(), err)
	}
	return port
}

// DeadPort returns a port with nothing listening on it, for testing an
// unreachable plug.
//
// It binds, reads the port, then closes — so the port was genuinely free and
// is now genuinely unused, rather than being a number somebody hoped was
// unoccupied.
func DeadPort(t *testing.T) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a dead port: %v", err)
	}
	_, port, err := net.SplitHostPort(lis.Addr().String())
	if err != nil {
		t.Fatalf("parsing address %q: %v", lis.Addr(), err)
	}
	if err := lis.Close(); err != nil {
		t.Fatalf("closing reserved port: %v", err)
	}
	return port
}

// recoverUnary mirrors plug/sdk's RecoveryInterceptor: a panicking handler
// becomes codes.Internal rather than a dead process.
func recoverUnary(
	ctx context.Context, req any,
	info *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			resp = nil
			err = status.Errorf(codes.Internal, "plug panicked handling %s: %v",
				info.FullMethod, r)
		}
	}()
	return handler(ctx, req)
}
