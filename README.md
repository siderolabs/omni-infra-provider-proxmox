# Omni Infrastructure Provider for Proxmox

Can be used to automatically provision Talos nodes in a Proxmox cluster.

## Requirements

- Proxmox VE cluster
- User account with sufficient permissions to manage VMs and resources (example uses root)
- Omni account and infrastructure provider key
- Network connectivity between the infrastructure provider and your Proxmox cluster

## Running Infrastructure Provider

Create the configuration file for the provider:

```yaml
proxmox:
  username: root
  password: 123456
  url: "https://homelab.proxmox:8006/api2/json"
  insecureSkipVerify: true
  realm: "pam"
```

> **Note:**
>
> - Replace the `url` value with the address of your own Proxmox server.
> - You can use a different user instead of `root` if you grant it the necessary permissions to manage resources in your Proxmox cluster.
> - Instead of `username` and `password`, you can authenticate with an API token by setting `tokenID` (e.g. `omni@pve!provider`) and `tokenSecret`.

Any setting the config file leaves empty is read from an environment variable, so secrets can stay out of the file.
A value set in the file takes precedence over the environment.
When the environment provides everything, `--config-file` can be omitted.

| Config field         | Environment variable           |
| -------------------- | ------------------------------ |
| `url`                | `PROXMOX_URL`                  |
| `username`           | `PROXMOX_USERNAME`             |
| `password`           | `PROXMOX_PASSWORD`             |
| `realm`              | `PROXMOX_REALM`                |
| `tokenID`            | `PROXMOX_TOKEN_ID`             |
| `tokenSecret`        | `PROXMOX_TOKEN_SECRET`         |
| `insecureSkipVerify` | `PROXMOX_INSECURE_SKIP_VERIFY` |

### Using Docker

> **Note:** The `--omni-service-account-key` flag expects an *infra provider key*, not an Omni service account key.
> Make sure to provide the correct key type.

Run the provider using Docker:

```bash
docker run -it -d \
  -v ./config.yaml:/config.yaml \
  ghcr.io/siderolabs/omni-infra-provider-proxmox \
  --config-file /config.yaml \
  --omni-api-endpoint https://<account-name>.omni.siderolabs.io/ \
  --omni-service-account-key <infra-provider-key>
```

### Example Docker Compose

You can also run the provider using Docker Compose.
Create a `docker-compose.yaml` file:

```yaml
services:
  omni-infra-provider-proxmox:
    image: ghcr.io/siderolabs/omni-infra-provider-proxmox
    volumes:
      - ./config.yaml:/config.yaml
    command: >
      --config-file /config.yaml
      --omni-api-endpoint https://<account-name>.omni.siderolabs.io/
      --omni-service-account-key <infrastructure-provider-key>
    restart: unless-stopped
```

Start the provider:

```bash
docker compose up -d
```

## Creating a Machine Class for Auto Provision

To enable automatic provisioning of Talos nodes, you need to define a machine class of type `auto-provision` in Omni.
This class specifies the configuration for new VMs, such as CPU, memory, and disk size.

Example machine class definition:

```yaml
apiVersion: infrastructure.omni.siderolabs.io/v1alpha1
kind: MachineClass
metadata:
  name: proxmox-auto
spec:
  type: auto-provision
  provider: proxmox
  config:
    cores: 4
    memory: 8192 # in MB
    disk_size: 40 # in GB
    storage_selector: 'name == "local-lvm"'
    # Add other Proxmox-specific options as needed
```

Apply the machine class to your Omni account using the Omni UI or CLI.

### Static IP Allocation

Add a `network` section to allocate one static IP address per auto-provisioned VM. Use exactly one pool form: `addresses` with CIDR strings, or an inclusive `range` with `start`, `end`, and `prefix`.
The provider assigns the lowest free address first, stores it on the machine, and configures it on the primary NIC through the NoCloud network config on the cloud-init ISO. Talos reads this config at boot. Additional NICs are not covered.

Set `gateway` and `nameservers` when needed. Both keys are optional; the gateway must use the same address family as the pool. Without the `network` section, VMs continue to use DHCP.

Example with an explicit pool:

```yaml
spec:
  type: auto-provision
  provider: proxmox
  config:
    cores: 4
    memory: 8192
    disk_size: 40
    storage_selector: 'name == "local-lvm"'
    network:
      gateway: 10.219.1.1
      nameservers:
        - 10.219.1.1
      addresses:
        - 10.219.1.41/24
        - 10.219.1.42/24
        - 10.219.1.43/24
```

Use this alternative `range` form instead of `addresses`:

```yaml
    network:
      gateway: 10.219.1.1
      nameservers:
        - 10.219.1.1
      range:
        start: 10.219.1.41
        end: 10.219.1.60
        prefix: 24
```

The provider records each address in the VM description with the `omni-static-ip:` marker. It scans provider-created VMs with a machine-request tag to find free addresses, so allocation survives provider restarts and concurrent provisioning. Deprovisioning frees the address. Anyone who can edit VM descriptions or tags in the Proxmox cluster can influence this bookkeeping, so treat Proxmox users as trusted for IPAM purposes.

For clusters in LANs without DHCP, or small clusters with hand-managed addressing, this removes manual per-VM IP work after scaling.

### Scaling a Cluster with the Machine Class

You can now use above `proxmox-auto` machine class to scale an existing cluster up or down, or to create a new cluster:

- **To scale up:** Increase the desired number of machines in your cluster configuration.
  Omni will automatically provision new VMs using the specified machine class.
- **To scale down:** Decrease the desired number of machines.
  Omni will remove excess VMs accordingly.
- **To create a new cluster:** Specify the machine class in your cluster manifest when creating a new cluster.

Example cluster manifest snippet:

```yaml
spec:
  machineClass: proxmox-auto
  replicas: 3
```

### Storage Selector Requirement During VM Sync

> **Note:**
> During the `vmSync` step, you may encounter an error requiring a Storage Selector.
> This is a CEL (Common Expression Language) expression used to select the appropriate Proxmox storage for VM disk images.
>
> To resolve this, add a `storageSelector` field to your machine class configuration.

```yaml
config:
  ...
  storageSelector: 'name == "local-lvm"'
```

Replace `"local-lvm"` with the name of the storage you want to use for VM disks in your Proxmox cluster.

### Additional Disks

Besides the primary boot disk (`diskSize`, attached as `scsi0`), additional data disks can be attached to each provisioned VM.
Every additional disk requires its own `storage_selector` CEL expression and occupies `scsi1`, `scsi2`, and subsequent slots in list order.

```yaml
config:
  ...
  additional_disks:
    - disk_size: 100 # in GB
      storage_selector: 'name == "local-lvm"'
      disk_ssd: true
      disk_discard: true
    - disk_size: 200
      storage_selector: 'name == "fast-nvme"'
      disk_iothread: true
      disk_cache: writethrough
      disk_aio: io_uring
```

Supported per-disk options: `disk_ssd`, `disk_discard`, `disk_iothread`,
`disk_cache` (`none`, `writethrough`, `writeback`, `directsync`, `unsafe`),
and `disk_aio` (`native`, `threads`, `io_uring`).

This is particularly useful for storage workloads: for example, Longhorn can
consume the extra disks via a Talos `UserVolumeConfig` patch that selects
non-system disks.

### Additional Network Interfaces

Additional NICs can be attached beyond the primary `net0` interface.
They occupy `net1`, `net2`, and subsequent slots in list order.

```yaml
config:
  ...
  additional_nics:
    - bridge: vmbr1
      vlan: 10
      firewall: false
    - bridge: vmbr2 # storage network
```

Supported options: `bridge` (required), `vlan` (optional VLAN tag) and
`firewall` (enable the per-interface firewall, default `false`).

### PCI Device Passthrough

PCI devices can be attached through Proxmox Resource Mappings.
Define the mapping under **Datacenter → Resource Mappings → PCI Devices**, then reference its name in the machine class.
Devices occupy `hostpci0`, `hostpci1`, and subsequent slots in list order.

```yaml
config:
  ...
  machine_type: q35 # recommended for GPU passthrough
  pci_devices:
    - mapping: nvidia-gpu-1
      pcie: true
      primary_gpu: true
    - mapping: intel-igpu
      mdev: i915-GVTg_V5_8
```

Supported options: `mapping` (required), `mdev` (mediated device name),
`pcie` (use PCIe instead of PCI), `primary_gpu` (`x-vga=1`) and `rombar`
(set `false` to disable the ROM BAR).

### USB Device Passthrough

USB devices can be attached through Proxmox Resource Mappings.
Define the mapping under **Datacenter → Resource Mappings → USB Devices**, then reference its name in the machine class:

```yaml
config:
  ...
  usb_devices:
    - mapping: rtl-sdr
      usb3: true
    - mapping: zigbee-controller
```

Devices are assigned to `usb0`, `usb1`, and subsequent slots in list order.
When a machine can run on multiple Proxmox nodes, define each mapping on every
eligible node.

### High Availability

Adding an `ha:` block to the machine class registers each provisioned VM as a Proxmox HA resource
and maintains node-affinity / resource-affinity rules per machine request set
(requires Proxmox VE 9+):

```yaml
config:
  ...
  ha:
    state: started
    resource_affinity: negative # spread the set's VMs across nodes
    node_affinity_nodes:
      - pve1
      - pve2
```

When `ha:` is set, node placement is delegated to Proxmox HA and the provider's
client-side spread is disabled.
For dynamic rebalancing, enable the cluster resource scheduler in `datacenter.cfg`
(`crs: ha=dynamic`, Proxmox VE 9.2+).
See the [Proxmox HA manager documentation](https://pve.proxmox.com/pve-docs/chapter-ha-manager.html).

### Using Executable

Build the project (should have docker and buildx installed):

```bash
make omni-infra-provider-linux-amd64
```

Run the executable:

```bash
_out/omni-infra-provider-linux-amd64 --config config.yaml --omni-api-endpoint https://<account-name>.omni.siderolabs.io/ --omni-service-account-key <service-account-key>
```

## Running Integration Tests

End-to-end tests spin up two Proxmox VE nodes in privileged Docker containers
(via [containerized-proxmox](https://github.com/LongQT-sea/containerized-proxmox)),
form a `pvecm` cluster between them, launch Omni and the provider, then drive the
`omni-integration-test` suite against the provider.

Requirements on the host running the tests:

- Linux kernel 6.8+ with `/dev/kvm` (Intel VT-x or AMD-V enabled)
- Docker 26+ with privileged containers permitted
- `IMAGE_FACTORY_ENTERPRISE_STAGING_TOKEN` set in the environment, an API token for the staging enterprise image factory (CI reads it from the sops-encrypted `.secrets.yaml`). `IMAGE_FACTORY_ENTERPRISE_ENV=prod` selects the production factory and its token `IMAGE_FACTORY_ENTERPRISE_PROD_TOKEN` instead.

Run it via:

```bash
sudo -E make run-integration-test
```

The Proxmox containers, Vault, and Omni are torn down on exit (in CI they are
left in place so the artifact upload steps can collect logs from
`/tmp/proxmox-e2e/`).
