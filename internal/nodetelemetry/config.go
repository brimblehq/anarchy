// Package nodetelemetry installs in-cluster collectors for authenticated external backends.
package nodetelemetry

import (
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

type Config struct {
	credentialSnapshot map[string]string
	ClusterID          string `json:"clusterId"`
	Tenant             string `json:"tenant"`
	MetricsEndpoint    string `json:"metricsEndpoint"`
	LogsEndpoint       string `json:"logsEndpoint"`
	MetricsTokenFile   string `json:"metricsTokenFile"`
	LogsTokenFile      string `json:"logsTokenFile"`
	CAFile             string `json:"caFile,omitempty"`
}

var identity = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,252}$`)

func ConfigFromPlan(plan *nodepb.InstallPlan) (*Config, error) {
	t := plan.GetTelemetry()
	if t == nil {
		return nil, fmt.Errorf("the assigned telemetry configuration is missing")
	}
	token := regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	if !token.MatchString(t.GetMetricsToken()) || !token.MatchString(t.GetLogsToken()) || t.GetMetricsToken() == t.GetLogsToken() {
		return nil, fmt.Errorf("invalid assigned telemetry credentials")
	}
	c := &Config{
		ClusterID:          plan.GetClusterId(),
		Tenant:             t.GetTenant(),
		MetricsEndpoint:    t.GetMetricsEndpoint(),
		LogsEndpoint:       t.GetLogsEndpoint(),
		credentialSnapshot: map[string]string{"metrics-token": t.GetMetricsToken(), "logs-token": t.GetLogsToken()},
	}
	return c, c.Validate(plan.GetClusterId())
}

func ReadConfig(path string) (*Config, error) {
	data, err := privateFile(path, 65536)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	var config Config
	if err := decoder.Decode(&config); err != nil {
		return nil, fmt.Errorf("invalid observability configuration: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, fmt.Errorf("observability configuration must contain one JSON object")
	}
	if err := config.Validate(config.ClusterID); err != nil {
		return nil, err
	}
	return &config, nil
}

func (c *Config) Validate(clusterID string) error {
	if c == nil {
		return fmt.Errorf("observability endpoints and private credential files are required")
	}
	if c.ClusterID != clusterID || !identity.MatchString(c.ClusterID) || !identity.MatchString(c.Tenant) {
		return fmt.Errorf("observability identity must match the assigned cluster and include its tenant")
	}
	for _, endpoint := range []string{c.MetricsEndpoint, c.LogsEndpoint} {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("telemetry endpoints must be HTTPS URLs without embedded credentials or query strings")
		}
	}
	if c.credentialSnapshot == nil && (c.MetricsTokenFile == "" || c.LogsTokenFile == "") {
		return fmt.Errorf("per-cluster metrics and logs credential files are required")
	}
	return nil
}

func privateFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open private observability file: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit || runtime.GOOS == "linux" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("observability configuration and credentials must be bounded regular files private to their owner (0600)")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, fmt.Errorf("cannot read bounded observability file")
	}
	return data, nil
}

func (c *Config) credentials() (map[string]string, error) {
	if c.credentialSnapshot != nil {
		return c.credentialSnapshot, nil
	}
	values := map[string]string{}
	for key, path := range map[string]string{"metrics-token": c.MetricsTokenFile, "logs-token": c.LogsTokenFile} {
		data, err := privateFile(path, 4096)
		if err != nil {
			return nil, err
		}
		token := strings.TrimSpace(string(data))
		if token == "" || strings.ContainsAny(token, "\r\n") {
			return nil, fmt.Errorf("invalid telemetry credential file")
		}
		values[key] = token
	}
	if c.CAFile != "" {
		data, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read telemetry CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("telemetry CA file contains no certificates")
		}
		values["ca.crt"] = string(data)
	}
	return values, nil
}
