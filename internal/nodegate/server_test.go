package nodegate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestGateAnswersDeniedOverItsOwnCertificate(t *testing.T) {
	certificate, key, err := NewCertificate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(certificate, key)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, listener, pair) }()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certificate)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	// What the caller claims must not matter.
	response, err := client.Post(
		"https://"+listener.Addr().String()+"/authorize?timeout=3s",
		"application/json",
		strings.NewReader(`{"status":{"allowed":true}}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	var answer struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Status     struct {
			Allowed, Denied bool
			Reason          string
		} `json:"status"`
	}
	err = json.NewDecoder(response.Body).Decode(&answer)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK || answer.APIVersion != "authorization.k8s.io/v1" || answer.Kind != "SubjectAccessReview" ||
		answer.Status.Allowed || !answer.Status.Denied || answer.Status.Reason != Reason {
		t.Fatalf("unexpected answer %+v: %v", answer, err)
	}
	client.CloseIdleConnections()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("clean stop returned %v", err)
	}
}

func TestCertificateIsRenewedAYearEarly(t *testing.T) {
	now := time.Now()
	certificate, key, err := NewCertificate(now)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := NewCertificate(now)
	if err != nil {
		t.Fatal(err)
	}
	if !CertificateValid(certificate, key, now) || CertificateValid(certificate, key, now.Add(lifetime-renewal+time.Hour)) ||
		CertificateValid(other, key, now) || CertificateValid(nil, nil, now) {
		t.Fatal("wrong certificate validity")
	}
}

func TestAuthorizationKeepsKubernetesOwnChecks(t *testing.T) {
	var config struct {
		Authorizers []struct {
			Type, Name string
			Webhook    *struct {
				FailurePolicy   string
				MatchConditions []struct{ Expression string }
			}
		}
	}
	if err := json.Unmarshal(Authorization(), &config); err != nil {
		t.Fatal(err)
	}
	a := config.Authorizers
	if len(a) != 3 || a[0].Type != "Webhook" || a[1].Type != "Node" || a[2].Type != "RBAC" {
		t.Fatalf("the gate must come before Node and RBAC: %+v", a)
	}
	if a[0].Webhook.FailurePolicy != "Deny" || len(a[0].Webhook.MatchConditions) != 2 {
		t.Fatal("a gate that is down must refuse, and only for the requests its rules pick out")
	}
	var flags map[string][]string
	if err := json.Unmarshal(ServerConfig(), &flags); err != nil || len(flags["kube-apiserver-arg+"]) != 1 {
		t.Fatalf("the flag must be appended, or it replaces k3s's admission and audit flags: %v", flags)
	}
}
