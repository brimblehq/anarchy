package nodestorage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// chartArchive packages Brimble's deployment, not a modified upstream driver chart.
// Its contents ship in the checksum-pinned CLI and carry their own chart version.
func chartArchive() ([]byte, error) {
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	tw := tar.NewWriter(gz)
	files := []struct{ name, data string }{
		{
			"Chart.yaml",
			"apiVersion: v2\nname: brimble-block-storage\nversion: " + ChartVersion + "\ndescription: Brimble managed CSI installation\ntype: application\n",
		},
		{"templates/resources.yaml", "{{ .Values.resources | toJson }}\n"},
	}
	for _, file := range files {
		if err := tw.WriteHeader(&tar.Header{Name: Release + "/" + file.name, Mode: 0o644, Size: int64(len(file.data))}); err != nil {
			return nil, fmt.Errorf("write managed storage chart: %w", err)
		}
		if _, err := tw.Write([]byte(file.data)); err != nil {
			return nil, fmt.Errorf("write managed storage template: %w", err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("finish managed storage chart: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("compress managed storage chart: %w", err)
	}
	return buffer.Bytes(), nil
}

func chartResource(plan *nodepb.InstallPlan) ([]byte, error) {
	resources, err := Resources(plan)
	if err != nil {
		return nil, err
	}
	archive, err := chartArchive()
	if err != nil {
		return nil, err
	}
	values, err := json.Marshal(object{"resources": resources})
	if err != nil {
		return nil, fmt.Errorf("encode managed storage values: %w", err)
	}
	meta := metadata(Release, plan.GetClusterId(), true)
	meta["namespace"] = "kube-system"
	return json.Marshal(object{"apiVersion": "helm.cattle.io/v1", "kind": "HelmChart", "metadata": meta,
		"spec": object{
			"chart":           Release,
			"version":         ChartVersion,
			"targetNamespace": Namespace,
			"chartContent":    base64.StdEncoding.EncodeToString(archive),
			"valuesContent":   string(values),
		}})
}
