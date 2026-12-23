package nodeaddons

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

type object = map[string]any

// Names follow k3s's own Traefik install, so k3s docs keep working: Deployment and Service kube-system/traefik,
// IngressClass traefik. The HelmCharts carry a brimble- prefix so k3s's "disable: traefik" cleanup never owns them.
const (
	helmNamespace       = "kube-system"
	ingressCRDRelease   = "brimble-traefik-crd"
	ingressRelease      = "brimble-traefik"
	ingressNamespace    = "kube-system"
	ingressName         = "traefik"
	ingressClass        = "traefik"
	certManagerRelease  = "brimble-cert-manager"
	// Brimble-owned: cert-manager can read every Secret, so nobody but Brimble may run pods or issue tokens as it.
	CertManagerNS       = "brimble-cert-manager"
	certManagerName     = "cert-manager"
	IssuerProduction    = "letsencrypt"
	IssuerStaging       = "letsencrypt-staging"
	letsEncryptURL      = "https://acme-v02.api.letsencrypt.org/directory"
	letsEncryptStageURL = "https://acme-staging-v02.api.letsencrypt.org/directory"
)

// ingressInstance is the chart's app.kubernetes.io/instance label: "<release>-<namespace>".
const ingressInstance = ingressRelease + "-" + ingressNamespace

func chartLabel(name, version string) string {
	label := strings.ReplaceAll(name+"-"+version, "+", "_")
	if len(label) > 63 {
		label = strings.TrimSuffix(label[:63], "-")
	}
	return label
}

func helmChart(cluster, addon, release, chartName, targetNamespace string, c *nodepb.Component, data []byte, values object) ([]byte, error) {
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("encode %s values: %w", addon, err)
	}
	labels := ownership(cluster, addon)
	labels["brimble.app/addon-release"] = release
	return json.Marshal(object{"apiVersion": "helm.cattle.io/v1", "kind": "HelmChart",
		"metadata": object{"name": release, "namespace": helmNamespace, "labels": labels},
		"spec": object{"chart": chartName, "version": c.GetVersion(), "targetNamespace": targetNamespace,
			"chartContent": base64.StdEncoding.EncodeToString(data), "valuesContent": string(encoded)}})
}

func splitTag(image string) (string, string, error) {
	withoutDigest, _, _ := strings.Cut(image, "@")
	colon := strings.LastIndex(withoutDigest, ":")
	if colon < 0 || strings.Contains(withoutDigest[colon:], "/") {
		return "", "", fmt.Errorf("image %s requires a version tag", image)
	}
	return withoutDigest[:colon], withoutDigest[colon+1:], nil
}

func renderIngressCRDs(cluster string, c *nodepb.Component, data []byte) ([]byte, error) {
	return helmChart(cluster, Ingress, ingressCRDRelease, "traefik-crd", ingressNamespace, c, data, object{})
}

func ingressValues(image *nodepb.Component) (object, error) {
	repository, tag, err := splitTag(image.GetImage())
	if err != nil {
		return nil, err
	}
	return object{
		"fullnameOverride": ingressName,
		// The bundled image is already on every node; the chart joins repository and tag without a registry prefix.
		"image":  object{"repository": repository, "tag": tag},
		"global": object{"checkNewVersion": false, "sendAnonymousUsage": false},
		// Two replicas on different nodes when there are enough, so one node going down keeps traffic flowing.
		"deployment":          object{"replicas": 2},
		"podDisruptionBudget": object{"enabled": true, "maxUnavailable": 1},
		"topologySpreadConstraints": []any{object{"maxSkew": 1, "topologyKey": "kubernetes.io/hostname", "whenUnsatisfiable": "ScheduleAnyway",
			"labelSelector": object{"matchLabels": object{"app.kubernetes.io/name": ingressName, "app.kubernetes.io/instance": ingressInstance}}}},
		"resources":         object{"requests": object{"cpu": "100m", "memory": "128Mi"}, "limits": object{"memory": "512Mi"}},
		"priorityClassName": "system-cluster-critical",
		"providers":         object{"kubernetesIngress": object{"publishedService": object{"enabled": true}}},
		"ingressClass":      object{"enabled": true, "isDefaultClass": true, "name": ingressClass},
	}, nil
}

func renderIngress(cluster string, chart *nodepb.Component, data []byte, image *nodepb.Component) ([]byte, error) {
	values, err := ingressValues(image)
	if err != nil {
		return nil, err
	}
	return helmChart(cluster, Ingress, ingressRelease, "traefik", ingressNamespace, chart, data, values)
}

func pinnedImage(c *nodepb.Component) (object, error) {
	repository, tag, err := splitTag(c.GetImage())
	if err != nil {
		return nil, err
	}
	_, digest, _ := strings.Cut(c.GetImage(), "@")
	return object{"repository": repository, "tag": tag, "digest": digest}, nil
}

func certManagerValues(s selection) (object, error) {
	images := map[string]object{}
	for _, name := range Groups[CertManager][1:] {
		image, err := pinnedImage(s.components[name])
		if err != nil {
			return nil, err
		}
		images[name] = image
	}
	return object{
		"fullnameOverride": certManagerName,
		// keep: true leaves the CRDs, and so the customer's Certificates and Issuers, when the add-on is turned off.
		"crds":            object{"enabled": true, "keep": true},
		"startupapicheck": object{"enabled": false},
		"image":           images[CertManagerController],
		"resources":       object{"requests": object{"cpu": "50m", "memory": "128Mi"}, "limits": object{"memory": "512Mi"}},
		"webhook": object{"image": images[CertManagerWebhook], "replicaCount": 2, "podDisruptionBudget": object{"enabled": true, "maxUnavailable": 1},
			"resources": object{"requests": object{"cpu": "20m", "memory": "64Mi"}, "limits": object{"memory": "256Mi"}}},
		"cainjector": object{"image": images[CertManagerCAInjector],
			"resources": object{"requests": object{"cpu": "20m", "memory": "128Mi"}, "limits": object{"memory": "512Mi"}}},
		"acmesolver": object{"image": images[CertManagerACMESolver]},
	}, nil
}

func certManagerBase(cluster string) ([]byte, error) {
	return json.Marshal(object{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": CertManagerNS, "labels": ownership(cluster, CertManager)}})
}

func renderCertManager(cluster string, s selection, data []byte) ([]byte, error) {
	values, err := certManagerValues(s)
	if err != nil {
		return nil, err
	}
	return helmChart(cluster, CertManager, certManagerRelease, "cert-manager", CertManagerNS, s.components[CertManagerChart], data, values)
}

// renderIssuers gives every cluster ready-to-use Let's Encrypt issuers that answer HTTP-01 through the ingress add-on.
// Customers point an Ingress at one with the cert-manager.io/cluster-issuer annotation.
func renderIssuers(cluster string) ([]byte, error) {
	issuer := func(name, server string) object {
		return object{"apiVersion": "cert-manager.io/v1", "kind": "ClusterIssuer", "metadata": object{"name": name, "labels": ownership(cluster, CertManager)},
			"spec": object{"acme": object{"server": server, "privateKeySecretRef": object{"name": name + "-account-key"},
				"solvers": []any{object{"http01": object{"ingress": object{"ingressClassName": ingressClass}}}}}}}
	}
	return json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": []any{issuer(IssuerProduction, letsEncryptURL), issuer(IssuerStaging, letsEncryptStageURL)}})
}
