// Package nodestorage installs managed block storage without changing the CSI driver.
package nodestorage

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const (
	Namespace    = "brimble-system"
	Release      = "brimble-block-storage"
	ClassSecret  = "brimble-block-storage"
	ChartVersion = "0.2.2"
)

var componentNames = []string{
	"storage-controller",
	"storage-node",
	"storage-provisioner",
	"storage-attacher",
	"storage-resizer",
	"storage-registrar",
	"storage-liveness",
}

// pinnedVersion is X.Y.Z, or the commit a storage driver image was built from.
var pinnedVersion = regexp.MustCompile(`^(?:v?\d+\.\d+\.\d+(?:[-.][A-Za-z0-9.-]+)?|[0-9a-f]{7,40})$`)

var pinnedImage = regexp.MustCompile(`^[A-Za-z0-9./:_-]+:(?:v?\d+\.\d+\.\d+(?:[-.][A-Za-z0-9.-]+)?|[0-9a-f]{7,40}-(?:controller|node))@sha256:[a-f0-9]{64}$`)
var resourceName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)

func Supports(name string) bool {
	for _, supported := range append(append([]string{}, componentNames...), "storage-snapshotter", "storage-snapshot-controller") {
		if name == supported {
			return true
		}
	}
	return false
}

func validate(plan *nodepb.InstallPlan) (map[string]string, error) {
	if plan == nil || plan.GetPhase() != "components" || plan.GetBringYourOwn() || plan.GetStorage() == nil || plan.GetClusterId() == "" {
		return nil, fmt.Errorf("managed storage requires an assigned provisioned-cluster component plan")
	}
	config := plan.GetStorage()
	if !resourceName.MatchString(config.GetDriver()) || !resourceName.MatchString(config.GetStorageClass()) || len(config.GetSecretData()) == 0 {
		return nil, fmt.Errorf("managed storage requires driver, class and private credentials")
	}
	endpoint, err := url.Parse(config.GetSecretData()["NOBUS_API_URL"])
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, fmt.Errorf("storage API must use HTTPS without embedded credentials or query strings")
	}
	for parameter, env := range map[string]string{"project_id": "NOBUS_PROJECT_ID", "availability_zone": "NOBUS_AVAILABILITY_ZONE"} {
		value, named := config.GetParameters()[parameter]
		if config.GetSecretData()[env] == "" || named && value != config.GetSecretData()[env] {
			return nil, fmt.Errorf("storage class must match the assigned credential's project and zone")
		}
	}
	if len(config.GetSecretData()["NOBUS_API_KEY"]) < 16 {
		return nil, fmt.Errorf("assigned storage API credential is missing")
	}
	nodeKey := config.GetNodeSecretData()["NOBUS_API_KEY"]
	if len(nodeKey) < 16 || nodeKey == config.GetSecretData()["NOBUS_API_KEY"] {
		return nil, fmt.Errorf("nodes require a separate broker credential with no cloud permissions")
	}
	limit, err := strconv.ParseInt(config.GetNodeSecretData()["NOBUS_MAX_VOLUMES_PER_NODE"], 10, 64)
	if err != nil || limit <= 0 {
		return nil, fmt.Errorf("storage requires a confirmed positive per-node volume limit")
	}
	for _, key := range []string{"NOBUS_API_URL", "NOBUS_PROJECT_ID", "NOBUS_AVAILABILITY_ZONE"} {
		if config.GetNodeSecretData()[key] != config.GetSecretData()[key] {
			return nil, fmt.Errorf("node broker configuration differs from controller")
		}
	}
	for key := range config.GetParameters() {
		if strings.HasPrefix(key, "csi.storage.k8s.io/") {
			return nil, fmt.Errorf("storage parameters cannot override credential references")
		}
	}
	images := map[string]string{}
	for _, component := range plan.GetComponents() {
		if !Supports(component.GetName()) || images[component.GetName()] != "" || !pinnedImage.MatchString(component.GetImage()) || component.GetBundled() ||
			component.GetChart() != nil ||
			!pinnedVersion.MatchString(component.GetVersion()) ||
			!tagMatches(component) {
			return nil, fmt.Errorf("storage components require distinct versioned image pins")
		}
		images[component.GetName()] = component.GetImage()
	}
	expected := len(componentNames)
	if config.GetSnapshotsEnabled() {
		expected += 2
	}
	if len(images) != expected {
		return nil, fmt.Errorf("incomplete storage component assignment")
	}
	versions := map[string]string{}
	for _, c := range plan.GetComponents() {
		versions[c.GetName()] = strings.TrimPrefix(c.GetVersion(), "v")
	}
	if versions["storage-controller"] != versions["storage-node"] {
		return nil, fmt.Errorf("storage driver versions differ")
	}
	return images, nil
}

func tagMatches(component *nodepb.Component) bool {
	image, _, _ := strings.Cut(component.GetImage(), "@")
	tag := strings.TrimPrefix(image[strings.LastIndex(image, ":")+1:], "v")
	version := strings.TrimPrefix(component.GetVersion(), "v")
	if tag == version {
		return true
	}
	return component.GetName() == "storage-controller" && tag == version+"-controller" || component.GetName() == "storage-node" && tag == version+"-node"
}
