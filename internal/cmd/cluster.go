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
	"path/filepath"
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
changes to them and their backups are doing.

Name the cluster you want, or leave it out to pick one from a list.

A cluster in private mode has no public Kubernetes API: kubectl reaches it only
through "brimble cluster proxy", which opens a short-lived, encrypted tunnel to
Brimble's access hubs with your Brimble login or API key.`,
	}
	cmd.AddCommand(newClusterListCmd(), newClusterProxyCmd(), newClusterKubectlCmd(), newClusterKubeconfigCmd(), newClusterChangesCmd(), newClusterBackupsCmd(), newClusterLoadBalancerCmd())
	return cmd
}

func clusterSessions(clusterID string) clusterproxy.Sessions {
	return func(ctx context.Context, publicKey string) (client.APISession, error) {
		return coreClient.OpenAPISession(ctx, clusterID, publicKey, cfg.TeamID)
	}
}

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
		Use:   "proxy [cluster]",
		Short: "Serve a private cluster's Kubernetes API on this machine",
		Long: `Serve a private cluster's Kubernetes API on 127.0.0.1 until stopped.

Kubeconfigs Brimble issues for private clusters already point kubectl, Helm and
Terraform here (proxy-url). Leave it running, in the background or in CI:

  brimble cluster proxy my-cluster &
  kubectl get pods

Sessions last 15 minutes and are renewed automatically. Kubernetes still checks
your kubeconfig credentials; the tunnel only reaches this cluster's API.`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			clusterID, err := pickCluster(cmd.Context(), argOr(args, 0))
			if err != nil {
				return err
			}
			listener, err := listenProxy(port)
			if err != nil {
				return err
			}
			proxy, err := startProxy(cmd.Context(), clusterID)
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
		Use:   "kubectl [cluster] -- <kubectl arguments>",
		Short: "Run one kubectl command against a private cluster",
		Example: `  brimble cluster kubectl my-cluster -- get pods -A
  brimble cluster kubectl my-cluster -- --kubeconfig ./cluster.yaml logs deploy/api`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			kubectl, err := exec.LookPath("kubectl")
			if err != nil {
				return errors.New("kubectl is not installed or not on PATH")
			}
			cluster, kubectlArgs := splitKubectlArgs(args, cmd.ArgsLenAtDash())
			clusterID, err := pickCluster(cmd.Context(), cluster)
			if err != nil {
				return err
			}
			listener, err := listenProxy(port)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithCancel(cmd.Context())
			defer cancel()
			proxy, err := startProxy(ctx, clusterID)
			if err != nil {
				listener.Close()
				return err
			}
			served := make(chan error, 1)
			go func() { served <- proxy.Serve(ctx, listener) }()
			run := exec.CommandContext(ctx, kubectl, kubectlArgs...)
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

// splitKubectlArgs separates the cluster from kubectl's own arguments. With
// nothing before "--" no cluster was given, and the user picks one.
func splitKubectlArgs(args []string, dash int) (cluster string, kubectlArgs []string) {
	if dash == 0 {
		return "", args
	}
	return args[0], args[1:]
}

func kubeconfigTimeout(reason string) error {
	if reason == "" {
		return errors.New("your cluster didn't prepare the kubeconfig in time. Try again")
	}
	return fmt.Errorf("your cluster didn't prepare the kubeconfig in time. %s", reason)
}

func newClusterKubeconfigCmd() *cobra.Command {
	var file, expires string
	cmd := &cobra.Command{
		Use:   "kubeconfig [cluster]",
		Short: "Download a kubeconfig for a cluster",
		Long: `Download a member kubeconfig for a cluster (needs the cluster.kubeconfig
permission). Its credential expires after about 15 minutes, or after the time
you choose with --expires: 30m, 1h, 6h, 30d, 90d or 180d. For a private cluster
it already sends kubectl through "brimble cluster proxy".`,
		Example: `  brimble cluster kubeconfig my-cluster -f cluster.yaml
  brimble cluster kubeconfig my-cluster --expires 30d -f cluster.yaml
  KUBECONFIG=cluster.yaml kubectl get nodes`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			clusterID, err := pickCluster(ctx, argOr(args, 0))
			if err != nil {
				return err
			}
			kubeconfig, err := downloadKubeconfig(ctx, clusterID, expires)
			if err != nil {
				return err
			}
			if file == "" || file == "-" {
				_, err := os.Stdout.Write(kubeconfig.data)
				return err
			}
			if err := writeKubeconfig(file, kubeconfig.data); err != nil {
				return err
			}
			ui.Success("Saved %s (expires %s)", file, kubeconfig.expiresAt.Local().Format("2 Jan 2006, 15:04"))
			return nil
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "Write to this file (mode 0600) instead of stdout")
	cmd.Flags().StringVar(&expires, "expires", "", "When it expires: 30m, 1h, 6h, 30d, 90d or 180d (default about 15 minutes)")
	return cmd
}

func newIdempotencyKey() string {
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	return hex.EncodeToString(key)
}

type kubeconfigFile struct {
	data      []byte
	expiresAt time.Time
}

func downloadKubeconfig(ctx context.Context, clusterID, expiresIn string) (kubeconfigFile, error) {
	key := newIdempotencyKey()
	var file kubeconfigFile
	err := ui.WithSpinner("Preparing the kubeconfig…", func() error {
		request, err := coreClient.RequestKubeconfig(ctx, clusterID, key, expiresIn, cfg.TeamID)
		if err != nil {
			return err
		}
		deadline := time.Now().Add(2 * time.Minute)
		for {
			download, err := coreClient.DownloadKubeconfig(ctx, clusterID, request.RequestID, cfg.TeamID)
			if err != nil {
				return err
			}
			if download.Ready {
				file = kubeconfigFile{data: download.Data, expiresAt: time.Unix(request.ExpiresAt, 0)}
				return nil
			}
			if time.Now().After(deadline) {
				return kubeconfigTimeout(download.Reason)
			}
			if err := pause(ctx, 3*time.Second); err != nil {
				return err
			}
		}
	})
	return file, err
}

// writeKubeconfig puts data at file through a new file that only its owner can read. Writing into an existing file
// would keep that file's permissions, which may let other people read the credentials.
func writeKubeconfig(file string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(file), ".kubeconfig-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}
