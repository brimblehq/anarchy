package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/brimblehq/anarchy/internal/nodebaseline"
	"github.com/spf13/cobra"
)

func newNodeBaselineCmd() *cobra.Command {
	var apply, boot, verify, byo, profile bool
	c := &cobra.Command{
		Use:   "baseline",
		Short: "Apply/verify the managed OS baseline or inspect a customer-owned host",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			count := 0
			for _, v := range []bool{apply, boot, verify, profile} {
				if v {
					count++
				}
			}
			if count > 1 {
				return fmt.Errorf("choose only one baseline action")
			}
			if profile {
				_, err := cmd.OutOrStdout().Write(nodebaseline.Profile())
				return err
			}
			e := nodebaseline.Engine{}
			if count == 0 {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(e.Diagnose(cmd.Context(), byo))
			}
			if byo {
				return fmt.Errorf("managed baseline actions cannot run in bring-your-own inspection mode")
			}
			if runtime.GOOS != "linux" || os.Geteuid() != 0 {
				return fmt.Errorf("managed baseline actions require root on Linux")
			}
			cfg, err := e.Load()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Minute)
			defer cancel()
			if apply {
				err = e.Apply(ctx, cfg)
			} else {
				err = e.Verify(ctx, cfg, boot)
			}
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(e.Observe(false))
		},
	}
	c.Flags().BoolVar(&profile, "profile", false, "Print the embedded versioned policy without inspecting or changing a host")
	c.Flags().BoolVar(&byo, "bring-your-own", false, "Inspect customer-owned policy without changing it")
	c.Flags().BoolVar(&apply, "apply", false, "Apply the trusted managed-node configuration before Kubernetes installation")
	c.Flags().BoolVar(&boot, "boot", false, "Verify persisted policy and restore owned firewall/kernel settings on boot")
	c.Flags().BoolVar(&verify, "verify", false, "Verify applied managed configuration without repairs")
	return c
}
