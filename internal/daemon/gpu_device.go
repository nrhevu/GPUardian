package daemon

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gpuardian/internal/gpusmi"
)

// gpuDevice is the static identity of one GPU: what the vendor tool reports,
// plus where the kernel placed the device.
type gpuDevice struct {
	gpusmi.DeviceInfo
	// RenderNode is the GPU's DRM render device, for example
	// "/dev/dri/renderD128", or "" when the kernel exposes none for it.
	RenderNode string
	// NUMANode is nil when the kernel reports no NUMA node for the device.
	NUMANode *int
}

type gpuPlacement struct {
	renderNode string
	numaNode   *int
	readAt     time.Time
}

const defaultSysfsRoot = "/sys"

// gpuDevices returns every GPU the vendor tool lists, keyed by index, with its
// sysfs placement. The vendor query is cached by devicesForRead. A placement
// that includes a render node is kept for the life of the daemon; one without
// is read again after devicesRetryInterval, because the daemon can start
// before the GPU driver has created the render node.
func (s *Server) gpuDevices(ctx context.Context) (map[int]gpuDevice, error) {
	infos, err := s.devicesForRead(ctx)
	if len(infos) == 0 {
		return nil, err
	}
	root := s.sysfsRoot
	if root == "" {
		root = defaultSysfsRoot
	}
	out := make(map[int]gpuDevice, len(infos))
	s.gpuPlacementMu.Lock()
	defer s.gpuPlacementMu.Unlock()
	if s.gpuPlacements == nil {
		s.gpuPlacements = make(map[string]gpuPlacement)
	}
	for gpu, info := range infos {
		device := gpuDevice{DeviceInfo: info}
		if info.PCIBusID != "" {
			placement, ok := s.gpuPlacements[info.PCIBusID]
			if !ok || (placement.renderNode == "" && time.Since(placement.readAt) >= devicesRetryInterval) {
				placement = readGPUPlacement(root, info.PCIBusID)
				s.gpuPlacements[info.PCIBusID] = placement
			}
			device.RenderNode = placement.renderNode
			device.NUMANode = placement.numaNode
		}
		out[gpu] = device
	}
	return out, err
}

// readGPUPlacement reads a PCI device's render node and NUMA node from sysfs.
// pciBusID must come from gpusmi.NormalizePCIBusID.
func readGPUPlacement(sysfsRoot, pciBusID string) gpuPlacement {
	device := filepath.Join(sysfsRoot, "bus", "pci", "devices", pciBusID)
	placement := gpuPlacement{readAt: time.Now()}
	if entries, err := os.ReadDir(filepath.Join(device, "drm")); err == nil {
		var nodes []string
		for _, entry := range entries {
			name := entry.Name()
			if number, ok := strings.CutPrefix(name, "renderD"); ok {
				if _, err := strconv.ParseUint(number, 10, 32); err == nil {
					nodes = append(nodes, name)
				}
			}
		}
		sort.Strings(nodes)
		if len(nodes) > 0 {
			placement.renderNode = "/dev/dri/" + nodes[0]
		}
	}
	if data, err := os.ReadFile(filepath.Join(device, "numa_node")); err == nil {
		// The kernel writes -1 when the device has no NUMA affinity.
		if node, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && node >= 0 {
			placement.numaNode = &node
		}
	}
	return placement
}
