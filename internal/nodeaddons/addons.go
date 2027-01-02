// Package nodeaddons installs, observes and removes the optional add-ons a customer turns on for a cluster. Ingress,
// cert-manager, metrics-server, local-path and Hubble relay have their own installers here. Every other add-on is one Helm
// chart, described by the assignment.
package nodeaddons

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const (
	Metrics     = "metrics-server"
	Local       = "local-path"
	Relay       = "hubble-relay"
	Provisioner = "local-path-provisioner"
	Helper      = "local-path-helper"
	Ingress     = "ingress"
	CertManager = "cert-manager"

	IngressCRDChart = "ingress-crd-chart"
	IngressChart    = "ingress-chart"
	IngressImage    = "ingress-traefik"

	CertManagerChart      = "cert-manager-chart"
	CertManagerController = "cert-manager-controller"
	CertManagerWebhook    = "cert-manager-webhook"
	CertManagerCAInjector = "cert-manager-cainjector"
	CertManagerACMESolver = "cert-manager-acmesolver"
)

// Groups lists every component of the add-ons with their own installer. An add-on is installed or removed as one whole group.
var Groups = map[string][]string{
	Metrics: {Metrics}, Local: {Provisioner, Helper}, Relay: {Relay},
	Ingress:     {IngressCRDChart, IngressChart, IngressImage},
	CertManager: {CertManagerChart, CertManagerController, CertManagerWebhook, CertManagerCAInjector, CertManagerACMESolver},
}

var groupOf = func() map[string]string {
	m := map[string]string{}
	for addon, names := range Groups {
		for _, name := range names {
			m[name] = addon
		}
	}
	return m
}()

var identity = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,252}$`)
var hashPin = regexp.MustCompile(`^[a-f0-9]{64}$`)
var digestImage = regexp.MustCompile(`^[a-zA-Z0-9./_-]+:[a-zA-Z0-9._-]+@sha256:[a-f0-9]{64}$`)
var bundledImage = regexp.MustCompile(`^[a-zA-Z0-9./_-]+:[a-zA-Z0-9._-]+$`)

func Supports(plan *nodepb.InstallPlan, name string) bool { return AddonOf(plan, name) != "" }

// AddonOf names the add-on a component belongs to, or "" for other components.
func AddonOf(plan *nodepb.InstallPlan, name string) string {
	if addon := groupOf[name]; addon != "" {
		return addon
	}
	for _, addon := range plan.GetChartAddons() {
		if slices.Contains(chartComponents(addon), name) {
			return addon.GetName()
		}
	}
	return ""
}

// chartOf names the component that pins the chart of a component's add-on, or "" when the plan doesn't describe that add-on.
func chartOf(plan *nodepb.InstallPlan, name string) string {
	return chartAddon(plan, AddonOf(plan, name)).GetComponent()
}

func groupComponents(plan *nodepb.InstallPlan, addon string) []string {
	if names := Groups[addon]; names != nil {
		return names
	}
	return chartComponents(chartAddon(plan, addon))
}

type selection struct {
	addons     map[string]bool
	components map[string]*nodepb.Component
}

func (s selection) has(addon string) bool { return s.addons[addon] }

func validate(plan *nodepb.InstallPlan) (selection, error) {
	if plan == nil || plan.GetPhase() != "components" || len(plan.GetComponents()) == 0 || !identity.MatchString(plan.GetClusterId()) {
		return selection{}, fmt.Errorf("a cluster-bound add-on assignment is required")
	}
	if err := validateCharts(plan); err != nil {
		return selection{}, err
	}
	s := selection{addons: map[string]bool{}, components: map[string]*nodepb.Component{}}
	for _, c := range plan.GetComponents() {
		if !Supports(plan, c.GetName()) || s.components[c.GetName()] != nil {
			return selection{}, fmt.Errorf("invalid or duplicate add-on component")
		}
		if err := validatePin(plan, c); err != nil {
			return selection{}, err
		}
		s.components[c.GetName()] = c
		s.addons[AddonOf(plan, c.GetName())] = true
	}
	for addon := range s.addons {
		if plan.GetBringYourOwn() && (optional(addon) || chartAddon(plan, addon) != nil) {
			return selection{}, fmt.Errorf("managed %s is unavailable on bring-your-own clusters", addon)
		}
		for _, name := range groupComponents(plan, addon) {
			if s.components[name] == nil {
				return selection{}, fmt.Errorf("add-on %s must be assigned as one complete group", addon)
			}
		}
	}
	if s.has(Ingress) &&
		strings.TrimPrefix(s.components[IngressCRDChart].GetVersion(), "v") != strings.TrimPrefix(s.components[IngressChart].GetVersion(), "v") {
		return selection{}, fmt.Errorf("ingress chart and CRD chart versions differ")
	}
	if s.has(CertManager) {
		version := s.components[CertManagerChart].GetVersion()
		for _, name := range Groups[CertManager][1:] {
			if s.components[name].GetVersion() != version {
				return selection{}, fmt.Errorf("cert-manager images must match the chart version")
			}
		}
	}
	return s, nil
}

func validatePin(plan *nodepb.InstallPlan, c *nodepb.Component) error {
	if c.GetVersion() == "" {
		return fmt.Errorf("add-on component %s requires a version", c.GetName())
	}
	switch c.GetName() {
	case IngressCRDChart, IngressChart, CertManagerChart, chartOf(plan, c.GetName()):
		if c.GetChart() == nil || !hashPin.MatchString(c.GetChart().GetSha256()) || c.GetImage() != "" {
			return fmt.Errorf("add-on chart %s requires a SHA-256 pin", c.GetName())
		}
	case IngressImage, Metrics, Provisioner, Helper:
		// Traefik's image comes inside the checksum-pinned k3s airgap bundle, like k3s's own Traefik.
		if !c.GetBundled() || !bundledImage.MatchString(c.GetImage()) || !strings.HasSuffix(c.GetImage(), ":"+c.GetVersion()) {
			return fmt.Errorf("expected a versioned image from the pinned k3s bundle")
		}
	default:
		if c.GetBundled() || !digestImage.MatchString(c.GetImage()) || !strings.Contains(c.GetImage(), ":"+c.GetVersion()+"@sha256:") {
			return fmt.Errorf("add-on image %s must be pinned by digest", c.GetName())
		}
	}
	return nil
}

// ValidateRemoval accepts only whole add-on groups that this assignment does not also install.
func ValidateRemoval(plan *nodepb.InstallPlan, names []string) (map[string]bool, error) {
	if plan == nil || plan.GetPhase() != "components" || !identity.MatchString(plan.GetClusterId()) {
		return nil, fmt.Errorf("a cluster-bound removal assignment is required")
	}
	if err := validateCharts(plan); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	addons := map[string]bool{}
	for _, name := range names {
		if !Supports(plan, name) || seen[name] {
			return nil, fmt.Errorf("unsupported or duplicate add-on removal")
		}
		seen[name] = true
		addons[AddonOf(plan, name)] = true
	}
	for addon := range addons {
		if plan.GetBringYourOwn() && optional(addon) {
			return nil, fmt.Errorf("cannot remove bundled components on bring-your-own clusters")
		}
		for _, name := range groupComponents(plan, addon) {
			if !seen[name] {
				return nil, fmt.Errorf("add-on %s must be removed as one complete group", addon)
			}
		}
	}
	for _, c := range plan.GetComponents() {
		if addons[AddonOf(plan, c.GetName())] {
			return nil, fmt.Errorf("an add-on cannot be installed and removed by the same assignment")
		}
	}
	return addons, nil
}

func ownership(cluster, addon string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by": "brimble",
		"brimble.app/cluster":          cluster,
		"brimble.app/component":        "addon",
		"brimble.app/addon":            addon,
	}
}

func ownerSelector(cluster, addon string) string {
	return "brimble.app/cluster=" + cluster + ",brimble.app/component=addon,brimble.app/addon=" + addon
}
