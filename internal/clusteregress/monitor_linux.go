//go:build linux

package clusteregress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/brimblehq/anarchy/internal/ciliumegress"
	"github.com/brimblehq/anarchy/internal/egressnet"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
)

// probePods measures an already-started pod's real route. It is read-only: no CNI
// hook, namespace mutation, customer image modification or startup dependency.
// The namespace is opened/pinned before the child starts, avoiding PID reuse.
func probePods(ctx context.Context, commands egressnet.Commands, c Config, logf func(string, ...any)) (map[string]bool, error) {
	consumed := map[string]bool{}

	if len(c.MonitorAssignments) == 0 {
		return consumed, nil
	}
	data, err := commands.Run(ctx, nil, nodeinstall.BinaryPath, "crictl", "pods", "--state", "Ready", "-o", "json")
	if err != nil {
		return consumed, err
	}
	var list struct {
		Items []struct {
			ID       string                                `json:"id"`
			Metadata struct{ UID, Name, Namespace string } `json:"metadata"`
		} `json:"items"`
	}
	if json.Unmarshal(data, &list) != nil {
		return consumed, errors.New("invalid sandbox inventory")
	}
	validID := regexp.MustCompile(`^[a-f0-9]{32,128}$`)
	if len(list.Items) == 0 {
		return consumed, nil
	}
	checked := 0
	for n := 0; n < len(list.Items) && checked < 2; n++ {
		sandbox := list.Items[(n+int(time.Now().Unix()/15*2%int64(len(list.Items))))%len(list.Items)]
		if !validID.MatchString(sandbox.ID) {
			continue
		}
		relevant := false
		for _, a := range c.MonitorAssignments {
			if a.Namespace == sandbox.Metadata.Namespace {
				relevant = true
			}
		}
		if !relevant {
			continue
		}
		checked++
		// The node's own kubelet credential is restricted to its pods. Do not
		// copy an administrator kubeconfig onto workers or customer containers.
		data, err = commands.Run(
			ctx,
			nil,
			nodeinstall.BinaryPath,
			"kubectl",
			"--kubeconfig",
			"/var/lib/rancher/k3s/agent/kubelet.kubeconfig",
			"--request-timeout=3s",
			"-n",
			sandbox.Metadata.Namespace,
			"get",
			"pod",
			sandbox.Metadata.Name,
			"--ignore-not-found=true",
			"-o",
			"json",
		)
		if err != nil {
			return consumed, err
		}
		if strings.TrimSpace(string(data)) == "" {
			continue
		}
		var pod struct {
			Metadata struct {
				UID, Namespace    string
				Labels            map[string]string
				DeletionTimestamp *string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				NodeName    string `json:"nodeName"`
				HostNetwork bool   `json:"hostNetwork"`
			} `json:"spec"`
			Status struct {
				Init []struct {
					Name  string
					State struct {
						Terminated *struct {
							ExitCode int `json:"exitCode"`
						} `json:"terminated"`
					} `json:"state"`
				} `json:"initContainerStatuses"`
			} `json:"status"`
		}
		if json.Unmarshal(data, &pod) != nil || pod.Metadata.UID != sandbox.Metadata.UID || pod.Metadata.Namespace != sandbox.Metadata.Namespace ||
			pod.Spec.NodeName != c.Node ||
			pod.Spec.HostNetwork ||
			pod.Metadata.DeletionTimestamp != nil {
			continue
		}
		started := false
		for _, init := range pod.Status.Init {
			if init.Name == ciliumegress.GuardName && init.State.Terminated != nil && init.State.Terminated.ExitCode == 0 {
				started = true
			}
		}
		if !started {
			continue
		}
		var selected *MonitorAssignment
		for i := range c.MonitorAssignments {
			a := &c.MonitorAssignments[i]
			if a.ID == pod.Metadata.Labels[ciliumegress.AssignmentLabel] && a.Namespace == pod.Metadata.Namespace {
				selected = a
			}
		}
		if selected == nil {
			continue
		}
		data, err = commands.Run(ctx, nil, nodeinstall.BinaryPath, "crictl", "inspectp", sandbox.ID)
		if err != nil {
			continue
		}
		var status struct {
			Status struct {
				ID, State string
				Metadata  struct{ UID, Name, Namespace string }
			}
			Info struct {
				PID int `json:"pid"`
			}
		}
		if json.Unmarshal(data, &status) != nil || status.Status.ID != sandbox.ID || status.Status.State != "SANDBOX_READY" ||
			status.Status.Metadata.UID != pod.Metadata.UID ||
			status.Info.PID <= 1 {
			continue
		}
		ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", status.Info.PID))
		if err != nil {
			continue
		}
		var st syscall.Stat_t
		if syscall.Fstat(int(ns.Fd()), &st) != nil {
			_ = ns.Close()
			continue
		}
		// A recycled PID must not sample another pod. Check the live cgroup's
		// immutable pod UID after opening, then verify the PID still references
		// the pinned namespace. Unknown runtime cgroup layouts are not evidence.
		group, groupErr := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", status.Info.PID))
		identity := string(group)
		currentInfo, statErr := os.Stat(fmt.Sprintf("/proc/%d/ns/net", status.Info.PID))
		currentStat, statOK := func() (*syscall.Stat_t, bool) {
			if currentInfo == nil {
				return nil, false
			}
			value, ok := currentInfo.Sys().(*syscall.Stat_t)
			return value, ok
		}()
		if groupErr != nil || statErr != nil || !statOK || currentStat.Ino != st.Ino || currentStat.Dev != st.Dev ||
			(!strings.Contains(identity, pod.Metadata.UID) && !strings.Contains(identity, strings.ReplaceAll(pod.Metadata.UID, "-", "_"))) {
			_ = ns.Close()
			continue
		}
		// Address the descriptor through the parent process; the child opens the
		// same pinned namespace even if the sandbox process exits meanwhile.
		path := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), ns.Fd())
		var probe *Probe
		for i := range c.Probes {
			if c.Probes[i].AssignmentID == selected.ID {
				probe = &c.Probes[i]
				break
			}
		}
		if probe == nil {
			_ = ns.Close()
			continue
		}
		consumed[selected.ID] = true
		job, _ := json.Marshal(map[string]string{"url": probe.URL, "token": probe.Token, "observerUrl": c.ObserverURL, "expectedIp": selected.PublicIP})
		call, cancel := context.WithTimeout(ctx, 6*time.Second)
		_, err = commands.Run(call, job, "nsenter", "--net="+path, "--", "/usr/local/bin/brimble", "node", "egress", "probe-source")
		cancel()
		_ = ns.Close()
		if err != nil && logf != nil {
			logf("EGRESS_POD_SOURCE_CHECK_FAILED assignment=%s podUid=%s: %v", selected.ID, pod.Metadata.UID, err)
		}
	}
	return consumed, nil
}
