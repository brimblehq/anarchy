package nodeinstall

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodeaccess"
	"github.com/brimblehq/anarchy/internal/nodenetguard"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

// Manifest-based admission control (KEP-5793) is the default way Brimble's policies are enforced.
// The API-created copies kept by nodeaccess.Worker are the fallback for clusters without it.
const (
	AdmissionConfigPath = "/var/lib/rancher/k3s/server/brimble-admission-config.json"
	// The API server loads every .yaml/.yml/.json file directly in this directory, so it holds
	// only the policy file. Files.Write's temporary files have no extension and are not loaded.
	StaticPolicyDir  = "/var/lib/rancher/k3s/server/brimble-admission-policies"
	StaticPolicyPath = StaticPolicyDir + "/brimble-policies.json"
	// Mutations have a directory of their own: each plugin refuses files holding the other's kinds.
	StaticMutationDir  = "/var/lib/rancher/k3s/server/brimble-admission-mutations"
	StaticMutationPath = StaticMutationDir + "/brimble-mutations.json"
	staticGate         = "ManifestBasedAdmissionControlConfig"
)

// staticAdmission reports whether this Kubernetes version can load admission policies from files,
// and whether the feature gate has to be turned on. The gate is alpha (off) in 1.36 and on by
// default from 1.37, so it is only passed where it is needed: passing a gate after Kubernetes
// removes it stops the API server from starting. Recheck this on every Kubernetes version bump.
func staticAdmission(version string) (supported, gate bool) {
	parts := strings.Split(version, ".")
	if len(parts) < 2 || parts[0] != "1" {
		return false, false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || minor < 36 {
		return false, false
	}
	return true, minor == 36
}

func admissionConfig(version string) []byte {
	plugins := []any{map[string]any{
		"name": "PodSecurity",
		"configuration": map[string]any{
			"apiVersion": "pod-security.admission.config.k8s.io/v1",
			"kind":       "PodSecurityConfiguration",
			"defaults": map[string]string{
				"enforce": "baseline", "enforce-version": "latest",
				"audit": "baseline", "audit-version": "latest",
				"warn": "baseline", "warn-version": "latest",
			},
			"exemptions": map[string]any{"usernames": []string{}, "runtimeClasses": []string{}, "namespaces": nodenetguard.ExemptNamespaces},
		},
	}}
	if supported, _ := staticAdmission(version); supported {
		for _, plugin := range []struct{ name, dir string }{
			{"ValidatingAdmissionPolicy", StaticPolicyDir},
			{"MutatingAdmissionPolicy", StaticMutationDir},
		} {
			plugins = append(plugins, map[string]any{
				"name": plugin.name,
				"configuration": map[string]any{
					"apiVersion":         "apiserver.config.k8s.io/v1",
					"kind":               plugin.name + "Configuration",
					"staticManifestsDir": plugin.dir,
				},
			})
		}
	}
	data, _ := json.MarshalIndent(map[string]any{
		"apiVersion": "apiserver.config.k8s.io/v1",
		"kind":       "AdmissionConfiguration",
		"plugins":    plugins,
	}, "", "  ")
	return data
}

// writeStaticRules writes the files the API server loads. It reloads changed ones without a restart.
func (i Installer) writeStaticRules(dedicated bool) error {
	policies, err := nodeaccess.StaticPolicies(dedicated)
	if err != nil {
		return err
	}
	mutations, err := nodeaccess.StaticMutations()
	if err != nil {
		return err
	}
	if _, err := i.Files.Write(StaticPolicyPath, policies, 0o600); err != nil {
		return err
	}
	_, err = i.Files.Write(StaticMutationPath, mutations, 0o600)
	return err
}

// installAdmission writes the admission rules and the config that loads them. It must come before the k3s config:
// an API server pointed at a missing or invalid file will not start.
func (i Installer) installAdmission(plan *nodepb.InstallPlan) (changed bool, err error) {
	if supported, _ := staticAdmission(plan.GetKubernetesVersion()); supported {
		if err := i.writeStaticRules(plan.GetDedicatedControlPlane()); err != nil {
			return false, err
		}
	}
	return i.Files.Write(AdmissionConfigPath, admissionConfig(plan.GetKubernetesVersion()), 0o600)
}
