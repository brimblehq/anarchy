package nodeinstall

import (
	"encoding/json"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"strings"
	"testing"
)

func TestServerConfigSeparatesWorkerCredential(t *testing.T) {
	p := &nodepb.InstallPlan{Role: "server-init", JoinToken: strings.Repeat("a", 64), AgentJoinToken: strings.Repeat("b", 64)}
	data, err := BuildConfig(healthyProbe(), p)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err = json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	if config["agent-token"] != p.AgentJoinToken || config["token"] != p.JoinToken || config["agent-token"] == config["token"] {
		t.Fatal("worker credential not separated")
	}
}
