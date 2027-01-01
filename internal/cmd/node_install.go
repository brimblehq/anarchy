package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/brimblehq/anarchy/internal/clusteregress"
	"github.com/brimblehq/anarchy/internal/egresspb"
	"github.com/brimblehq/anarchy/internal/nodeaccess"
	"github.com/brimblehq/anarchy/internal/nodeaddons"
	"github.com/brimblehq/anarchy/internal/nodeagent"
	"github.com/brimblehq/anarchy/internal/nodeaudit"
	"github.com/brimblehq/anarchy/internal/nodebaseline"
	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/brimblehq/anarchy/internal/nodeenroll"
	"github.com/brimblehq/anarchy/internal/nodeetcd"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodeloadbalancer"
	"github.com/brimblehq/anarchy/internal/nodenetwork"
	"github.com/brimblehq/anarchy/internal/nodepatch"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"github.com/brimblehq/anarchy/internal/nodereboot"
	"github.com/brimblehq/anarchy/internal/nodescaling"
	"github.com/brimblehq/anarchy/internal/nodesnapshot"
	"github.com/brimblehq/anarchy/internal/nodestorage"
	"github.com/brimblehq/anarchy/internal/nodetelemetry"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func newNodeInstallCmd() *cobra.Command {
	var role, address, tokenFile, joinTokenFile, caFile, observabilityFile, scalingFile, wireguardEndpoint string
	var byo, dedicated, reportLoadBalancers, appEgress bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Register and install an assigned k3s node",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := os.Lstat("/var/lib/rancher/brimble/recovery/hold.json"); !os.IsNotExist(err) {
				return fmt.Errorf("normal node work is held for recovery; use the separate recovery service")
			}
			if runtime.GOOS != "linux" || os.Geteuid() != 0 {
				return fmt.Errorf("node install must run as root on Linux")
			}
			files := nodeinstall.Files{}
			logf := func(format string, args ...any) { fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...) }
			stopKubernetes := func() error { return nodeinstall.StopKubernetes(cmd.Context(), files, nodeinstall.LocalRunner{}) }
			if byo {
				if err := nodeinstall.RefuseRemoved(files, stopKubernetes, logf); err != nil {
					return err
				}
			}
			if os.Getenv(nodeagent.Child) != "1" {
				args := []string{"node", "install"}
				cmd.Flags().Visit(func(f *pflag.Flag) { args = append(args, "--"+f.Name+"="+f.Value.String()) })
				return nodeagent.Run(cmd.Context(), args)
			}
			var heartbeatAccepted atomic.Bool
			// A bring-your-own machine may leave --role out: its join token decides it.
			if (role != "" || !byo) && role != "server" && role != "worker" {
				return fmt.Errorf("--role must be server or worker, from this machine's role label")
			}
			if tokenFile == "" {
				return fmt.Errorf("--token-file is required")
			}
			if timeout <= 0 {
				return fmt.Errorf("--install-timeout must be positive")
			}
			if err := (nodebaseline.Engine{}).Startup(cmd.Context(), byo, role); err != nil {
				return fmt.Errorf("node OS baseline: %w", err)
			}
			var telemetry *nodetelemetry.Config
			if observabilityFile != "" {
				var err error
				telemetry, err = nodetelemetry.ReadConfig(observabilityFile)
				if err != nil {
					return err
				}
			}
			var scaling *nodescaling.Config
			if scalingFile != "" {
				var err error
				scaling, err = nodescaling.ReadConfig(scalingFile)
				if err != nil {
					return err
				}
			}
			// Only the owner of a bring-your-own server can clean it up, so it is marked and told how. The heartbeat and
			// every other call end in one of the places that use this.
			stopped := func(err error) error {
				if !byo {
					return err
				}
				return nodeinstall.StopIfRevoked(files, err, stopKubernetes, logf)
			}
			options := nodeinstall.Options{
				ServiceAddress:        address,
				RequireInstanceData:   !byo,
				MirrorEnabled:         !byo && os.Getenv("BRIMBLE_DOWNLOAD_MIRROR_ENABLED") == "1",
				RequireVirtualization: dedicated,
				ClockWait:             nodeinstall.DefaultClockWait,
			}
			network := nodenetwork.Manager{Commands: nodenetwork.LocalCommands{}, Logf: logf}
			identity, err := networkIdentity(network, byo, wireguardEndpoint)
			if err != nil {
				return err
			}
			options.WireGuardPublicKey, options.WireGuardEndpoint = identity.PublicKey, identity.Endpoint
			if role, err = enrollIfNeeded(cmd.Context(), byo, role, tokenFile, joinTokenFile, address, caFile, options, logf); err != nil {
				return stopped(err)
			}
			options.Role = nodeinstall.Role(role)
			// Every call reads the token file again if it changed, so the token Register swaps in is used at once.
			conn, err := nodecomponents.ConnectFile(address, tokenFile, caFile, logf)
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			client := nodepb.NewNodeAgentClient(conn)
			network.Agent = client
			registrationCtx, cancel := context.WithTimeout(cmd.Context(), 15*time.Minute)
			replace := func(token string) error { return nodeenroll.ReplaceToken(tokenFile, token) }
			warnings, err := nodeinstall.Register(registrationCtx, client, nodeinstall.LocalProbe{}, options, version, replace)
			cancel()
			if err != nil {
				return stopped(err)
			}
			for _, warning := range warnings {
				fmt.Fprintln(cmd.ErrOrStderr(), "Warning:", warning)
			}
			kubectl := nodecomponents.LocalKubectl{K3s: nodeinstall.BinaryPath, Kubeconfig: "/etc/rancher/k3s/k3s.yaml"}
			if !byo {
				go func() {
					for cmd.Context().Err() == nil {
						name, err := os.Hostname()
						if err == nil {
							err = clusteregress.RunControl(
								cmd.Context(),
								egresspb.NewEgressNodeClient(conn),
								strings.ToLower(strings.TrimSpace(name)),
								kubectl,
								logf,
							)
						}
						if err != nil && cmd.Context().Err() == nil {
							logf("cluster egress reconciliation failed; node installation continues: %v", err)
						}
						timer := time.NewTimer(30 * time.Second)
						select {
						case <-cmd.Context().Done():
							timer.Stop()
							return
						case <-timer.C:
						}
					}
				}()
			}
			// Maintenance jobs this machine can run; the cluster service only assigns the phases listed in its health.
			jobs := map[string]func(context.Context, *nodepb.InstallPlan) error{}
			jobs["agent-update"] = func(ctx context.Context, plan *nodepb.InstallPlan) error {
				update := plan.GetAgentUpdate()
				if update == nil || update.GetRollback() && (update.GetArchive() != nil || update.GetVersion() != "") {
					return fmt.Errorf("invalid agent update assignment")
				}
				if !update.GetRollback() && strings.TrimPrefix(update.GetVersion(), "v") == strings.TrimPrefix(version, "v") {
					return nil
				}
				if update.GetRollback() {
					return nodeagent.Stage(ctx, "", "", "", true)
				}
				return stageAgentUpdate(ctx, update, plan.GetDownloadMirror(), logf)
			}
			capabilities := []string{"agent-update"}
			if patcher := (nodepatch.Patcher{}); patcher.Supported(cmd.Context()) {
				jobs[nodepatch.Phase] = patcher.Apply
				capabilities = append(capabilities, nodepatch.Phase)
			}
			if rebooter := (nodereboot.Rebooter{}); rebooter.Supported() {
				jobs[nodereboot.Phase] = rebooter.Apply
				capabilities = append(capabilities, nodereboot.Phase)
			}
			if role == "server" {
				// Control planes drain and uncordon other nodes for maintenance, with their own kubectl.
				maintain := func(ctx context.Context, plan *nodepb.InstallPlan) error {
					return nodecomponents.MaintainNode(ctx, kubectl, plan)
				}
				jobs[nodecomponents.PhaseMaintenanceDrain], jobs[nodecomponents.PhaseMaintenanceUncordon] = maintain, maintain
				capabilities = append(capabilities, nodecomponents.CapabilityDrain, "force-drain")
			}
			// Upgrades swap k3s in place, on any systemd host this agent installed.
			capabilities = append(capabilities, nodeinstall.PhaseUpgrade, nodeinstall.PhaseReservations)
			if role == "server" {
				capabilities = append(capabilities, nodeinstall.PhaseCiliumUpgrade)
			}
			var issuer *nodescaling.Issuer
			if role == "server" && !byo && scaling == nil {
				issuer = &nodescaling.Issuer{Agent: client}
				capabilities = append(capabilities, "worker-removal")
			}
			fetcher := nodeinstall.Fetcher{Logf: logf}
			installer := nodeinstall.Installer{
				Probe:        nodeinstall.LocalProbe{},
				Commands:     nodeinstall.LocalRunner{},
				Fetcher:      fetcher,
				Options:      options,
				Peers:        network,
				AppEgress:    appEgress,
				AgentVersion: version,
				Capabilities: capabilities,
			}
			jobs[nodeinstall.PhaseUpgrade] = installer.Upgrade
			jobs[nodeinstall.PhaseReservations] = installer.ApplyReservations
			if byo && role == "worker" {
				jobs[nodeinstall.PhaseDetachWorker] = func(ctx context.Context, plan *nodepb.InstallPlan) error {
					if err := installer.DetachWorker(ctx, plan); err != nil {
						return err
					}
					if err := files.MarkDetached(); err != nil {
						logf("could not write %s: %v", nodeinstall.RemovedPath, err)
					}
					return nil
				}
			}
			if role == "server" {
				jobs[nodeinstall.PhaseCiliumUpgrade] = installer.UpgradeCilium
			}
			manager := nodecomponents.RuntimeComponents{
				DNS:       nodecomponents.Manager{Kubectl: kubectl},
				Telemetry: nodetelemetry.Manager{Kubectl: kubectl, Config: telemetry, Fetcher: fetcher},
				Scaling:   nodescaling.Manager{Kubectl: kubectl, Config: scaling, Issuer: issuer},
				Storage:   nodestorage.Manager{Kubectl: kubectl},
				Addons:    nodeaddons.Manager{Kubectl: kubectl, Fetcher: fetcher},
			}
			// Control planes also take the encrypted etcd snapshots the cluster service schedules.
			snapshots, stopSnapshots := context.WithCancel(cmd.Context())
			defer stopSnapshots()
			prepare := func(ctx context.Context) error {
				if err := joinNetwork(ctx, network); err != nil {
					return err
				}
				// Bring-your-own clusters keep k3s's servicelb, so no edge ever connects to them.
				if reportLoadBalancers && !byo {
					proxy := &nodeloadbalancer.Proxy{
						Agent: client, Commands: nodenetwork.LocalCommands{}, Fetch: fetcher.Fetch,
						Wanted: network.ReachableByEdges, Routes: conn, Arch: runtime.GOARCH, Now: time.Now, Logf: logf,
					}
					go proxy.Run(snapshots)
				}
				if role == "server" {
					if err := installer.RefreshRules(); err != nil {
						logf("Kubernetes access rules were not refreshed: %v", err)
					}
					if issuer != nil {
						go issuer.Run(snapshots, kubectl, logf)
					}
					memberAccess := nodeaccess.Worker{Agent: client, Kubectl: kubectl, Logf: logf}
					go memberAccess.Run(snapshots)
					if !byo {
						go (nodeaudit.Reader{Agent: client, Logf: logf}).Run(snapshots)
					}
					taker := nodesnapshot.Taker{Agent: client, Commands: nodesnapshot.LocalCommands{}, K3s: nodeinstall.BinaryPath, Logf: logf}
					go func() { _ = taker.Run(snapshots) }()
					maintainer := nodeetcd.Maintainer{Agent: client, Commands: nodeetcd.LocalCommands{}, Logf: logf}
					go func() { _ = maintainer.Run(snapshots) }()
					if reportLoadBalancers {
						reporter := nodeloadbalancer.Reporter{Kubectl: kubectl, Agent: client, Logf: logf}
						go reporter.Run(snapshots)
						// Bring-your-own clusters keep k3s's servicelb, which already writes status.loadBalancer.
						if !byo {
							publisher := nodeloadbalancer.Publisher{Kubectl: kubectl, Agent: client, Logf: logf}
							go publisher.Run(snapshots)
						}
					}
				}
				return nil
			}
			worker := nodecomponents.Worker{
				Jobs: jobs,
				MaintainWorkers: func(ctx context.Context, plan *nodepb.InstallPlan) error {
					return nodecomponents.MaintainWorkers(ctx, kubectl, nodeetcd.LocalCommands{}, plan)
				},
				OnHeartbeat:    func() { heartbeatAccepted.Store(true) },
				OnIdle:         func() error { return nodeagent.Idle(heartbeatAccepted.Load()) },
				Agent:          client,
				Components:     manager,
				NodeInstaller:  installer,
				InstallTimeout: timeout,
				Logf:           logf,
				Prepare:        prepare,
				OnStatus: func(results []*nodepb.ComponentStatus) {
					for _, result := range results {
						fmt.Fprintf(
							cmd.OutOrStdout(),
							"%s version=%s ready=%t: %s\n",
							result.GetName(),
							result.GetVersion(),
							result.GetReady(),
							result.GetDetail(),
						)
					}
				},
			}
			// Run returns nil after a release, which would hide a stop that failed, so its result is kept here.
			var released error
			if byo {
				worker.OnReleased = func() {
					// The release came in the middle of a call. Any next call says whether the cluster goes on without it.
					ctx, cancel := context.WithTimeout(context.WithoutCancel(cmd.Context()), 15*time.Second)
					defer cancel()
					_, err := client.GetAssignment(ctx, &nodepb.GetAssignmentRequest{})
					if nodeinstall.CredentialRevoked(err) {
						released = stopped(err)
						return
					}
					if err := files.MarkRemoved(); err != nil {
						logf("could not write %s: %v", nodeinstall.RemovedPath, err)
					}
					logf("%s", nodeinstall.RemovedMessage)
				}
			}
			err = worker.Run(cmd.Context())
			if released != nil {
				return released
			}
			return stopped(err)
		},
	}
	cmd.Flags().StringVar(&role, "role", "", "Machine role label: server or worker (bring-your-own: optional, the join token decides)")
	cmd.Flags().StringVar(&address, "service-address", "", "TLS NodeAgent API address (host:port)")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Private file containing the one-time machine token (bring-your-own: written on first enrollment)")
	cmd.Flags().
		StringVar(&joinTokenFile, "join-token-file", "", "Bring-your-own: private file with the cluster join token (or set "+nodeenroll.EnvJoinToken+")")
	cmd.Flags().StringVar(&caFile, "ca-file", "", "Optional PEM CA for the node API")
	cmd.Flags().BoolVar(&byo, "bring-your-own", false, "Own machine: do not require cloud-init/provider identity (node token still required)")
	cmd.Flags().BoolVar(&dedicated, "require-virtualization", false, "Check virtualization support on dedicated hosts")
	cmd.Flags().
		BoolVar(&reportLoadBalancers, "report-load-balancer-services", false, "Serve Kubernetes LoadBalancer services: run the load balancer listener, and report the services from control planes")
	cmd.Flags().BoolVar(&appEgress, "application-egress", false, "Explicitly enable the qualified Cilium application egress profile")
	cmd.Flags().
		StringVar(&wireguardEndpoint, "wireguard-endpoint", "", "Bring-your-own: host:port other nodes reach this machine's WireGuard on (UDP); default this machine's primary address and port 51820")
	cmd.Flags().DurationVar(&timeout, "install-timeout", 15*time.Minute, "Time limit for an assigned installation")
	cmd.Flags().StringVar(&observabilityFile, "observability-config", "", "Private file with external telemetry endpoints and credential file paths")
	cmd.Flags().StringVar(&scalingFile, "autoscaler-config", "", "Private per-cluster externalgrpc address and mTLS credential-file paths")
	return cmd
}

// enrollIfNeeded trades a join token for this machine's token the first time a bring-your-own machine runs the
// install command. Later runs find the token file and skip it. It returns the role the machine joins as.
func enrollIfNeeded(
	ctx context.Context,
	byo bool,
	role, tokenFile, joinTokenFile, address, caFile string,
	options nodeinstall.Options,
	logf func(string, ...any),
) (string, error) {
	// An enrolled machine never reads the join token: its file is deleted after enrollment, so a restart must not need it.
	if _, err := os.Lstat(tokenFile); !errors.Is(err, os.ErrNotExist) {
		if role != "" {
			return role, nil
		}
		saved, err := nodeenroll.SavedRole(tokenFile)
		if err != nil {
			return "", err
		}
		if saved == "" {
			return "", fmt.Errorf("--role is required: this machine was enrolled before its role was saved")
		}
		return saved, nil
	}
	joinToken, err := nodeenroll.JoinToken(joinTokenFile, os.Getenv)
	if err != nil {
		return "", err
	}
	if joinToken == "" {
		if byo {
			return "", fmt.Errorf(
				"no machine token at %s: give the join token from the install command in %s or --join-token-file",
				tokenFile,
				nodeenroll.EnvJoinToken,
			)
		}
		return role, nil // ReadToken reports the missing file
	}
	if !byo {
		return "", fmt.Errorf("join tokens are only for --bring-your-own machines")
	}
	name, err := nodeinstall.LocalProbe{}.Run(ctx, "hostname")
	if err != nil {
		return "", fmt.Errorf("read this machine's hostname: %w", err)
	}
	conn, err := nodecomponents.Connect(address, joinToken, caFile)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	enrollCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	request := &nodepb.EnrollRequest{
		NodeName:           strings.ToLower(strings.TrimSpace(name)),
		WireguardPublicKey: options.WireGuardPublicKey,
		WireguardEndpoint:  options.WireGuardEndpoint,
	}
	enrolled, err := nodeenroll.Enroll(enrollCtx, nodepb.NewNodeAgentClient(conn), request, logf)
	if err != nil {
		return "", err
	}
	if role != "" && enrolled.GetRole() != role {
		return "", fmt.Errorf("the join token is for a %s, not a %s: use the install command for this machine's role", enrolled.GetRole(), role)
	}
	// The role goes first: once the token exists, the machine counts as enrolled and never asks for its role again.
	if err := nodeenroll.SaveRole(tokenFile, enrolled.GetRole()); err != nil {
		return "", err
	}
	if err := nodeenroll.SaveToken(tokenFile, enrolled.GetMachineToken()); err != nil {
		return "", err
	}
	// The join token admits more machines while the cluster is being created: don't leave it on disk.
	if joinTokenFile != "" {
		if err := os.Remove(joinTokenFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			logf("could not delete %s: %v; delete it by hand", joinTokenFile, err)
		}
	}
	pool := ""
	if enrolled.GetPool() != "" {
		pool = " in pool " + enrolled.GetPool()
	}
	logf("enrolled as %s %s%s of cluster %s", enrolled.GetRole(), enrolled.GetMachineId(), pool, enrolled.GetClusterId())
	return enrolled.GetRole(), nil
}
