// Copyright 2026 Intel Corporation. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	dpapi "github.com/intel/intel-device-plugins-for-kubernetes/pkg/deviceplugin"
	"google.golang.org/grpc/metadata"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

const (
	defaultPodUIDMetadataKey = "pod-uid"
	envGPUIndices            = "INTEL_GPU_INDICES"
	envGPUPCIBusIDs          = "INTEL_GPU_PCI_BUS_IDS"
)

// indexedGPU is one allocatable GPU; Index is its 0-based position in ascending PCI BDF order.
type indexedGPU struct {
	Index      int
	CardName   string
	RenderName string
	PCIBusID   string
	Health     string
	DevSpecs   []pluginapi.DeviceSpec
	Mounts     []pluginapi.Mount
}

func newIndexedGPU(cardPath, cardName, health string, devSpecs []pluginapi.DeviceSpec, mounts []pluginapi.Mount) indexedGPU {
	bdf, _ := bdfForCard(cardPath)

	render := ""
	for i := range devSpecs {
		if base := filepath.Base(devSpecs[i].HostPath); strings.HasPrefix(base, "renderD") {
			render = base
			break
		}
	}

	return indexedGPU{
		CardName:   cardName,
		RenderName: render,
		PCIBusID:   strings.ToLower(bdf),
		Health:     health,
		DevSpecs:   devSpecs,
		Mounts:     mounts,
	}
}

// annotationAllocator mounts the GPUs an external scheduler wrote into a Pod annotation
// (e.g. tencent.com/gpu-index: "0,1,2,3"). The Pod is identified only by the pod-uid
// gRPC metadata of Allocate() and fetched by UID from the local kubelet /pods; there is
// no node-level Pod scan. The scheduler is the source of truth for which cards are used:
// every Pod requesting the resource must carry the annotation, and kubelet's device IDs
// are only used as a count.
type annotationAllocator struct {
	mu                 sync.Mutex
	kubelet            kubeletPodFetcher
	podUIDMetadataKey  string
	resourceNames      []string
	indexAnnotationKey string
	gpusByIndex        map[int]indexedGPU
	gpusByPCI          map[string]indexedGPU
}

func newAnnotationAllocator(opts cliOptions, resourceNames []string) (*annotationAllocator, error) {
	mdKey := strings.ToLower(strings.TrimSpace(opts.podUIDMetadataKey))
	if mdKey == "" {
		mdKey = defaultPodUIDMetadataKey
	}

	kClient, err := newKubeletClient(opts.kubeletPodsURL, opts.kubeletCAFile, opts.kubeletInsecureTLS)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize local kubelet client: %w", err)
	}

	return &annotationAllocator{
		kubelet:            kClient,
		podUIDMetadataKey:  mdKey,
		resourceNames:      resourceNames,
		indexAnnotationKey: opts.gpuIndexAnnotation,
		gpusByIndex:        make(map[int]indexedGPU),
		gpusByPCI:          make(map[string]indexedGPU),
	}, nil
}

func podUIDFromContext(ctx context.Context, key string) string {
	if ctx == nil {
		return ""
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	values := md.Get(key)
	if len(values) == 0 {
		return ""
	}
	return strings.TrimSpace(values[0])
}

// updateInventory numbers the scanned GPUs 0..N-1 in ascending PCI BDF order.
func (a *annotationAllocator) updateInventory(gpus []indexedGPU) {
	sorted := slices.Clone(gpus)
	slices.SortFunc(sorted, func(x, y indexedGPU) int {
		if c := strings.Compare(x.PCIBusID, y.PCIBusID); c != 0 {
			return c
		}
		return strings.Compare(x.CardName, y.CardName)
	})

	byIndex := make(map[int]indexedGPU, len(sorted))
	byPCI := make(map[string]indexedGPU, len(sorted))
	for i := range sorted {
		sorted[i].Index = i
		byIndex[i] = sorted[i]
		byPCI[sorted[i].PCIBusID] = sorted[i]
	}

	a.mu.Lock()
	a.gpusByIndex, a.gpusByPCI = byIndex, byPCI
	a.mu.Unlock()
}

// parsePinnedSelection parses comma-separated 0-based GPU indices (e.g. "0,1,2,3")
// or PCI BDFs (e.g. "0000:ba:00.0,0000:be:00.0") against the discovered inventory.
func parsePinnedSelection(raw string, byIndex map[int]indexedGPU, byPCI map[string]indexedGPU) ([]indexedGPU, error) {
	parts := strings.Split(raw, ",")
	selected := make([]indexedGPU, 0, len(parts))
	seen := make(map[int]bool, len(parts))

	for _, p := range parts {
		token := strings.TrimSpace(p)
		if token == "" {
			continue
		}

		var gpu indexedGPU
		var ok bool
		if idx, err := strconv.Atoi(token); err == nil {
			gpu, ok = byIndex[idx]
			if !ok {
				return nil, fmt.Errorf("requested GPU index %d does not exist on node (available count=%d)", idx, len(byIndex))
			}
		} else {
			gpu, ok = byPCI[strings.ToLower(token)]
			if !ok {
				return nil, fmt.Errorf("requested GPU selector %q is neither a valid index nor a known PCI BDF", token)
			}
		}

		if seen[gpu.Index] {
			return nil, fmt.Errorf("duplicate GPU index %d in annotation %q", gpu.Index, raw)
		}
		if gpu.Health != pluginapi.Healthy {
			return nil, fmt.Errorf("requested GPU index %d (%s) is unhealthy (%s)", gpu.Index, gpu.PCIBusID, gpu.Health)
		}

		seen[gpu.Index] = true
		selected = append(selected, gpu)
	}

	if len(selected) == 0 {
		return nil, fmt.Errorf("empty GPU selection in annotation %q", raw)
	}
	return selected, nil
}

func containerGPURequestCount(c corev1.Container, resNames []string) int {
	n := 0
	for _, rn := range resNames {
		resName := corev1.ResourceName(rn)
		if q, ok := c.Resources.Limits[resName]; ok && q.Value() > 0 {
			n += int(q.Value())
		} else if q, ok := c.Resources.Requests[resName]; ok && q.Value() > 0 {
			n += int(q.Value())
		}
	}
	return n
}

// gpuContainerCount returns how many (init) containers of the Pod request the plugin's resources.
func gpuContainerCount(pod *corev1.Pod, resNames []string) int {
	n := 0
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		if containerGPURequestCount(c, resNames) > 0 {
			n++
		}
	}
	return n
}

func cardOfDeviceID(id string) string {
	card, _, _ := strings.Cut(id, "-")
	return card
}

// isCardRequest is false for non-GPU devices such as the monitoring resource's "all".
func isCardRequest(ids []string, byIndex map[int]indexedGPU) bool {
	for _, id := range ids {
		card := cardOfDeviceID(id)
		found := false
		for _, g := range byIndex {
			if g.CardName == card {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return len(ids) > 0
}

func buildContainerAllocateResponse(gpus []indexedGPU) *pluginapi.ContainerAllocateResponse {
	cresp := &pluginapi.ContainerAllocateResponse{
		Envs:        map[string]string{},
		Annotations: map[string]string{},
	}
	idxStrs := make([]string, 0, len(gpus))
	pciStrs := make([]string, 0, len(gpus))

	for _, g := range gpus {
		idxStrs = append(idxStrs, strconv.Itoa(g.Index))
		pciStrs = append(pciStrs, g.PCIBusID)
		for i := range g.DevSpecs {
			ds := &g.DevSpecs[i]
			cresp.Devices = append(cresp.Devices, &pluginapi.DeviceSpec{
				HostPath: ds.HostPath, ContainerPath: ds.ContainerPath, Permissions: ds.Permissions,
			})
		}
		for i := range g.Mounts {
			m := &g.Mounts[i]
			cresp.Mounts = append(cresp.Mounts, &pluginapi.Mount{
				HostPath: m.HostPath, ContainerPath: m.ContainerPath, ReadOnly: m.ReadOnly,
			})
		}
	}

	cresp.Envs[envGPUIndices] = strings.Join(idxStrs, ",")
	cresp.Envs[envGPUPCIBusIDs] = strings.Join(pciStrs, ",")
	return cresp
}

// Allocate serves AllocateWithContext(ctx, req): pod-uid from ctx -> Pod from local kubelet
// /pods -> annotation card list -> per-card response.
func (a *annotationAllocator) Allocate(ctx context.Context, req *pluginapi.AllocateRequest) (*pluginapi.AllocateResponse, error) {
	if a == nil || a.indexAnnotationKey == "" {
		return nil, &dpapi.UseDefaultMethodError{}
	}

	var ids []string
	for _, cr := range req.ContainerRequests {
		ids = append(ids, cr.DevicesIds...)
	}

	// updateInventory replaces these maps instead of mutating them, so the snapshot stays valid.
	a.mu.Lock()
	byIndex, byPCI := a.gpusByIndex, a.gpusByPCI
	a.mu.Unlock()
	if !isCardRequest(ids, byIndex) {
		return nil, &dpapi.UseDefaultMethodError{}
	}

	podUID := podUIDFromContext(ctx, a.podUIDMetadataKey)
	if podUID == "" {
		return nil, fmt.Errorf("missing required gRPC metadata %q in Allocate context", a.podUIDMetadataKey)
	}
	if strings.Contains(podUID, ",") {
		return nil, fmt.Errorf("invalid gRPC metadata %q=%q: must be a single Pod UID", a.podUIDMetadataKey, podUID)
	}

	fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	pod, err := a.kubelet.GetPodByUID(fetchCtx, podUID)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve pod UID %q from local kubelet: %w", podUID, err)
	}
	podRef := fmt.Sprintf("%s/%s (uid=%s)", pod.Namespace, pod.Name, podUID)

	rawSelection := strings.TrimSpace(pod.Annotations[a.indexAnnotationKey])
	if rawSelection == "" {
		return nil, fmt.Errorf("pod %s is missing required annotation %q", podRef, a.indexAnnotationKey)
	}
	if n := gpuContainerCount(pod, a.resourceNames); n > 1 {
		return nil, fmt.Errorf("pod %s requests GPUs in %d containers; annotation %q supports exactly one GPU container per pod",
			podRef, n, a.indexAnnotationKey)
	}

	selectedGPUs, err := parsePinnedSelection(rawSelection, byIndex, byPCI)
	if err != nil {
		return nil, fmt.Errorf("pod %s invalid %s=%q: %w", podRef, a.indexAnnotationKey, rawSelection, err)
	}
	if len(selectedGPUs) != len(ids) {
		return nil, fmt.Errorf("pod %s annotation %s=%q specifies %d GPUs, but the container requested %d",
			podRef, a.indexAnnotationKey, rawSelection, len(selectedGPUs), len(ids))
	}

	resp := &pluginapi.AllocateResponse{}
	offset := 0
	for _, cr := range req.ContainerRequests {
		n := len(cr.DevicesIds)
		resp.ContainerResponses = append(resp.ContainerResponses, buildContainerAllocateResponse(selectedGPUs[offset:offset+n]))
		offset += n
	}

	klog.Infof("Allocate for pod %s (%s=%q) -> cards=%v (kubelet device IDs %v used as count only)",
		podRef, a.indexAnnotationKey, rawSelection, formatGPUList(selectedGPUs), ids)
	return resp, nil
}

func formatGPUList(gpus []indexedGPU) string {
	out := make([]string, 0, len(gpus))
	for _, g := range gpus {
		out = append(out, fmt.Sprintf("idx=%d(%s/%s,pci=%s)", g.Index, g.CardName, g.RenderName, g.PCIBusID))
	}
	return strings.Join(out, ", ")
}
