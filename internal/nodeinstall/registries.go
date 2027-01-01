package nodeinstall

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"gopkg.in/yaml.v3"
)

// RegistriesPath tells k3s's containerd where else to look for images. k3s reads it only when it starts.
const RegistriesPath = "/etc/rancher/k3s/registries.yaml"

// mirroredRegistries hold the images Brimble pins, and must match the list of Heracle's release-catalog mirror. Docker
// Hub is left out: most customer images come from there, and each of their pulls would ask the mirror first.
var mirroredRegistries = []string{"registry.k8s.io", "quay.io", "ghcr.io"}

const registryRecordPath = "/var/lib/rancher/brimble/registry-mirror.json"

type registryRecord struct {
	FileHash string            `json:"file_hash,omitempty"`
	Added    map[string]string `json:"added,omitempty"`
	Pending  *registryChange   `json:"pending,omitempty"`
}

type registryChange struct {
	Before string         `json:"before"`
	After  string         `json:"after"`
	Next   registryRecord `json:"next"`
}

type registryMirror struct {
	Endpoint []string             `json:"endpoint" yaml:"endpoint,omitempty"`
	Other    map[string]yaml.Node `json:"-" yaml:",inline"`
}

type registriesConfig struct {
	Mirrors map[string]registryMirror `json:"mirrors" yaml:"mirrors,omitempty"`
	Other   map[string]yaml.Node      `json:"-" yaml:",inline"`
}

// writeRegistries removes only endpoints we added. A file we created is safe to delete while its hash still matches.
func (i Installer) writeRegistries(plan *nodepb.InstallPlan) (bool, error) {
	if plan.GetBringYourOwn() {
		return false, nil
	}
	mirror := plan.GetDownloadMirror()
	var previous registryRecord
	record := i.Files.Path(registryRecordPath)
	saved, err := os.ReadFile(record)
	if err == nil {
		if err := json.Unmarshal(saved, &previous); err != nil {
			return false, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	} else if mirror == "" {
		return false, nil
	}

	path := i.Files.Path(RegistriesPath)
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return false, errors.New("refusing to replace a non-regular registries.yaml")
	}
	data, err := os.ReadFile(path)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return false, err
	}
	current := ""
	if !missing {
		current = fmt.Sprintf("%x", sha256.Sum256(data))
	}
	if change := previous.Pending; change != nil {
		switch current {
		case change.After:
			previous = change.Next
		case change.Before:
			previous.Pending = nil
		default:
			return false, errors.New("registries.yaml changed during an interrupted mirror update; check the registry settings before retrying")
		}
	}
	owned := !missing && previous.FileHash == current
	if mirror == "" && (missing || owned) {
		if owned {
			if err := os.Remove(path); err != nil {
				return false, err
			}
		}
		return owned, os.Remove(record)
	}

	var config registriesConfig
	if !missing && !owned {
		decoder := yaml.NewDecoder(bytes.NewReader(data))
		if err := decoder.Decode(&config); err != nil && err != io.EOF {
			return false, errors.New("could not parse existing registries.yaml")
		}
		if decoder.Decode(new(yaml.Node)) != io.EOF {
			return false, errors.New("expected a single registries.yaml document")
		}
	}
	next := registryRecord{Added: config.updateMirrors(previous.Added, mirror)}
	var encoded []byte
	if missing || owned {
		encoded, err = json.MarshalIndent(config, "", "  ")
		next.FileHash = fmt.Sprintf("%x", sha256.Sum256(encoded))
	} else if len(next.Added) == 0 && len(previous.Added) == 0 && saved == nil {
		return false, nil
	} else {
		encoded, err = yaml.Marshal(config)
	}
	if err != nil {
		return false, err
	}
	if !bytes.Equal(data, encoded) {
		previous.Pending = &registryChange{Before: current, After: fmt.Sprintf("%x", sha256.Sum256(encoded)), Next: next}
		if err := i.saveRegistryRecord(previous); err != nil {
			return false, err
		}
	}
	changed, err := i.Files.Write(RegistriesPath, encoded, 0o600)
	if err != nil {
		return false, err
	}
	if len(next.Added) == 0 {
		return changed, os.Remove(record)
	}
	return changed, i.saveRegistryRecord(next)
}

func (i Installer) saveRegistryRecord(record registryRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = i.Files.Write(registryRecordPath, data, 0o600)
	return err
}

func (c *registriesConfig) updateMirrors(previous map[string]string, mirror string) map[string]string {
	if c.Mirrors == nil {
		c.Mirrors = make(map[string]registryMirror)
	}
	added := make(map[string]string)
	for _, registry := range mirroredRegistries {
		entry := c.Mirrors[registry]
		if old, ok := previous[registry]; ok {
			if index := slices.Index(entry.Endpoint, old); index >= 0 {
				entry.Endpoint = slices.Delete(entry.Endpoint, index, index+1)
			}
		}
		if endpoint := mirror + "/v2"; mirror != "" && !slices.Contains(entry.Endpoint, endpoint) {
			entry.Endpoint = append([]string{endpoint}, entry.Endpoint...)
			added[registry] = endpoint
		}
		if len(entry.Endpoint) == 0 && len(entry.Other) == 0 {
			delete(c.Mirrors, registry)
		} else {
			c.Mirrors[registry] = entry
		}
	}
	return added
}
