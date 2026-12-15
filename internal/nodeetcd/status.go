package nodeetcd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const (
	Etcdctl       = "/usr/local/bin/brimble-etcdctl"
	LocalEndpoint = "https://127.0.0.1:2379"
	MetricsURL    = "http://127.0.0.1:2381/metrics"
)

func TLSArgs(path func(string) string) []string {
	return []string{
		"--cacert=" + path("/var/lib/rancher/k3s/server/tls/etcd/server-ca.crt"),
		"--cert=" + path("/var/lib/rancher/k3s/server/tls/etcd/client.crt"),
		"--key=" + path("/var/lib/rancher/k3s/server/tls/etcd/client.key"),
	}
}

func ParseStatus(data []byte) (*nodepb.EtcdStorage, error) {
	var endpoints []struct {
		Status struct {
			Header struct {
				MemberID uint64 `json:"member_id"`
			} `json:"header"`
			Leader      uint64 `json:"leader"`
			DBSize      int64  `json:"dbSize"`
			DBSizeInUse int64  `json:"dbSizeInUse"`
		} `json:"Status"`
	}
	if err := json.Unmarshal(data, &endpoints); err != nil {
		return nil, fmt.Errorf("read etcd status: %w", err)
	}
	if len(endpoints) != 1 {
		return nil, fmt.Errorf("etcd status listed %d endpoints, want only this member", len(endpoints))
	}
	status := endpoints[0].Status
	if status.Header.MemberID == 0 || status.DBSize <= 0 || status.DBSizeInUse < 0 || status.DBSizeInUse > status.DBSize {
		return nil, errors.New("etcd status is incomplete")
	}
	return &nodepb.EtcdStorage{
		MemberId: strconv.FormatUint(status.Header.MemberID, 16), Leader: status.Leader == status.Header.MemberID,
		DbSizeBytes: status.DBSize, DbSizeInUseBytes: status.DBSizeInUse,
	}, nil
}

func AllHealthy(data []byte) (bool, error) {
	var endpoints []struct {
		Endpoint string `json:"endpoint"`
		Health   bool   `json:"health"`
	}
	if err := json.Unmarshal(data, &endpoints); err != nil {
		return false, fmt.Errorf("read etcd health: %w", err)
	}
	if len(endpoints) == 0 {
		return false, nil
	}
	for _, endpoint := range endpoints {
		if !endpoint.Health {
			return false, nil
		}
	}
	return true, nil
}

func Quota(ctx context.Context, client *http.Client) int64 {
	if client == nil {
		client = http.DefaultClient
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, MetricsURL, nil)
	if err != nil {
		return 0
	}
	response, err := client.Do(request)
	if err != nil {
		return 0
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return 0
	}
	return parseQuota(io.LimitReader(response.Body, 8<<20))
}

func parseQuota(metrics io.Reader) int64 {
	scanner := bufio.NewScanner(metrics)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.HasPrefix(line, []byte("etcd_server_quota_backend_bytes ")) {
			continue
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(string(line[len("etcd_server_quota_backend_bytes "):])), 64)
		if err != nil || value <= 0 || value > 1<<50 {
			return 0
		}
		return int64(value)
	}
	return 0
}
