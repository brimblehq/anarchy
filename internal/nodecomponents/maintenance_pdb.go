package nodecomponents

import (
	"context"
	"encoding/json"
	"slices"
)

type budgetSelector struct {
	MatchLabels      map[string]string `json:"matchLabels"`
	MatchExpressions []struct {
		Key      string   `json:"key"`
		Operator string   `json:"operator"`
		Values   []string `json:"values"`
	} `json:"matchExpressions"`
}

func (s budgetSelector) matches(labels map[string]string) bool {
	for key, value := range s.MatchLabels {
		if actual, ok := labels[key]; !ok || actual != value {
			return false
		}
	}
	for _, expression := range s.MatchExpressions {
		value, exists := labels[expression.Key]
		switch expression.Operator {
		case "In":
			if !exists || !slices.Contains(expression.Values, value) {
				return false
			}
		case "NotIn":
			if exists && slices.Contains(expression.Values, value) {
				return false
			}
		case "Exists":
			if !exists {
				return false
			}
		case "DoesNotExist":
			if exists {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func blockingBudgets(ctx context.Context, k Kubectl, node string) []string {
	podData, err := k.Run(ctx, nil, "get", "pods", "-A", "--field-selector", "spec.nodeName="+node, "-o", "json")
	if err != nil {
		return nil
	}
	var pods struct {
		Items []struct {
			Metadata struct {
				Namespace string            `json:"namespace"`
				Labels    map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if json.Unmarshal(podData, &pods) != nil {
		return nil
	}
	budgetData, err := k.Run(ctx, nil, "get", "pdb", "-A", "-o", "json")
	if err != nil {
		return nil
	}
	var budgets struct {
		Items []struct {
			Metadata struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Selector *budgetSelector `json:"selector"`
			} `json:"spec"`
			Status struct {
				DisruptionsAllowed int `json:"disruptionsAllowed"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(budgetData, &budgets) != nil {
		return nil
	}
	var names []string
	for _, budget := range budgets.Items {
		if budget.Status.DisruptionsAllowed > 0 || budget.Spec.Selector == nil {
			continue
		}
		for _, pod := range pods.Items {
			if pod.Metadata.Namespace == budget.Metadata.Namespace && budget.Spec.Selector.matches(pod.Metadata.Labels) {
				names = append(names, budget.Metadata.Namespace+"/"+budget.Metadata.Name)
				break
			}
		}
	}
	slices.Sort(names)
	return names
}
