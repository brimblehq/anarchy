package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/brimblehq/anarchy/internal/ciliumegress"
	"github.com/brimblehq/anarchy/internal/clusteregress"
	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/spf13/cobra"
)

func addAppEgressCommands(parent *cobra.Command) {
	parent.AddCommand(&cobra.Command{Use: "probe-source", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 4097))
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
		defer cancel()
		return clusteregress.ProbeSource(ctx, data)
	}})
	var observer, expected string
	var timeout time.Duration
	check := &cobra.Command{
		Use:   "app-check",
		Short: "Wait for this pod to use its assigned public IP",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if timeout <= 0 || timeout > 15*time.Minute {
				return errors.New("startup deadline must be between zero and 15 minutes")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			return ciliumegress.WaitForIP(ctx, observer, expected, func(format string, args ...any) { cmd.PrintErrf(format+"\n", args...) })
		},
	}
	check.Flags().StringVar(&observer, "observer", "", "Direct HTTPS source observer")
	check.Flags().StringVar(&expected, "expected-ip", "", "Assigned dedicated public IPv4")
	check.Flags().DurationVar(&timeout, "timeout", 120*time.Second, "Maximum wait before failing the init container")
	parent.AddCommand(check)

	var file, listen, cert, key, username, kubeconfig string
	var repair bool
	webhook := &cobra.Command{
		Use:   "app-webhook",
		Short: "Serve cluster-local egress admission and optional policy repair",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if file == "" || cert == "" || key == "" || username == "" {
				return errors.New("assignment file, TLS certificate/key and controller username are required")
			}
			cache := &ciliumegress.Cache{}
			if err := cache.ReadFile(file); err != nil {
				return err
			}
			ctx, cancel := context.WithCancel(cmd.Context())
			defer cancel()
			admission := ciliumegress.Admission{Cache: cache, ControllerUsername: username}
			mux := http.NewServeMux()
			mux.HandleFunc("/mutate", admission.Handler(true))
			mux.HandleFunc("/validate", admission.Handler(false))
			mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
				if _, err := cache.Get(); err != nil {
					w.WriteHeader(503)
					return
				}
				w.WriteHeader(200)
			})
			var kubectl ciliumegress.Kubectl
			if repair {
				kubectl = nodecomponents.LocalKubectl{K3s: nodeinstall.BinaryPath, Kubeconfig: kubeconfig}
			}
			server := &http.Server{
				Addr:              listen,
				Handler:           mux,
				ReadHeaderTimeout: 5 * time.Second,
				ReadTimeout:       10 * time.Second,
				WriteTimeout:      10 * time.Second,
				IdleTimeout:       30 * time.Second,
				MaxHeaderBytes:    16 << 10,
			}
			errorsCh := make(chan error, 2)
			go func() {
				errorsCh <- ciliumegress.RunLocal(ctx, file, cache, kubectl, func(format string, args ...any) { cmd.PrintErrf(format+"\n", args...) })
			}()
			go func() { errorsCh <- server.ListenAndServeTLS(cert, key) }()
			var result error
			select {
			case result = <-errorsCh:
			case <-ctx.Done():
				result = ctx.Err()
			}
			cancel()
			shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			return errors.Join(result, server.Shutdown(shutdown))
		},
	}
	webhook.Flags().StringVar(&file, "assignments", "", "Mounted cluster-local assignment JSON")
	webhook.Flags().StringVar(&listen, "listen", "127.0.0.1:9443", "HTTPS admission bind address")
	webhook.Flags().StringVar(&cert, "tls-cert", "", "Webhook TLS certificate")
	webhook.Flags().StringVar(&key, "tls-key", "", "Webhook TLS key")
	webhook.Flags().
		StringVar(&username, "controller-username", "system:serviceaccount:brimble-system:egress-controller", "Exact Kubernetes identity permitted to manage Brimble policies")
	webhook.Flags().BoolVar(&repair, "repair-policies", false, "Repair desired policies using local Kubernetes access")
	webhook.Flags().StringVar(&kubeconfig, "kubeconfig", "/etc/rancher/k3s/k3s.yaml", "Kubeconfig used only when policy repair is selected")
	parent.AddCommand(webhook)
}
