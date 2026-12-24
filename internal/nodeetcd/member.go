package nodeetcd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
)

type member struct {
	ID         uint64   `json:"ID"`
	Learner    bool     `json:"isLearner"`
	PeerURLs   []string `json:"peerURLs"`
	ClientURLs []string `json:"clientURLs"`
}

func localArgs(args ...string) []string {
	base := append([]string{"--endpoints=" + LocalEndpoint}, TLSArgs(func(path string) string { return path })...)
	return append(append(base, args...), "-w", "json")
}

// DeadMember returns the id of the dead control plane's member, or "" when it has none. The member is found by the
// address it was added with, which is set even if it never started. It fails when that member still answers, or when
// the others are not a healthy majority with and without it: removing it could then cost the cluster its data.
func DeadMember(ctx context.Context, commands Commands, nodeIP string) (string, error) {
	data, err := commands.Run(ctx, Etcdctl, localArgs("member", "list")...)
	if err != nil {
		return "", fmt.Errorf("list etcd members: %w", err)
	}
	var list struct {
		Members []member `json:"members"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return "", fmt.Errorf("read etcd members: %w", err)
	}
	// It exits with an error when any member is down, which is expected here; its output still covers every member.
	data, err = commands.Run(ctx, Etcdctl, localArgs("endpoint", "health", "--cluster")...)
	if len(data) == 0 && err != nil {
		return "", fmt.Errorf("check etcd members: %w", err)
	}
	var endpoints []struct {
		Endpoint string `json:"endpoint"`
		Health   bool   `json:"health"`
	}
	if err := json.Unmarshal(data, &endpoints); err != nil {
		return "", fmt.Errorf("read etcd health: %w", err)
	}
	answering := map[string]bool{}
	for _, endpoint := range endpoints {
		answering[endpoint.Endpoint] = endpoint.Health
	}
	dead, voters, healthy := "", 0, 0
	for _, current := range list.Members {
		up := false
		for _, address := range current.ClientURLs {
			up = up || answering[address]
		}
		if nodeIP != "" && current.at(nodeIP) {
			if up {
				return "", errors.New("the control plane's etcd member still answers, so it is not dead")
			}
			if dead != "" {
				return "", errors.New("two etcd members have the dead control plane's address")
			}
			dead = strconv.FormatUint(current.ID, 16)
			if !current.Learner {
				voters++
			}
			continue
		}
		if current.Learner {
			continue
		}
		voters++
		if up {
			healthy++
		}
	}
	// voters still counts the dead one, so this majority also holds once it is gone.
	if healthy*2 <= voters {
		return "", fmt.Errorf("only %d of %d etcd voters are healthy; a majority is needed to replace a control plane", healthy, voters)
	}
	return dead, nil
}

func (m member) at(ip string) bool {
	want := net.ParseIP(ip)
	for _, raw := range m.PeerURLs {
		parsed, err := url.Parse(raw)
		if err == nil && want != nil && want.Equal(net.ParseIP(parsed.Hostname())) {
			return true
		}
	}
	return false
}

// RemoveDeadMember takes the dead control plane's member out of etcd. It does nothing when the member is already gone.
func RemoveDeadMember(ctx context.Context, commands Commands, nodeIP string) error {
	id, err := DeadMember(ctx, commands, nodeIP)
	if err != nil || id == "" {
		return err
	}
	if _, err := commands.Run(ctx, Etcdctl, localArgs("member", "remove", id)...); err != nil {
		return fmt.Errorf("remove the dead etcd member: %w", err)
	}
	return nil
}
