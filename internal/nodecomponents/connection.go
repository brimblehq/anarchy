package nodecomponents

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
)

type bearerToken string

func (t bearerToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(t)}, nil
}
func (bearerToken) RequireTransportSecurity() bool { return true }

func ReadToken(path string) (string, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !before.Mode().IsRegular() {
		return "", fmt.Errorf("node token must not be a symlink or special file")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open node token file: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(before, info) || !tokenOwner(info) || !info.Mode().IsRegular() || (runtime.GOOS == "linux" && info.Mode().Perm()&0o077 != 0) {
		return "", fmt.Errorf("node token must be a regular file private to its owner (0600)")
	}
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if len(data) > 4096 || len(token) < 32 || strings.ContainsAny(token, "\r\n\t ") {
		return "", fmt.Errorf("node token file contains an invalid token")
	}
	return token, nil
}

// Connect always uses TLS and keeps the node token out of command-line arguments.
func Connect(address, token, caFile string) (*grpc.ClientConn, error) {
	return connect(address, bearerToken(token), caFile)
}

func connect(address string, token credentials.PerRPCCredentials, caFile string) (*grpc.ClientConn, error) {
	host, port, splitErr := net.SplitHostPort(address)
	number, portErr := strconv.Atoi(port)
	if splitErr != nil || portErr != nil || host == "" || strings.ContainsAny(host, "/?#") || number < 1 || number > 65535 {
		return nil, fmt.Errorf("node API address must be host:port")
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		data, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read node API CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("node API CA file contains no certificates")
		}
		config.RootCAs = pool
	}
	return grpc.NewClient(
		address,
		grpc.WithTransportCredentials(credentials.NewTLS(config)),
		grpc.WithPerRPCCredentials(token),
		grpc.WithConnectParams(
			grpc.ConnectParams{
				Backoff:           backoff.Config{BaseDelay: time.Second, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 30 * time.Second},
				MinConnectTimeout: 5 * time.Second,
			},
		),
	)
}
