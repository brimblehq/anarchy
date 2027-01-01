package nodescaling

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Config contains references to per-cluster credentials, not provider-account credentials.
type Config struct {
	managed         *credentialSnapshot
	ClusterID       string `json:"clusterId"`
	ProviderAddress string `json:"providerAddress"`
	CAFile          string `json:"caFile"`
	CertificateFile string `json:"certificateFile"`
	KeyFile         string `json:"keyFile"`
}

type credentialSnapshot struct {
	Data     map[string]string
	Checksum string
}

func ReadConfig(path string) (*Config, error) {
	data, err := privateFile(path)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	var config Config
	if err := decoder.Decode(&config); err != nil {
		return nil, fmt.Errorf("invalid autoscaler configuration")
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, fmt.Errorf("autoscaler configuration must be one JSON object")
	}
	if _, err := config.snapshot(config.ClusterID); err != nil {
		return nil, err
	}
	return &config, nil
}

func privateFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open private autoscaler configuration or credential file")
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 || runtime.GOOS == "linux" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("autoscaler files must be bounded regular files private to their owner (0600)")
	}
	data, err := io.ReadAll(io.LimitReader(file, 65537))
	if err != nil || len(data) > 65536 {
		return nil, fmt.Errorf("cannot read private autoscaler file")
	}
	return data, nil
}

func (c *Config) snapshot(clusterID string) (credentialSnapshot, error) {
	if c == nil || c.ClusterID == "" || c.ClusterID != clusterID {
		return credentialSnapshot{}, fmt.Errorf("autoscaler configuration must match the assigned cluster")
	}
	if c.managed != nil {
		return *c.managed, nil
	}
	ca, err := privateFile(c.CAFile)
	if err != nil {
		return credentialSnapshot{}, err
	}
	cert, err := privateFile(c.CertificateFile)
	if err != nil {
		return credentialSnapshot{}, err
	}
	key, err := privateFile(c.KeyFile)
	if err != nil {
		return credentialSnapshot{}, err
	}
	return credentials(c.ProviderAddress, ca, cert, key)
}

func credentials(address string, ca, cert, key []byte) (credentialSnapshot, error) {
	host, port, err := net.SplitHostPort(address)
	portNumber, portError := strconv.Atoi(port)
	if err != nil || host == "" || portError != nil || portNumber < 1 || portNumber > 65535 || strings.ContainsAny(address, " \t\r\n\"\\/") {
		return credentialSnapshot{}, fmt.Errorf("autoscaler provider address must be host:port")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return credentialSnapshot{}, fmt.Errorf("autoscaler CA is invalid")
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil || len(pair.Certificate) == 0 {
		return credentialSnapshot{}, fmt.Errorf("autoscaler mTLS certificate/key are invalid")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || time.Now().Before(leaf.NotBefore) || !time.Now().Before(leaf.NotAfter) {
		return credentialSnapshot{}, fmt.Errorf("autoscaler client certificate is outside its validity period")
	}
	if len(leaf.ExtKeyUsage) > 0 && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageAny) {
		return credentialSnapshot{}, fmt.Errorf("autoscaler certificate must permit client authentication")
	}
	cloud, err := json.Marshal(
		map[string]string{"address": address, "key": "/config/client.key", "cert": "/config/client.crt", "cacert": "/config/ca.crt", "grpc_timeout": "30s"},
	)
	if err != nil {
		return credentialSnapshot{}, err
	}
	data := map[string]string{"cloud-config": string(cloud), "ca.crt": string(ca), "client.crt": string(cert), "client.key": string(key)}
	raw, err := json.Marshal(data)
	if err != nil {
		return credentialSnapshot{}, err
	}
	digest := sha256.Sum256(raw)
	return credentialSnapshot{Data: data, Checksum: hex.EncodeToString(digest[:])}, nil
}
