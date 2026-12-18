// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package provider implements Proxmox infra provider core.
package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"cel.dev/cel-go/cel"
	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/google/uuid"
	"github.com/luthermonson/go-proxmox"
	"github.com/siderolabs/omni/client/pkg/imagefactory"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	siderocel "github.com/siderolabs/talos/pkg/machinery/cel"
	"go.uber.org/zap"

	"github.com/siderolabs/omni-infra-provider-proxmox/api/specs"
	"github.com/siderolabs/omni-infra-provider-proxmox/internal/pkg/provider/ha"
	"github.com/siderolabs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

const (
	machineRequestTagPrefix = "machine-request."
	poolComment             = "managed by omni-infra-provider-proxmox"
	defaultPoolPrefix       = "omni-"

	// taskLogTailLines is how many of the last task log lines a task failure error carries.
	taskLogTailLines = 10

	// maxStartAttempts is how many failed vm.Start() tasks are tolerated before the VM is destroyed.
	maxStartAttempts = 5
)

// errTaskFailed is returned for a Proxmox task that finished without success.
var errTaskFailed = errors.New("proxmox task failed")

// Provisioner implements Talos emulator infra provider.
type Provisioner struct {
	ha                    *ha.Manager
	proxmoxClient         *proxmox.Client
	scheduler             *scheduler
	pendingISODownloads   map[string]string
	pendingISODownloadsMu sync.Mutex
	poolMu                sync.Mutex
}

// NewProvisioner creates a new provisioner.
func NewProvisioner(proxmoxClient *proxmox.Client) *Provisioner {
	return &Provisioner{
		proxmoxClient:       proxmoxClient,
		scheduler:           newScheduler(),
		ha:                  ha.NewManager(proxmoxClient),
		pendingISODownloads: make(map[string]string),
	}
}

// ProvisionSteps implements infra.Provisioner.
//
//nolint:gocognit,gocyclo,cyclop,maintidx
func (p *Provisioner) ProvisionSteps() []provision.Step[*resources.Machine] {
	return []provision.Step[*resources.Machine]{
		provision.NewStep("pickNode", func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
			if pctx.State.TypedSpec().Value.Node != "" {
				return nil
			}

			var data Data

			if err := pctx.UnmarshalProviderData(&data); err != nil {
				return err
			}

			nodes, err := p.proxmoxClient.Nodes(ctx)
			if err != nil {
				return err
			}

			if len(nodes) == 0 {
				return fmt.Errorf("no nodes available")
			}

			// If user specified a node, validate and use it
			if data.Node != "" {
				for _, node := range nodes {
					if node.Node == data.Node {
						if node.Status != "online" {
							return fmt.Errorf("specified node %q is not online (status: %s)", data.Node, node.Status)
						}

						pctx.State.TypedSpec().Value.Node = data.Node

						logger.Info("using configured node for the Proxmox VM", zap.String("node", data.Node))

						return nil
					}
				}

				return fmt.Errorf("specified node %q not found in cluster", data.Node)
			}

			strategy, err := parseStrategy(data.PlacementStrategy)
			if err != nil {
				return err
			}

			machineRequestSet, inSet := pctx.GetMachineRequestSetID()

			nodeInfoList := make([]nodeStatus, 0, len(nodes))
			materialized := map[string]struct{}{}

			for _, node := range nodes {
				// Skip nodes that are not online to avoid Proxmox API errors
				if node.Status != "online" {
					logger.Debug("skipping offline node", zap.String("node", node.Node), zap.String("status", node.Status))

					continue
				}

				var ns nodeStatus

				ns.Name = node.Node

				// MaxMem/Mem are unsigned; guard the subtraction in case Proxmox ever
				// reports used memory above the node total, and avoid div-by-zero.
				if node.MaxMem > node.Mem {
					ns.FreeMem = node.MaxMem - node.Mem
				}

				if node.MaxMem > 0 {
					ns.MemoryFree = float64(ns.FreeMem) / float64(node.MaxMem)
				}

				if shouldCountSetVMs(data, inSet) {
					n, err := p.proxmoxClient.Node(ctx, node.Node)
					if err != nil {
						return fmt.Errorf("failed to get node %q, %w", node.Node, err)
					}

					vms, err := n.VirtualMachines(ctx)
					if err != nil {
						return fmt.Errorf("failed to get vms for node %q, %w", node.Node, err)
					}

					ns.TotalVMs = len(vms)

					for _, vm := range vms {
						if vm.HasTag(machineRequestTagPrefix + machineRequestSet) {
							ns.SameMachineRequestSetVMs++
							materialized[vm.Name] = struct{}{}
						}
					}
				}

				nodeInfoList = append(nodeInfoList, ns)
			}

			if len(nodeInfoList) == 0 {
				return fmt.Errorf("no online nodes available for provisioning")
			}

			var pickedNode nodeStatus

			if inSet {
				pickedNode = p.scheduler.pick(nodeInfoList, machineRequestSet, pctx.GetRequestID(), data.Memory*1024*1024, strategy, materialized)
			} else {
				pickedNode = pickNode(nodeInfoList)
			}

			pctx.State.TypedSpec().Value.Node = pickedNode.Name

			logger.Info("auto-selected node for the Proxmox VM", zap.String("node", pickedNode.Name))

			return nil
		}),
		provision.NewStep("labelHostNode", func(ctx context.Context, _ *zap.Logger, pctx provision.Context[*resources.Machine]) error {
			node := pctx.State.TypedSpec().Value.Node
			if node == "" {
				return nil
			}

			// Stamps which physical Proxmox host the VM landed on, so cluster-side
			// scheduling (pod anti-affinity, node selectors) can key off it.
			patch := fmt.Sprintf("machine:\n  nodeLabels:\n    proxmox.sidero.dev/node: %q\n", node)

			return pctx.CreateConfigPatch(ctx, "proxmox-host-label", []byte(patch))
		}),
		provision.NewStep("uploadISO", func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
			if pctx.State.TypedSpec().Value.VolumeUploadTask != "" {
				err := p.checkTaskStatus(ctx, pctx.State.TypedSpec().Value.VolumeUploadTask)
				if !isTaskFailed(err) {
					if err != nil || pctx.State.TypedSpec().Value.IsoStorage != "" {
						return err
					}

					// The download was started by an older provider version which did not save the ISO storage:
					// pin the storage that got the ISO, or download it again below if none of them has it.
					var recovered string

					recovered, err = p.recoverISOStorage(ctx, pctx.State.TypedSpec().Value.Node, pctx.State.TypedSpec().Value.VolumeId)
					if err != nil {
						return err
					}

					if recovered != "" {
						logger.Info("recovered the ISO storage of a download started by an older provider version", zap.String("storage", recovered))

						pctx.State.TypedSpec().Value.IsoStorage = recovered

						return nil
					}

					logger.Info("the downloaded ISO was not found on any ISO storage, downloading it again", zap.String("volumeID", pctx.State.TypedSpec().Value.VolumeId))
				} else {
					logger.Info("retrying download", zap.Error(err))
				}
			}

			pctx.State.TypedSpec().Value.TalosVersion = pctx.GetTalosVersion()

			var data Data

			err := pctx.UnmarshalProviderData(&data)
			if err != nil {
				return err
			}

			media, err := pctx.EnsureInstallationMedia(
				ctx, logger, provision.MediaSpec{
					Kind:          imagefactory.InstallationMediaKindISO,
					Platform:      "nocloud",
					Architecture:  "amd64",
					StandaloneURL: true,
				},
				provision.WithExtraExtensions("siderolabs/qemu-guest-agent"),
				provision.WithoutConnectionParams(),
			)
			if err != nil {
				return provision.NewRetryErrorf(time.Second*10, "error resolving the installation media: %w", err)
			}

			pctx.State.TypedSpec().Value.Schematic = media.SchematicID

			isoName := media.StorageKey + ".iso"

			pctx.State.TypedSpec().Value.VolumeId = isoName

			node, err := p.proxmoxClient.Node(ctx, pctx.State.TypedSpec().Value.Node)
			if err != nil {
				return err
			}

			storage, err := resolveISOStorage(ctx, node, pctx.State.TypedSpec().Value.IsoStorage)
			if err != nil {
				return fmt.Errorf("failed to get ISO storage: %w", err)
			}

			// Proxmox does not list storages in a stable order, so pin the storage picked here:
			// syncVM and every later run of this step must look for the ISO in the same place.
			pctx.State.TypedSpec().Value.IsoStorage = storage.Name

			p.pendingISODownloadsMu.Lock()
			defer p.pendingISODownloadsMu.Unlock()

			isoUploadID := fmt.Sprintf("%s-%s-%s", node.Name, storage.Name, isoName)

			_, err = storage.ISO(ctx, isoName)
			// Already downloaded
			// TODO: figure out a better way to check the errors
			if err == nil {
				delete(p.pendingISODownloads, isoUploadID)

				return nil
			}

			if existing, ok := p.pendingISODownloads[isoUploadID]; ok {
				if p.isTaskLive(ctx, existing) {
					logger.Info("ISO image is already being downloaded, reusing the existing task", zap.String("volumeID", isoName), zap.String("task", existing))

					pctx.State.TypedSpec().Value.VolumeUploadTask = existing

					return provision.NewRetryInterval(time.Second)
				}

				// The previously tracked download is no longer running and the ISO never
				// landed, so drop the stale entry and fall through to start a fresh
				// download instead of pinning every machine to a dead task.
				logger.Info("previous ISO download task is no longer running, restarting download", zap.String("volumeID", isoName), zap.String("task", existing))

				delete(p.pendingISODownloads, isoUploadID)
			}

			task, err := storage.DownloadURL(ctx, "iso", isoName, media.URL)
			if err != nil {
				return err
			}

			logger.Info("uploading new ISO image", zap.String("volumeID", isoName), zap.String("task", string(task.UPID)))

			pctx.State.TypedSpec().Value.VolumeUploadTask = string(task.UPID)

			p.pendingISODownloads[isoUploadID] = string(task.UPID)

			return provision.NewRetryInterval(time.Second)
		}),
		provision.NewStep("syncVM", func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
			if failure := pctx.State.TypedSpec().Value.Failure; failure != "" {
				return errors.New(failure)
			}

			if pctx.State.TypedSpec().Value.VmCreateTask != "" {
				err := p.checkTaskStatus(ctx, pctx.State.TypedSpec().Value.VmCreateTask)
				if isTaskFailed(err) {
					// a failed clone leaves an unknown partial VM behind, reissuing it would need a new vmid
					return p.giveUp(ctx, logger, pctx, fmt.Errorf("failed to create VM: %w", err))
				}

				return err
			}

			if pctx.State.TypedSpec().Value.Uuid == "" {
				pctx.State.TypedSpec().Value.Uuid = uuid.NewString()
				pctx.SetMachineUUID(pctx.State.TypedSpec().Value.Uuid)
			}

			var data Data

			err := pctx.UnmarshalProviderData(&data)
			if err != nil {
				return err
			}

			node, err := p.proxmoxClient.Node(ctx, pctx.State.TypedSpec().Value.Node)
			if err != nil {
				return err
			}

			cluster, err := p.proxmoxClient.Cluster(ctx)
			if err != nil {
				return err
			}

			vmid, err := cluster.NextID(ctx)
			if err != nil {
				return err
			}

			isoStorage, err := resolveISOStorage(ctx, node, pctx.State.TypedSpec().Value.IsoStorage)
			if err != nil {
				return fmt.Errorf("failed to get ISO storage: %w", err)
			}

			iso, err := isoStorage.ISO(ctx, pctx.State.TypedSpec().Value.VolumeId)
			if err != nil {
				return err
			}

			if data.NetworkBridge == "" {
				data.NetworkBridge = "vmbr0"
			}

			// network_firewall defaults to true for backward-compatibility
			// with the previous hardcoded behavior. Set false in providerdata
			// to opt out when L2-broadcast services need traffic to bypass
			// the per-VM fwbr bridge.
			primaryFirewall := 1
			if data.NetworkFirewall != nil && !*data.NetworkFirewall {
				primaryFirewall = 0
			}

			// Parse out the network config
			var networkString string
			if data.Vlan == 0 {
				networkString = fmt.Sprintf("virtio,bridge=%s,firewall=%d", data.NetworkBridge, primaryFirewall)
			} else {
				networkString = fmt.Sprintf("virtio,bridge=%s,firewall=%d,tag=%d", data.NetworkBridge, primaryFirewall, data.Vlan)
			}

			// Build primary disk options
			selectedStorage, err := p.pickStorage(ctx, node, data.StorageSelector)
			if err != nil {
				return err
			}

			diskOptions := []string{fmt.Sprintf("%s:%d", selectedStorage, data.DiskSize)}
			if data.DiskSSD {
				diskOptions = append(diskOptions, "ssd=1")
			}

			if data.DiskDiscard {
				diskOptions = append(diskOptions, "discard=on")
			}

			if data.DiskIOThread {
				diskOptions = append(diskOptions, "iothread=1")
			}

			if data.DiskCache != "" {
				diskOptions = append(diskOptions, fmt.Sprintf("cache=%s", data.DiskCache))
			}

			if data.DiskAIO != "" {
				diskOptions = append(diskOptions, fmt.Sprintf("aio=%s", data.DiskAIO))
			}

			diskString := strings.Join(diskOptions, ",")

			// Determine CPU type (default to x86-64-v2-AES for compatibility)
			cpuType := "x86-64-v2-AES"
			if data.CPUType != "" {
				cpuType = data.CPUType
			}

			// Build VM options
			vmOptions := []proxmox.VirtualMachineOption{
				{
					Name:  "smbios1",
					Value: "uuid=" + pctx.State.TypedSpec().Value.Uuid,
				},
				{
					Name:  "name",
					Value: pctx.GetRequestID(),
				},
				{
					Name:  "cdrom",
					Value: iso.VolID,
				},
				{
					Name:  "cpu",
					Value: cpuType,
				},
				{
					Name:  "cores",
					Value: data.Cores,
				},
				{
					Name:  "sockets",
					Value: data.Sockets,
				},
				{
					Name:  "memory",
					Value: data.Memory,
				},
				{
					Name:  "scsi0",
					Value: diskString,
				},
				{
					Name:  "scsihw",
					Value: "virtio-scsi-single",
				},
				{
					Name:  "onboot",
					Value: 1,
				},
				{
					Name:  "net0",
					Value: networkString,
				},
				{
					Name:  "agent",
					Value: "enabled=true",
				},
			}

			machineRequestSet, _ := pctx.GetMachineRequestSetID()
			if value, ok := buildTagsOption(data.Tags, machineRequestSet); ok {
				vmOptions = append(vmOptions, proxmox.VirtualMachineOption{
					Name:  "tags",
					Value: value,
				})
			}

			if data.Pool != "" || machineRequestSet != "" {
				p.poolMu.Lock()
				defer p.poolMu.Unlock()

				var value string

				if value, err = p.ensurePool(ctx, logger, data.Pool, machineRequestSet); err != nil {
					return err
				}

				pctx.State.TypedSpec().Value.Pool = value

				vmOptions = append(vmOptions, proxmox.VirtualMachineOption{
					Name:  "pool",
					Value: value,
				})
			}

			// Primary disk is always scsi0. Additional disks start from scsi1.
			for i, disk := range data.AdditionalDisks {
				var storage string

				storage, err = p.pickStorage(ctx, node, disk.StorageSelector)
				if err != nil {
					return fmt.Errorf("failed to pick storage for additional disk %d: %w", i+1, err)
				}

				opts := []string{fmt.Sprintf("%s:%d", storage, disk.DiskSize)}
				if disk.DiskSSD {
					opts = append(opts, "ssd=1")
				}

				if disk.DiskDiscard {
					opts = append(opts, "discard=on")
				}

				if disk.DiskIOThread {
					opts = append(opts, "iothread=1")
				}

				if disk.DiskCache != "" {
					opts = append(opts, fmt.Sprintf("cache=%s", disk.DiskCache))
				}

				if disk.DiskAIO != "" {
					opts = append(opts, fmt.Sprintf("aio=%s", disk.DiskAIO))
				}

				vmOptions = append(vmOptions, proxmox.VirtualMachineOption{
					Name:  fmt.Sprintf("scsi%d", i+1),
					Value: strings.Join(opts, ","),
				})
			}

			// Add machine type if specified (q35 for GPU passthrough)
			if data.MachineType != "" {
				vmOptions = append(vmOptions, proxmox.VirtualMachineOption{
					Name:  "machine",
					Value: data.MachineType,
				})
			}

			vmOptions = append(vmOptions, buildFirmwareOptions(data, selectedStorage)...)

			// Add NUMA if enabled
			if data.NUMA {
				vmOptions = append(vmOptions, proxmox.VirtualMachineOption{
					Name:  "numa",
					Value: 1,
				})
			}

			// Add hugepages if specified (Proxmox expects: "any", "2" for 2MB, "1024" for 1GB)
			if data.Hugepages != "" {
				var hugepagesStr string

				switch data.Hugepages {
				case "2MB", "2":
					hugepagesStr = "2"
				case "1GB", "1024":
					hugepagesStr = "1024"
				case "any":
					hugepagesStr = "any"
				default:
					hugepagesStr = data.Hugepages
				}

				vmOptions = append(vmOptions, proxmox.VirtualMachineOption{
					Name:  "hugepages",
					Value: hugepagesStr,
				})
			}

			// Disable balloon if explicitly set to false (for GPU/hugepages)
			if data.Balloon != nil && !*data.Balloon {
				vmOptions = append(vmOptions, proxmox.VirtualMachineOption{
					Name:  "balloon",
					Value: 0,
				})
			}

			// Add additional NICs for storage/backup networks
			for i, nic := range data.AdditionalNICs {
				var nicString string

				firewallVal := 0
				if nic.Firewall {
					firewallVal = 1
				}

				if nic.Vlan == 0 {
					nicString = fmt.Sprintf("virtio,bridge=%s,firewall=%d", nic.Bridge, firewallVal)
				} else {
					nicString = fmt.Sprintf("virtio,bridge=%s,firewall=%d,tag=%d", nic.Bridge, firewallVal, nic.Vlan)
				}

				vmOptions = append(vmOptions, proxmox.VirtualMachineOption{
					Name:  fmt.Sprintf("net%d", i+1), // net1, net2, etc.
					Value: nicString,
				})
			}

			// Add PCI device passthrough using Resource Mappings
			for i, pci := range data.PCIDevices {
				var pciParts []string

				pciParts = append(pciParts, fmt.Sprintf("mapping=%s", pci.Mapping))
				if pci.PCIExpress {
					pciParts = append(pciParts, "pcie=1")
				}

				if pci.PrimaryGPU {
					pciParts = append(pciParts, "x-vga=1")
				}

				if pci.ROMBar {
					pciParts = append(pciParts, "rombar=1")
				}

				if pci.MDev != "" {
					pciParts = append(pciParts, fmt.Sprintf("mdev=%s", pci.MDev))
				}

				pciString := strings.Join(pciParts, ",")
				vmOptions = append(vmOptions, proxmox.VirtualMachineOption{
					Name:  fmt.Sprintf("hostpci%d", i), // hostpci0, hostpci1, etc.
					Value: pciString,
				})
			}

			vmOptions = append(vmOptions, buildUSBDeviceOptions(data.USBDevices)...)

			task, err := node.NewVirtualMachine(ctx, vmid, vmOptions...)
			if err != nil {
				return err
			}

			pctx.State.TypedSpec().Value.VmCreateTask = string(task.UPID)
			pctx.State.TypedSpec().Value.Vmid = int32(vmid)

			return provision.NewRetryInterval(time.Second * 10)
		}),
		provision.NewStep("startVM", func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
			if failure := pctx.State.TypedSpec().Value.Failure; failure != "" {
				return errors.New(failure)
			}

			spec := pctx.State.TypedSpec().Value

			if spec.VmStartTask != "" {
				err := p.checkTaskStatus(ctx, spec.VmStartTask)
				if !isTaskFailed(err) {
					return err
				}

				// the VM can be gone already: a previous give up deleted it, but failed waiting for the delete task,
				// so the failure was never persisted. Give up again, destroyVM treats the missing VM as deleted.
				vm, vmErr := p.getVM(ctx, spec.Node, spec.Vmid)
				gone := isAlreadyGoneErr(vmErr)

				if vmErr != nil && !gone {
					return vmErr
				}

				// the task failed, but the VM may be up regardless (e.g. it was already running)
				if !gone && vm.IsRunning() {
					logger.Info("VM start task failed, but the VM is running", zap.Error(err))

					return nil
				}

				if gone || !retryStart(spec) {
					return p.giveUp(ctx, logger, pctx, fmt.Errorf("failed to start VM after %d attempts: %w", spec.StartAttempts+1, err))
				}

				logger.Info("VM start task failed, retrying", zap.Int32("attempts", spec.StartAttempts), zap.Error(err))
			}

			vm, err := p.getVM(ctx, spec.Node, spec.Vmid)
			if err != nil {
				return err
			}

			err = vm.CloudInit(
				ctx,
				"ide0",
				pctx.ConnectionParams.JoinConfig,
				fmt.Sprintf(
					`instance-id: %s
local-hostname: %s
hostname: %s`,
					pctx.State.TypedSpec().Value.Uuid,
					pctx.GetRequestID(),
					pctx.GetRequestID(),
				),
				"",
				"version: 1",
			)
			if err != nil {
				return fmt.Errorf("failed to inject nocloud config: %w", err)
			}

			task, err := vm.Start(ctx)
			if err != nil {
				return err
			}

			pctx.State.TypedSpec().Value.VmStartTask = string(task.UPID)

			return provision.NewRetryInterval(time.Second * 1)
		}),
		provision.NewStep("registerHA", p.ha.RegisterStep),
		provision.NewStep("syncHARules", p.ha.SyncRulesStep),
	}
}

// Deprovision implements infra.Provisioner.
func (p *Provisioner) Deprovision(ctx context.Context, logger *zap.Logger, machine *resources.Machine, machineRequest *infra.MachineRequest) error {
	// release up front: a request torn down before its VM materializes returns
	// at the Vmid == 0 check below.
	p.scheduler.release(machineRequest.Metadata().ID())

	if machine.TypedSpec().Value.Vmid == 0 {
		return nil
	}

	if err := p.ha.Deprovision(ctx, logger, machine); err != nil {
		return err
	}

	haRegistered := machine.TypedSpec().Value.HaRegistered

	var (
		node  string
		found bool
	)

	if haRegistered {
		var err error

		node, found, err = p.ha.FindVMNode(ctx, machine.TypedSpec().Value.Vmid)
		if err != nil {
			return err
		}
	} else {
		node = machine.TypedSpec().Value.Node
		found = node != ""
	}

	if !found {
		if pool := machine.TypedSpec().Value.Pool; pool != "" {
			p.cleanupPool(ctx, logger, pool)
		}

		return nil
	}

	if err := p.destroyVM(ctx, logger, node, machine.TypedSpec().Value.Vmid); err != nil {
		return err
	}

	if pool := machine.TypedSpec().Value.Pool; pool != "" {
		p.cleanupPool(ctx, logger, pool)
	}

	return nil
}

// User tags come first so the tags string is stable across reconciles.
func buildTagsOption(userTags []string, machineRequestSet string) (string, bool) {
	tags := make([]string, 0, len(userTags)+1)
	tags = append(tags, userTags...)

	if machineRequestSet != "" {
		tags = append(tags, machineRequestTagPrefix+machineRequestSet)
	}

	if len(tags) == 0 {
		return "", false
	}

	return strings.Join(tags, ";"), true
}

func buildUSBDeviceOptions(devices []USBDevice) []proxmox.VirtualMachineOption {
	options := make([]proxmox.VirtualMachineOption, 0, len(devices))

	for i, device := range devices {
		parts := []string{fmt.Sprintf("mapping=%s", device.Mapping)}
		if device.USB3 {
			parts = append(parts, "usb3=1")
		}

		options = append(options, proxmox.VirtualMachineOption{
			Name:  fmt.Sprintf("usb%d", i),
			Value: strings.Join(parts, ","),
		})
	}

	return options
}

func buildFirmwareOptions(data Data, selectedStorage string) []proxmox.VirtualMachineOption {
	var options []proxmox.VirtualMachineOption

	if data.Bios != "" {
		options = append(options, proxmox.VirtualMachineOption{
			Name:  "bios",
			Value: data.Bios,
		})

		if data.Bios == "ovmf" {
			options = append(options, proxmox.VirtualMachineOption{
				Name:  "efidisk0",
				Value: fmt.Sprintf("%s:1,efitype=4m,pre-enrolled-keys=0", selectedStorage),
			})
		}
	}

	if data.VGA != "" {
		options = append(options, proxmox.VirtualMachineOption{
			Name:  "vga",
			Value: data.VGA,
		})
	}

	return options
}

// resolvePool picks the pool for a new VM and says whether the provider has to create it.
//
// A user-specified pool must already exist. Otherwise the default pool is derived from the machine request set:
// the legacy pool named exactly as the set is reused when it already exists, so the machines of the sets created
// by older provider versions stay together, and new pools get the defaultPoolPrefix,
// because Proxmox requires pool IDs to start with a letter and machine request set IDs may start with a digit.
func resolvePool(poolExists func(string) bool, userPool, machineRequestSet string) (poolID string, create bool, err error) {
	if userPool != "" {
		if !poolExists(userPool) {
			return "", false, fmt.Errorf("proxmox pool %q does not exist; create it in Proxmox or leave \"pool\" empty to use the default pool", userPool)
		}

		return userPool, false, nil
	}

	if machineRequestSet == "" {
		return "", false, nil
	}

	if poolExists(machineRequestSet) {
		return machineRequestSet, false, nil
	}

	poolID = defaultPoolPrefix + machineRequestSet

	return poolID, !poolExists(poolID), nil
}

// List + search instead of Pool(id): go-proxmox flattens missing-pool 404 into a generic 500.
func (p *Provisioner) findPoolInList(ctx context.Context, poolID string) (comment string, exists bool, err error) {
	pools, err := p.proxmoxClient.Pools(ctx)
	if err != nil {
		return "", false, fmt.Errorf("failed to list proxmox pools: %w", err)
	}

	for _, pool := range pools {
		if pool.PoolID == poolID {
			return pool.Comment, true, nil
		}
	}

	return "", false, nil
}

// ensurePool resolves the pool for a new VM, creates it when needed and returns its ID.
func (p *Provisioner) ensurePool(ctx context.Context, logger *zap.Logger, userPool, machineRequestSet string) (string, error) {
	pools, err := p.proxmoxClient.Pools(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to list proxmox pools: %w", err)
	}

	poolExists := func(id string) bool {
		return slices.ContainsFunc(pools, func(pool *proxmox.Pool) bool { return pool.PoolID == id })
	}

	poolID, create, err := resolvePool(poolExists, userPool, machineRequestSet)
	if err != nil {
		return "", err
	}

	if !create {
		return poolID, nil
	}

	logger.Info("creating proxmox pool", zap.String("pool", poolID))

	if err = p.proxmoxClient.NewPool(ctx, poolID, poolComment); err != nil {
		return "", err
	}

	return poolID, nil
}

// Errors are swallowed on purpose: pool cleanup must not fail deprovision.
func (p *Provisioner) cleanupPool(ctx context.Context, logger *zap.Logger, poolID string) {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	comment, exists, err := p.findPoolInList(ctx, poolID)
	if err != nil {
		logger.Warn("failed to list proxmox pools during cleanup", zap.String("pool", poolID), zap.Error(err))

		return
	}

	if !exists || comment != poolComment {
		return
	}

	// List doesn't return members, so hit the detail endpoint before deciding
	// whether to delete.
	detail, err := p.proxmoxClient.Pool(ctx, poolID)
	if err != nil {
		logger.Warn("failed to load proxmox pool detail during cleanup", zap.String("pool", poolID), zap.Error(err))

		return
	}

	if detail.Comment != poolComment || len(detail.Members) != 0 {
		return
	}

	if err := detail.Delete(ctx); err != nil {
		logger.Warn("failed to delete proxmox pool", zap.String("pool", poolID), zap.Error(err))

		return
	}

	logger.Info("deleted empty proxmox pool", zap.String("pool", poolID))
}

// resolveISOStorage returns the named storage of the node, or picks the first ISO capable one if no name is given.
func resolveISOStorage(ctx context.Context, node *proxmox.Node, name string) (*proxmox.Storage, error) {
	if name == "" {
		return node.StorageISO(ctx)
	}

	storage := node.StorageRef(name)

	if err := storage.Ping(ctx); err != nil {
		return nil, err
	}

	return storage, nil
}

func (p *Provisioner) recoverISOStorage(ctx context.Context, nodeName, isoName string) (string, error) {
	if isoName == "" {
		return "", nil
	}

	node, err := p.proxmoxClient.Node(ctx, nodeName)
	if err != nil {
		return "", err
	}

	return findISOStorage(ctx, node, isoName)
}

// findISOStorage returns the name of the enabled ISO storage of the node which holds the ISO, or an empty string if none does.
func findISOStorage(ctx context.Context, node *proxmox.Node, isoName string) (string, error) {
	storages, err := node.Storages(ctx)
	if err != nil {
		return "", err
	}

	for _, storage := range storages {
		if storage.Enabled == 0 || !strings.Contains(storage.Content, "iso") {
			continue
		}

		if _, err = storage.ISO(ctx, isoName); err == nil {
			return storage.Name, nil
		}
	}

	return "", nil
}

func (p *Provisioner) pickStorage(ctx context.Context, node *proxmox.Node, selector string) (string, error) {
	storages, err := node.Storages(ctx)
	if err != nil {
		return "", err
	}

	for _, storage := range storages {
		env, err := cel.NewEnv(
			cel.Variable("name", cel.StringType),
			cel.Variable("node", cel.StringType),
			cel.Variable("storageType", cel.StringType),
			cel.Variable("availableSpace", cel.UintType),
		)
		if err != nil {
			return "", err
		}

		expr, err := siderocel.ParseBooleanExpression(selector, env)
		if err != nil {
			return "", err
		}

		matched, err := expr.EvalBool(env, map[string]any{
			"name":           storage.Name,
			"node":           node.Name,
			"storageType":    storage.Type,
			"availableSpace": storage.Avail,
		})
		if err != nil {
			return "", err
		}

		if matched {
			return storage.Name, nil
		}
	}

	return "", fmt.Errorf("failed to pick the disk: no matches for the condition %q", selector)
}

func (p *Provisioner) getVM(ctx context.Context, nodeName string, vmid int32) (*proxmox.VirtualMachine, error) {
	node, err := p.proxmoxClient.Node(ctx, nodeName)
	if err != nil {
		return nil, err
	}

	return node.VirtualMachine(ctx, int(vmid))
}

// isTaskLive reports whether the task identified by id is still running or has
// already completed successfully. A failed, stopped or no-longer-known task
// returns false so the caller can re-issue the work instead of waiting on a
// task that will never finish.
func (p *Provisioner) isTaskLive(ctx context.Context, id string) bool {
	t := proxmox.NewTask(proxmox.UPID(id), p.proxmoxClient)

	if err := t.Ping(ctx); err != nil {
		return false
	}

	return t.IsRunning || t.IsSuccessful
}

func (p *Provisioner) checkTaskStatus(ctx context.Context, id string) error {
	t := proxmox.NewTask(proxmox.UPID(id), p.proxmoxClient)

	if err := t.Ping(ctx); err != nil {
		return err
	}

	switch {
	case t.IsRunning:
		return provision.NewRetryInterval(time.Second * 10)
	case t.IsSuccessful:
		return nil
	}

	return taskFailure(ctx, t)
}

func isTaskFailed(err error) bool {
	return errors.Is(err, errTaskFailed)
}

// retryStart records one more failed vm.Start() and reports whether another attempt is allowed.
// On give up the spec is left untouched: giveUp persists the terminal state instead.
func retryStart(spec *specs.MachineSpec) bool {
	if spec.StartAttempts+1 >= maxStartAttempts {
		return false
	}

	spec.StartAttempts++
	spec.VmStartTask = ""

	return true
}

// giveUp destroys the machine VM and records cause as the terminal failure.
//
// A plain error returned from a step rolls back all of its state changes, so the failure
// is persisted through a requeue error first. On the next reconcile the step sees Failure
// and returns it as a plain error, putting the request into the failed stage without
// touching Proxmox again.
func (p *Provisioner) giveUp(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine], cause error) error {
	spec := pctx.State.TypedSpec().Value

	logger.Error("giving up provisioning, destroying VM", zap.Int32("vmid", spec.Vmid), zap.Error(cause))

	if err := p.destroyVM(ctx, logger, spec.Node, spec.Vmid); err != nil {
		return fmt.Errorf("%w; failed to destroy VM: %w", cause, err)
	}

	if pool := spec.Pool; pool != "" {
		p.cleanupPool(ctx, logger, pool)
	}

	spec.Vmid = 0
	spec.Failure = cause.Error()
	spec.VmStartTask = ""

	return controller.NewRequeueError(cause, time.Second)
}

// destroyVM stops (unless already stopped) and deletes the VM, treating an already removed VM or node as success.
func (p *Provisioner) destroyVM(ctx context.Context, logger *zap.Logger, node string, vmid int32) error {
	vm, err := p.getVM(ctx, node, vmid)
	if err != nil {
		// The VM, or the node it was provisioned on, was removed out-of-band
		// (directly in Proxmox). There is nothing left to tear down.
		if isAlreadyGoneErr(err) {
			logger.Info("VM or its node no longer exists, treating as already deleted",
				zap.String("node", node), zap.Int32("vmid", vmid), zap.Error(err))

			return nil
		}

		return err
	}

	if !vm.IsStopped() {
		task, stopErr := vm.Stop(ctx)
		if stopErr != nil {
			return stopErr
		}

		if stopErr = p.waitForTaskToFinish(ctx, task); stopErr != nil {
			return stopErr
		}
	}

	task, err := vm.Delete(ctx, nil)
	if err != nil {
		return err
	}

	return p.waitForTaskToFinish(ctx, task)
}

// taskPollInterval is how often waitForTaskToFinish polls a task, tests shorten it.
var taskPollInterval = time.Second * 5

func (p *Provisioner) waitForTaskToFinish(ctx context.Context, t *proxmox.Task) error {
	ticker := time.NewTicker(taskPollInterval)

	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := t.Ping(ctx); err != nil {
				return err
			}

			switch {
			case t.IsFailed:
				return taskFailure(ctx, t)
			case t.IsSuccessful:
				return nil
			}
		}
	}
}

// taskFailure builds the error for a task that finished without success. Proxmox puts only a short
// summary into the exit status (e.g., "start failed: QEMU exited with code 1"), the actual reason is in
// the task log, so the error carries the last lines of it too.
func taskFailure(ctx context.Context, t *proxmox.Task) error {
	err := fmt.Errorf("%w: %s %s on node %q: %s", errTaskFailed, t.Type, t.ID, t.Node, cmp.Or(t.ExitStatus, t.Status))

	log, logErr := t.Log(ctx, 0, 1000)
	if logErr != nil {
		return fmt.Errorf("%w (failed to read the task log: %w)", err, logErr)
	}

	lineNumbers := slices.Sorted(maps.Keys(log))

	lines := make([]string, 0, len(lineNumbers))

	for _, n := range lineNumbers {
		line := strings.TrimSpace(log[n])

		// the final "TASK ERROR: ..." line repeats the exit status
		if line == "" || strings.HasPrefix(line, "TASK ") {
			continue
		}

		lines = append(lines, line)
	}

	if len(lines) == 0 {
		return err
	}

	return fmt.Errorf("%w, task log: %s", err, strings.Join(lines[max(0, len(lines)-taskLogTailLines):], " | "))
}

type nodeStatus struct {
	Name                     string
	MemoryFree               float64
	FreeMem                  uint64
	SameMachineRequestSetVMs int
	TotalVMs                 int
}

// shouldCountSetVMs disables the client-side set spread under HA, where Proxmox owns placement.
func shouldCountSetVMs(data Data, hasSet bool) bool {
	return hasSet && data.HA == nil
}

// isAlreadyGoneErr reports whether err means the VM, or the node it lived on,
// no longer exists in Proxmox — e.g. it was deleted or the node was removed
// out-of-band. On teardown such a machine has nothing left to clean up, so the
// caller treats it as already deprovisioned instead of failing forever.
//
// go-proxmox flattens every 500 into errors.New(res.Status) with no type or
// status code (proxmox.go handleResponse), so the reason phrase is the only
// signal. The phrasings matched here are, respectively: a missing VM config
// file, a node dropped from the cluster, and a node whose hostname no longer
// resolves while Proxmox proxies the per-node request.
func isAlreadyGoneErr(err error) bool {
	if err == nil {
		return false
	}

	msg := err.Error()

	switch {
	case strings.Contains(msg, "does not exist"):
		return true
	case strings.Contains(msg, "no such node"):
		return true
	case strings.Contains(msg, "hostname lookup") && strings.Contains(msg, "failed to get address info"):
		return true
	default:
		return false
	}
}

func pickNode(nodeInfoList []nodeStatus) nodeStatus {
	// Auto-pick node with most free memory and with the least number of machines from the same machine request set
	slices.SortFunc(nodeInfoList, func(a, b nodeStatus) int {
		if c := cmp.Compare(a.SameMachineRequestSetVMs, b.SameMachineRequestSetVMs); c != 0 {
			return c
		}

		return -cmp.Compare(a.MemoryFree, b.MemoryFree)
	})

	return nodeInfoList[0]
}
