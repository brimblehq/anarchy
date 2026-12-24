package nodegate

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"time"
)

const (
	// Address is loopback only: the API server on the same machine is the one caller.
	Address = "127.0.0.1:10445"

	dir               = "/var/lib/rancher/k3s/server/brimble-gate"
	AuthorizationPath = dir + "/authorization.json"
	WebhookPath       = dir + "/webhook.json"
	CertificatePath   = dir + "/tls.crt"
	KeyPath           = dir + "/tls.key"
	// ServerConfigPath adds one API server flag next to k3s's main config file, which stays as installed.
	ServerConfigPath = "/etc/rancher/k3s/config.yaml.d/50-brimble-gate.yaml"
	UnitPath         = "/etc/systemd/system/brimble-gate.service"
	// ServerUnitPath starts the gate whenever k3s starts.
	ServerUnitPath = "/etc/systemd/system/k3s.service.d/50-brimble-gate.conf"

	lifetime = 10 * 365 * 24 * time.Hour
	renewal  = 365 * 24 * time.Hour
)

func render(value any) []byte {
	data, _ := json.MarshalIndent(value, "", "  ")
	return data
}

// Authorization is the API server's authorizer chain: the gate, then Kubernetes' own two. The gate only ever says
// "denied"; it never grants anything.
func Authorization() []byte {
	conditions := []map[string]string{}
	for _, expression := range Conditions() {
		conditions = append(conditions, map[string]string{"expression": expression})
	}
	return render(map[string]any{
		"apiVersion": "apiserver.config.k8s.io/v1",
		"kind":       "AuthorizationConfiguration",
		"authorizers": []any{
			map[string]any{"type": "Webhook", "name": "brimble-gate", "webhook": map[string]any{
				"timeout":                    "3s",
				"authorizedTTL":              "30s",
				"unauthorizedTTL":            "30s",
				"subjectAccessReviewVersion": "v1",
				"matchConditionSubjectAccessReviewVersion": "v1",
				"failurePolicy":   "Deny",
				"connectionInfo":  map[string]string{"type": "KubeConfigFile", "kubeConfigFile": WebhookPath},
				"matchConditions": conditions,
			}},
			map[string]string{"type": "Node", "name": "node"},
			map[string]string{"type": "RBAC", "name": "rbac"},
		},
	})
}

// Webhook tells the API server where the gate listens and which certificate to expect.
func Webhook() []byte {
	return render(map[string]any{
		"apiVersion": "v1", "kind": "Config", "current-context": "gate",
		"clusters": []any{map[string]any{"name": "gate", "cluster": map[string]string{
			"server": "https://" + Address + "/authorize", "certificate-authority": CertificatePath,
		}}},
		"contexts": []any{map[string]any{"name": "gate", "context": map[string]string{"cluster": "gate", "user": "apiserver"}}},
		"users":    []any{map[string]any{"name": "apiserver", "user": map[string]string{}}},
	})
}

// ServerConfig appends to k3s's API server flags ("+") instead of replacing them. JSON is valid YAML.
func ServerConfig() []byte {
	return render(map[string]any{"kube-apiserver-arg+": []string{"authorization-config=" + AuthorizationPath}})
}

func Unit() []byte {
	return []byte(`[Unit]
Description=Brimble deny gate for the Kubernetes API
[Service]
ExecStart=/usr/local/bin/brimble node gate
Restart=always
RestartSec=1s
CapabilityBoundingSet=
NoNewPrivileges=yes
PrivateDevices=yes
PrivateTmp=yes
ProtectHome=yes
ProtectSystem=strict
RestrictAddressFamilies=AF_INET
IPAddressDeny=any
IPAddressAllow=localhost
`)
}

func ServerUnit() []byte {
	return []byte("[Unit]\nWants=brimble-gate.service\nAfter=brimble-gate.service\n")
}

// CertificateValid reports whether an installed pair still works and has over a year left.
func CertificateValid(certificate, key []byte, now time.Time) bool {
	pair, err := tls.X509KeyPair(certificate, key)
	if err != nil {
		return false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	return err == nil && leaf.VerifyHostname("127.0.0.1") == nil && now.Add(renewal).Before(leaf.NotAfter)
}

// NewCertificate makes this machine's own certificate. Nothing but its API server trusts it.
func NewCertificate(now time.Time) (certificate, key []byte, err error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "brimble-gate"},
		NotBefore:    now.Add(-time.Hour), NotAfter: now.Add(lifetime),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:        true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		return nil, nil, fmt.Errorf("create gate certificate: %w", err)
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}), nil
}
