package nodevolume

import (
	"context"
	"encoding/json"
	"fmt"
)

type Kubernetes interface {
	Run(context.Context, []byte, ...string) ([]byte, error)
}

type LocalVolumes struct {
	nodes, hosts map[string]bool
	Unplaced     bool
}

func (v LocalVolumes) OnNode(name string, labels map[string]string) bool {
	host := labels["kubernetes.io/hostname"]
	if host == "" {
		host = name
	}
	return v.nodes[name] || v.hosts[host]
}

type volumeSelector struct {
	Key, Operator string
	Values        []string
}

func targetValues(selectors []volumeSelector, key string) []string {
	var values []string
	for _, selector := range selectors {
		if selector.Key == key && selector.Operator == "In" {
			values = append(values, selector.Values...)
		}
	}
	return values
}

// A claimed disk can outlive the pods that use it, including an app scaled to zero.
func BoundLocal(ctx context.Context, k Kubernetes) (LocalVolumes, error) {
	data, err := k.Run(ctx, nil, "get", "pv", "-o", "json")
	if err != nil {
		return LocalVolumes{}, err
	}
	var volumes struct {
		Items []struct {
			Spec struct {
				Local        *struct{} `json:"local"`
				HostPath     *struct{} `json:"hostPath"`
				NodeAffinity struct {
					Required struct {
						NodeSelectorTerms []struct {
							MatchExpressions []volumeSelector `json:"matchExpressions"`
							MatchFields      []volumeSelector `json:"matchFields"`
						} `json:"nodeSelectorTerms"`
					} `json:"required"`
				} `json:"nodeAffinity"`
			} `json:"spec"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &volumes); err != nil {
		return LocalVolumes{}, fmt.Errorf("decode volumes: %w", err)
	}
	if volumes.Items == nil {
		return LocalVolumes{}, fmt.Errorf("missing persistent volume list")
	}
	result := LocalVolumes{nodes: make(map[string]bool), hosts: make(map[string]bool)}
	for _, volume := range volumes.Items {
		spec := volume.Spec
		if volume.Status.Phase != "Bound" || spec.Local == nil && spec.HostPath == nil {
			continue
		}
		terms := spec.NodeAffinity.Required.NodeSelectorTerms
		if len(terms) == 0 {
			result.Unplaced = true
		}
		for _, term := range terms {
			names := targetValues(term.MatchFields, "metadata.name")
			hosts := targetValues(term.MatchExpressions, "kubernetes.io/hostname")
			for _, name := range names {
				result.nodes[name] = true
			}
			for _, host := range hosts {
				result.hosts[host] = true
			}
			if len(names) == 0 && len(hosts) == 0 {
				result.Unplaced = true
			}
		}
	}
	return result, nil
}
