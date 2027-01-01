package ciliumegress

import (
	"encoding/base64"
	"encoding/json"
	"errors"
)

const LocalWebhookAddress = "127.0.0.1:9443"

func (s Snapshot) AdmissionConfigurations(service, namespace string, caPEM []byte) ([]byte, error) {
	if !name.MatchString(service) || !name.MatchString(namespace) || len(caPEM) == 0 {
		return nil, errors.New("webhook service identity and real CA are required")
	}
	return s.admissionConfigurations(service, namespace, caPEM)
}

func (s Snapshot) LocalAdmissionConfigurations(caPEM []byte) ([]byte, error) {
	if len(caPEM) == 0 {
		return nil, errors.New("webhook CA is required")
	}
	return s.admissionConfigurations("", "", caPEM)
}

func (s Snapshot) admissionConfigurations(service, namespace string, caPEM []byte) ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	bundle := base64.StdEncoding.EncodeToString(caPEM)
	entry := func(webhookName, path string, operations []string) map[string]any {
		client := map[string]any{"caBundle": bundle}
		if service == "" {
			client["url"] = "https://" + LocalWebhookAddress + path
		} else {
			client["service"] = map[string]any{"name": service, "namespace": namespace, "path": path, "port": 443}
		}
		return map[string]any{
			"name":                    webhookName,
			"admissionReviewVersions": []string{"v1"},
			"sideEffects":             "None",
			"failurePolicy":           "Fail",
			"matchPolicy":             "Equivalent",
			"timeoutSeconds":          5,
			"clientConfig":            client,
			"rules": []any{
				map[string]any{
					"operations":  operations,
					"apiGroups":   []string{""},
					"apiVersions": []string{"v1"},
					"resources":   []string{"pods"},
					"scope":       "Namespaced",
				},
			},
		}
	}
	mutating := make([]map[string]any, 0, len(s.Assignments))
	validating := make([]map[string]any, 0, len(s.Assignments)+2)
	for _, a := range s.Assignments {
		m := entry(a.ID+".classify.egress.brimble.io", "/mutate", []string{"CREATE"})
		m["reinvocationPolicy"] = "Never"
		m["namespaceSelector"] = map[string]any{"matchLabels": map[string]string{"kubernetes.io/metadata.name": a.Namespace}}
		m["objectSelector"] = map[string]any{"matchLabels": a.MatchLabels}
		mutating = append(mutating, m)
		v := entry(a.ID+".validate.egress.brimble.io", "/validate", []string{"CREATE", "UPDATE"})
		v["namespaceSelector"] = m["namespaceSelector"]
		v["objectSelector"] = m["objectSelector"]
		validating = append(validating, v)
	}
	reserved := entry("labels.egress.brimble.io", "/validate", []string{"CREATE", "UPDATE"})
	reserved["objectSelector"] = map[string]any{"matchExpressions": []any{map[string]any{"key": AssignmentLabel, "operator": "Exists"}}}
	validating = append(validating, reserved)
	policies := entry("policies.egress.brimble.io", "/validate", []string{"CREATE", "UPDATE", "DELETE"})
	policies["rules"] = []any{
		map[string]any{
			"operations":  []string{"CREATE", "UPDATE", "DELETE"},
			"apiGroups":   []string{"cilium.io"},
			"apiVersions": []string{"v2"},
			"resources":   []string{"ciliumegressgatewaypolicies", "ciliumnetworkpolicies"},
			"scope":       "*",
		},
	}
	policies["matchConditions"] = []any{
		map[string]any{
			"name":       "brimble-owned-name",
			"expression": "(object != null && object.metadata.name.startsWith('brimble-app-')) || (oldObject != null && oldObject.metadata.name.startsWith('brimble-app-'))",
		},
	}
	validating = append(validating, policies)
	return json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": []any{
		map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "MutatingWebhookConfiguration",
			"metadata":   map[string]string{"name": "brimble-egress"},
			"webhooks":   mutating,
		},
		map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingWebhookConfiguration",
			"metadata":   map[string]string{"name": "brimble-egress"},
			"webhooks":   validating,
		},
	}})
}
