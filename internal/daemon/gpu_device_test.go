package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuardian/internal/gpusmi"
	"gpuardian/internal/model"
)

// leaseFakeGPU is a GPU provider whose processes, metrics, and devices a test
// sets directly.
type leaseFakeGPU struct {
	processes   []model.GPUProcess
	metrics     []model.GPUMetric
	devices     map[int]gpusmi.DeviceInfo
	deviceCalls int
}

func (f *leaseFakeGPU) Processes(context.Context) ([]model.GPUProcess, error) {
	return append([]model.GPUProcess(nil), f.processes...), nil
}

func (f *leaseFakeGPU) Metrics(context.Context) ([]model.GPUMetric, error) {
	return append([]model.GPUMetric(nil), f.metrics...), nil
}

func (f *leaseFakeGPU) Devices(context.Context) (map[int]gpusmi.DeviceInfo, error) {
	f.deviceCalls++
	return f.devices, nil
}

// writeSysfsGPU creates the sysfs entries of one PCI GPU. An empty renderNode
// or numaNode leaves that entry out.
func writeSysfsGPU(t *testing.T, root, pciBusID, renderNode, numaNode string) {
	t.Helper()
	device := filepath.Join(root, "bus", "pci", "devices", pciBusID)
	if err := os.MkdirAll(filepath.Join(device, "drm", "card0"), 0755); err != nil {
		t.Fatal(err)
	}
	if renderNode != "" {
		if err := os.MkdirAll(filepath.Join(device, "drm", renderNode), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if numaNode != "" {
		if err := os.WriteFile(filepath.Join(device, "numa_node"), []byte(numaNode+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSnapshotReportsGPUPlacementFromSysfs(t *testing.T) {
	intPtr := func(value int) *int { return &value }
	tests := []struct {
		name       string
		pciBusID   string
		renderNode string
		numaNode   string
		wantRender string
		wantNUMA   *int
	}{
		{name: "render node and numa node", pciBusID: "0000:75:00.0", renderNode: "renderD129", numaNode: "1",
			wantRender: "/dev/dri/renderD129", wantNUMA: intPtr(1)},
		{name: "numa node zero", pciBusID: "0000:75:00.0", renderNode: "renderD128", numaNode: "0",
			wantRender: "/dev/dri/renderD128", wantNUMA: intPtr(0)},
		{name: "kernel reports no numa affinity", pciBusID: "0000:75:00.0", renderNode: "renderD128", numaNode: "-1",
			wantRender: "/dev/dri/renderD128"},
		{name: "numa_node file missing", pciBusID: "0000:75:00.0", renderNode: "renderD128",
			wantRender: "/dev/dri/renderD128"},
		{name: "no render node", pciBusID: "0000:75:00.0", numaNode: "1", wantNUMA: intPtr(1)},
		{name: "vendor tool reports no pci address"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := testServer(t)
			server.sysfsRoot = t.TempDir()
			writeSysfsGPU(t, server.sysfsRoot, "0000:75:00.0", test.renderNode, test.numaNode)
			gpu := &leaseFakeGPU{devices: map[int]gpusmi.DeviceInfo{
				0: {Vendor: "amd", Model: "AMD Instinct MI350X VF", UUID: "uuid-0", PCIBusID: test.pciBusID},
			}}
			server.GPU = gpu
			server.Cfg.GPUCount = 1
			var got model.GPUSnapshot
			for range 3 {
				snapshot, err := server.Snapshot(context.Background(), time.Now())
				if err != nil {
					t.Fatal(err)
				}
				got = snapshot.GPUs[0]
			}
			if got.PCIBusID != test.pciBusID || got.RenderNode != test.wantRender {
				t.Fatalf("pci = %q render = %q, want %q and %q", got.PCIBusID, got.RenderNode, test.pciBusID, test.wantRender)
			}
			if (got.NUMANode == nil) != (test.wantNUMA == nil) || (got.NUMANode != nil && *got.NUMANode != *test.wantNUMA) {
				t.Fatalf("numa node = %v, want %v", got.NUMANode, test.wantNUMA)
			}
			if gpu.deviceCalls != 1 {
				t.Fatalf("vendor device queries = %d over 3 snapshots, want 1", gpu.deviceCalls)
			}
		})
	}
}
