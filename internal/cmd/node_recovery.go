package cmd

import (
	"filippo.io/age"
	"fmt"
	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/noderecovery"
	pb "github.com/brimblehq/anarchy/internal/recoveryagentpb"
	"github.com/spf13/cobra"
	"os"
	"runtime"
	"strings"
	"time"
)

func newNodeRecoveryCmd() *cobra.Command {
	var address, tokenFile, caFile, machine, role string
	var once, byo bool
	cmd := &cobra.Command{
		Use:   "recovery",
		Short: "Run the separately supervised, operation-bound recovery agent",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtime.GOOS != "linux" || os.Geteuid() != 0 {
				return fmt.Errorf("node recovery requires root on Linux")
			}
			if address == "" || tokenFile == "" || machine == "" || (role != "server" && role != "worker") {
				return fmt.Errorf("service address, private token file, machine ID and server/worker role are required")
			}
			boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
			if err != nil {
				return err
			}
			identity, err := age.GenerateX25519Identity()
			if err != nil {
				return err
			}
			token, err := nodecomponents.ReadToken(tokenFile)
			if err != nil {
				return err
			}
			conn, err := nodecomponents.Connect(address, token, caFile)
			if err != nil {
				return err
			}
			defer conn.Close()
			agent := pb.NewRecoveryAgentClient(conn)
			commands := noderecovery.LocalCommands{}
			logf := func(format string, args ...any) { fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...) }
			installer := nodeinstall.Installer{
				Probe:    nodeinstall.LocalProbe{},
				Files:    nodeinstall.Files{},
				Commands: commands,
				Fetcher:  nodeinstall.Fetcher{Logf: logf},
				Options:  nodeinstall.Options{Role: nodeinstall.Role(role), ServiceAddress: address, RequireInstanceData: !byo},
			}
			host := noderecovery.LocalHost{
				Disk:      noderecovery.Disk{},
				Commands:  commands,
				Installer: installer,
				Snapshots: noderecovery.AgentSnapshots{Agent: agent, Identity: identity},
			}
			executor := noderecovery.Executor{
				Disk:       noderecovery.Disk{},
				Host:       host,
				Authorizer: noderecovery.AgentAuthorization{Agent: agent, Now: time.Now},
				Identity:   identity,
				MachineID:  machine,
				BootID:     strings.TrimSpace(string(boot)),
				Now:        time.Now,
			}
			return (noderecovery.Worker{Agent: agent, Executor: executor, Once: once}).Run(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&address, "service-address", "", "TLS node API host:port")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Private machine credential file")
	cmd.Flags().StringVar(&caFile, "ca-file", "", "Optional node API CA file")
	cmd.Flags().StringVar(&machine, "machine-id", "", "Assigned immutable machine identity")
	cmd.Flags().StringVar(&role, "role", "", "Assigned server or worker role")
	cmd.Flags().BoolVar(&byo, "byo", false, "Use the bring-your-own installation policy")
	cmd.Flags().BoolVar(&once, "once", false, "Poll once and exit")
	return cmd
}
