package cmd

import (
	"context"
	"time"

	"github.com/brimblehq/anarchy/internal/nodeagent"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

// stageAgentUpdate tries the region's copy of the archive once, then its original address.
func stageAgentUpdate(ctx context.Context, update *nodepb.AgentUpdate, mirror string, logf func(string, ...any)) error {
	archive := update.GetArchive()
	stage := func(source, address string) error {
		started := time.Now()
		if err := nodeagent.Stage(ctx, address, archive.GetSha256(), update.GetVersion(), false); err != nil {
			return err
		}
		logf("agent update %s staged from %s in %s", update.GetVersion(), source, time.Since(started).Round(10*time.Millisecond))
		return nil
	}
	if mirror != "" {
		err := stage("the regional copy", nodeinstall.MirrorFileURL(mirror, archive.GetSha256()))
		if err == nil {
			return nil
		}
		logf("agent update was not staged from the regional copy, trying its original address: %v", err)
	}
	return stage("its original address", archive.GetUrl())
}
