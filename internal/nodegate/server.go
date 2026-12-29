package nodegate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Handler denies every review it is sent. The API server only sends the requests Conditions picked out, so there is
// nothing left to decide here, and an answer never depends on what the caller wrote.
func Handler() http.Handler {
	answer, _ := json.Marshal(map[string]any{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SubjectAccessReview",
		"status":     map[string]any{"allowed": false, "denied": true, "reason": Reason},
	})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /authorize", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer)
	})
	return mux
}

// WaitServing returns once the gate on this machine answers with certificate. A gate that still runs with an older
// one fails the check, as it would fail the API server's.
func WaitServing(ctx context.Context, certificate []byte) error {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certificate) {
		return errors.New("the deny gate's certificate is unreadable")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	dialer := tls.Dialer{Config: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	for {
		connection, err := dialer.DialContext(ctx, "tcp4", Address)
		if err == nil {
			return connection.Close()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the deny gate is not serving with its certificate: %w", err)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Serve runs the gate until ctx ends.
func Serve(ctx context.Context) error {
	pair, err := tls.LoadX509KeyPair(CertificatePath, KeyPath)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", Address)
	if err != nil {
		return err
	}
	return serve(ctx, listener, pair)
}

func serve(ctx context.Context, listener net.Listener, pair tls.Certificate) error {
	server := &http.Server{
		Handler:           Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13},
	}
	stop := context.AfterFunc(ctx, func() {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	})
	defer stop()
	if err := server.ServeTLS(listener, "", ""); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
