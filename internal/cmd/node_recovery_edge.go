package cmd

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/brimblehq/anarchy/internal/recoveryedge"
	"github.com/spf13/cobra"
	"net/http"
	"os"
	"runtime"
	"time"
)

func newNodeRecoveryEdgeCmd() *cobra.Command {
	var coordinator, cluster, edge, tokenFile, caFile, admin, addressMap string
	var once bool
	command := &cobra.Command{
		Use:   "recovery-edge",
		Short: "Report operation-bound local load balancer addresses and active Envoy routes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtime.GOOS != "linux" || os.Geteuid() != 0 {
				return errors.New("edge recovery proof requires root in the Linux host network namespace")
			}
			if coordinator == "" || cluster == "" || edge == "" || tokenFile == "" {
				return errors.New("coordinator URL, cluster, edge identity and private credential file are required")
			}
			token, err := nodecomponents.ReadToken(tokenFile)
			if err != nil {
				return err
			}
			tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
			if caFile != "" {
				data, err := os.ReadFile(caFile)
				if err != nil {
					return err
				}
				pool := x509.NewCertPool()
				if !pool.AppendCertsFromPEM(data) {
					return errors.New("invalid recovery coordinator CA")
				}
				tlsConfig.RootCAs = pool
			}
			var public map[string]string
			if addressMap != "" {
				if public, err = recoveryedge.ReadAddressMap(addressMap); err != nil {
					return err
				}
			}
			client := &http.Client{
				Timeout:       10 * time.Second,
				Transport:     &http.Transport{Proxy: nil, TLSClientConfig: tlsConfig},
				CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("recovery redirects are forbidden") },
			}
			worker := recoveryedge.Worker{
				Coordinator: coordinator,
				Cluster:     cluster,
				Edge:        edge,
				Token:       token,
				Admin:       admin,
				Public:      public,
				HTTP:        client,
				Once:        once,
			}
			failed := false
			return worker.Run(cmd.Context(), func(err error) {
				if err != nil && !failed {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Edge recovery proof held; inspect local active routes and coordinator ownership")
				}
				failed = err != nil
			})
		},
	}
	command.Flags().StringVar(&coordinator, "coordinator-url", "", "HTTPS cluster-service HTTP origin")
	command.Flags().StringVar(&cluster, "cluster-id", "", "Exact assigned cluster identity")
	command.Flags().StringVar(&edge, "edge-id", "", "Configured load balancer host identity")
	command.Flags().StringVar(&tokenFile, "token-file", "", "Private edge credential file")
	command.Flags().StringVar(&caFile, "ca-file", "", "Optional coordinator CA file")
	command.Flags().StringVar(&admin, "envoy-admin", "http://127.0.0.1:9901", "Admin interface of this cluster's Envoy: a loopback HTTP origin or unix:///path")
	command.Flags().
		StringVar(&addressMap, "address-map", "", "The edge program's JSON file mapping public addresses to this host's own, where the provider translates them")
	command.Flags().BoolVar(&once, "once", false, "Observe and report once")
	return command
}
