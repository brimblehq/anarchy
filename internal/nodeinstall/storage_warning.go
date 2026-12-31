package nodeinstall

import "github.com/brimblehq/anarchy/internal/nodepb"

// DefaultStorageClass admission runs before validation. An omitted class at
// this point means no default was assigned. Keep static binding possible.
func (i Installer) installStorageWarning(p *nodepb.InstallPlan) error {
	if p.GetBringYourOwn() || p.GetManagedStorage() {
		return nil
	}
	_, err := i.Files.Write("/var/lib/rancher/k3s/server/manifests/brimble-storage-warning.yaml", []byte(storageWarning), 0600)
	return err
}

const storageWarning = `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: brimble-storage-warning
spec:
  failurePolicy: Ignore
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: ["v1"]
      operations: ["CREATE"]
      resources: ["persistentvolumeclaims"]
  validations:
  - expression: "has(object.spec.storageClassName) || has(object.spec.volumeName) || has(object.spec.selector)"
    message: "No default StorageClass was assigned. This claim will stay Pending unless a matching volume exists. Enable local-path or specify a storage class."
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: brimble-storage-warning
spec:
  policyName: brimble-storage-warning
  validationActions: [Warn]
`
