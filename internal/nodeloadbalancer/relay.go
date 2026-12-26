package nodeloadbalancer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const routesMethod = "/envoy.service.discovery.v3.AggregatedDiscoveryService/StreamAggregatedResources"

// message is one gRPC message passed on as it is.
type message struct{ data []byte }

// rawCodec moves messages without decoding them, so the agent doesn't need Envoy's protocol definitions.
type rawCodec struct{}

func (rawCodec) Name() string { return "proto" }

func (rawCodec) Marshal(value any) ([]byte, error) {
	m, ok := value.(*message)
	if !ok {
		return nil, fmt.Errorf("unexpected message %T", value)
	}
	return m.data, nil
}

func (rawCodec) Unmarshal(data []byte, value any) error {
	m, ok := value.(*message)
	if !ok {
		return fmt.Errorf("unexpected message %T", value)
	}
	m.data = append([]byte(nil), data...)
	return nil
}

// serveRoutes passes Envoy's route stream from a Unix socket to the cluster service, over the agent's connection and
// with its token. Envoy, which takes connections from outside the machine, never holds that token.
func serveRoutes(path string, upstream *grpc.ClientConn) (*grpc.Server, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("replace the old route socket: %w", err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("open the route socket: %w", err)
	}
	// The directory's group is Envoy's, and so is the socket's.
	if err := os.Chmod(path, 0o660); err != nil {
		_ = listener.Close()
		return nil, err
	}
	server := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}), grpc.UnknownServiceHandler(func(_ any, envoy grpc.ServerStream) error {
		if method, _ := grpc.MethodFromServerStream(envoy); method != routesMethod {
			return status.Error(codes.Unimplemented, "only routes are served here")
		}
		return passStream(envoy, upstream)
	}))
	go func() { _ = server.Serve(listener) }()
	return server, nil
}

func passStream(envoy grpc.ServerStream, upstream *grpc.ClientConn) error {
	ctx, cancel := context.WithCancel(envoy.Context())
	defer cancel()
	heracle, err := upstream.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, routesMethod, grpc.ForceCodec(rawCodec{}))
	if err != nil {
		return err
	}
	go func() {
		for {
			var request message
			// A failed send also ends the receiving side below, with the real reason.
			if envoy.RecvMsg(&request) != nil || heracle.SendMsg(&request) != nil {
				_ = heracle.CloseSend()
				return
			}
		}
	}()
	for {
		var response message
		if err := heracle.RecvMsg(&response); err != nil {
			return err
		}
		if err := envoy.SendMsg(&response); err != nil {
			return err
		}
	}
}
