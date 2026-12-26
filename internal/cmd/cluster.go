package cmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/clusterproxy"
	"github.com/brimblehq/anarchy/internal/ui"
	"github.com/spf13/cobra"
)

func newClusterCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "cluster",
		Aliases: []string{"clusters", "k8s"},
		Short:   "Reach your Kubernetes clusters and follow their changes",
		Long: `Reach your Brimble Kubernetes clusters from this machine, and see how your
changes to them are doing.

A cluster in private mode has no public Kubernetes API: kubectl reaches it only
through "brimble cluster proxy", which opens a short-lived, encrypted tunnel to
Brimble's access hubs with your Brimble login or API key.`,
	}
	cmd.AddCommand(newClusterProxyCmd(), newClusterKubectlCmd(), newClusterKubeconfigCmd(), newClusterChangesCmd())
	return cmd
}

func clusterSessions(clusterID string) clusterproxy.Sessions {
	return func(ctx context.Context, publicKey string) (client.APISession, error) {
		return coreClient.OpenAPISession(ctx, clusterID, publicKey, cfg.TeamID)
	}
}

// listenProxy binds the local proxy port, explaining the usual reason it is taken.
func listenProxy(port int) (net.Listener, error) {
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("port %d is in use (is \"brimble cluster proxy\" already running? then use kubectl directly): %w", port, err)
	}
	return listener, nil
}

func startProxy(ctx context.Context, clusterID string) (*clusterproxy.Proxy, error) {
	proxy := &clusterproxy.Proxy{Open: clusterSessions(clusterID), Logf: func(format string, args ...any) { ui.Warn(format, args...) }}
	err := ui.WithSpinner("Opening a private tunnel to the cluster's API…", func() error { return proxy.Start(ctx) })
	return proxy, err
}

func newClusterProxyCmd() *cobra.Command {
	var port int
	cmd := &cobra.Command{
		Use:   "proxy <cluster-id>",
		Short: "Serve a private cluster's Kubernetes API on this machine",
		Long: `Serve a private cluster's Kubernetes API on 127.0.0.1 until stopped.

Kubeconfigs Brimble issues for private clusters already point kubectl, Helm and
Terraform here (proxy-url). Leave it running, in the background or in CI:

  brimble cluster proxy my-cluster &
  kubectl get pods

Sessions last 15 minutes and are renewed automatically. Kubernetes still checks
your kubeconfig credentials; the tunnel only reaches this cluster's API.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			listener, err := listenProxy(port)
			if err != nil {
				return err
			}
			proxy, err := startProxy(cmd.Context(), args[0])
			if err != nil {
				listener.Close()
				return err
			}
			ui.Success("Proxying %s on http://%s (Ctrl+C to stop)", proxy.APIHost(), listener.Addr())
			return proxy.Serve(cmd.Context(), listener)
		},
	}
	cmd.Flags().IntVar(&port, "port", clusterproxy.DefaultPort, "Local port; kubeconfigs from Brimble expect the default")
	return cmd
}

func newClusterKubectlCmd() *cobra.Command {
	var port int
	cmd := &cobra.Command{
		Use:   "kubectl <cluster-id> -- <kubectl arguments>",
		Short: "Run one kubectl command against a private cluster",
		Example: `  brimble cluster kubectl my-cluster -- get pods -A
  brimble cluster kubectl my-cluster -- --kubeconfig ./cluster.yaml logs deploy/api`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kubectl, err := exec.LookPath("kubectl")
			if err != nil {
				return errors.New("kubectl is not installed or not on PATH")
			}
			listener, err := listenProxy(port)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithCancel(cmd.Context())
			defer cancel()
			proxy, err := startProxy(ctx, args[0])
			if err != nil {
				listener.Close()
				return err
			}
			served := make(chan error, 1)
			go func() { served <- proxy.Serve(ctx, listener) }()
			run := exec.CommandContext(ctx, kubectl, args[1:]...)
			run.Stdin, run.Stdout, run.Stderr = os.Stdin, os.Stdout, os.Stderr
			// For kubeconfigs without proxy-url; a kubeconfig's own proxy-url points at the same port by default.
			proxyURL := "http://" + listener.Addr().String()
			run.Env = append(os.Environ(), "HTTPS_PROXY="+proxyURL, "https_proxy="+proxyURL, "NO_PROXY=", "no_proxy=")
			runErr := run.Run()
			cancel()
			<-served
			var exit *exec.ExitError
			if errors.As(runErr, &exit) {
				os.Exit(exit.ExitCode())
			}
			return runErr
		},
	}
	cmd.Flags().IntVar(&port, "port", clusterproxy.DefaultPort, "Local proxy port")
	return cmd
}

func kubeconfigTimeout(reason string) error {
	if reason == "" {
		return errors.New("your cluster didn't prepare the kubeconfig in time. Try again")
	}
	return fmt.Errorf("your cluster didn't prepare the kubeconfig in time. %s", reason)
}

func newClusterKubeconfigCmd() *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "kubeconfig <cluster-id>",
		Short: "Download a short-lived kubeconfig for a cluster",
		Long: `Download a member kubeconfig for a cluster (needs the cluster.kubeconfig
permission). Its credential expires after about 15 minutes. For a private cluster
it already sends kubectl through "brimble cluster proxy".`,
		Example: `  brimble cluster kubeconfig my-cluster -f cluster.yaml
  KUBECONFIG=cluster.yaml kubectl get nodes`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			key := make([]byte, 16)
			if _, err := rand.Read(key); err != nil {
				return err
			}
			var data []byte
			err := ui.WithSpinner("Preparing the kubeconfig…", func() error {
				request, err := coreClient.RequestKubeconfig(ctx, args[0], hex.EncodeToString(key), cfg.TeamID)
				if err != nil {
					return err
				}
				deadline := time.Now().Add(2 * time.Minute)
				for {
					download, err := coreClient.DownloadKubeconfig(ctx, args[0], request.RequestID, cfg.TeamID)
					if err != nil {
						return err
					}
					if download.Ready {
						data = download.Data
						return nil
					}
					if time.Now().After(deadline) {
						return kubeconfigTimeout(download.Reason)
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(3 * time.Second):
					}
				}
			})
			if err != nil {
				return err
			}
			if file == "" || file == "-" {
				_, err := os.Stdout.Write(data)
				return err
			}
			if err := os.WriteFile(file, data, 0o600); err != nil {
				return err
			}
			ui.Success("Saved %s (expires in about 15 minutes)", file)
			return nil
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "Write to this file (mode 0600) instead of stdout")
	return cmd
}
