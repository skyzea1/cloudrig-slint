# VM Transitions & Persistent Disk Upgrades

CloudRig separates the ephemeral **OS boot disk** from your **persistent games library disk** on GCP and AWS so you can swap GPU types, switch between Spot and On-Demand, move across zones/regions, or expand storage without re-downloading your games.

## 1. Storage Layout in CloudRig

| Disk | Naming | Default Setting | Auto-Delete / `DeleteOnTermination` | Purpose |
| :--- | :--- | :--- | :--- | :--- |
| **GCP Boot Disk** | `<GCP_INSTANCE_NAME>` | `GCP_DISK_GB=60` | `true` | OS (Ubuntu 22.04 or Windows 11 Pro), NVIDIA drivers, Tailscale, Sunshine, Steam client. |
| **GCP Persistent Games Disk** | `<GCP_INSTANCE_NAME>-games` | `GCP_GAMES_DISK_GB=100` | `false` | Secondary disk mounted at `/home/gamer/Games` (Linux) or `G:\` (Windows). Survives VM deletion unless you explicitly opt to purge disks. |
| **AWS Root EBS Volume** | `<AWS_INSTANCE_NAME>` (`/dev/sda1`) | `AWS_DISK_GB=80` | `true` | Root EBS volume (`gp3`/`gp2`/`io2`) for OS, NVIDIA drivers, Tailscale, Sunshine, and Steam client. |
| **AWS Persistent Games EBS Volume** | `<AWS_INSTANCE_NAME>-games` (`/dev/sdf`) | `AWS_GAMES_DISK_GB=100` | `false` (`DeleteOnTermination: false`) | Secondary persistent EBS volume attached at `/dev/sdf` and mounted at `/home/gamer/Games` by `UUID` (Linux) or a persistent drive letter (Windows), ignoring ephemeral EC2 NVMe Instance Storage. Survives VM termination unless explicitly purged. |

---

## 2. Transitioning a VM While Retaining the Same Disk (Same Zone)

Use this procedure when upgrading/downgrading your GPU (e.g., `NVIDIA T4` → `NVIDIA L4`), changing vCPU/RAM shape, switching Spot ↔ On-Demand, or rebuilding the OS in the **same GCP zone**:

1. **Delete the current VM while keeping the games disk:**
   - **GUI:** Open **Home** → click **Destroy Box** → leave **"Include disks and related resources" UNCHECKED** → confirm **Yes, Delete VM**.
   - **CLI:**
     ```powershell
     cloudrig gcp destroy
     ```
   - GCP deletes the VM and its OS boot disk, while `<GCP_INSTANCE_NAME>-games` remains intact in the zone.
2. **Select the new VM configuration:**
   - Open the **Machine** tab, choose your new GPU type, GPU count, machine shape, Spot/On-Demand mode, or OS mode, and ensure **GCP Instance Name** (`GCP_INSTANCE_NAME`) and **GCP Zone** (`GCP_ZONE`) stay the same.
   - Click **Save Machine Settings**.
3. **Create the new VM:**
   - Return to **Home** and click **Create / Build Box** (or run `cloudrig gcp create`).
   - `EnsureGamesDisk` detects the existing `<GCP_INSTANCE_NAME>-games` disk (`HTTP 200`), verifies its GCP `os-mode` label matches the target `VM_OS_MODE`, and automatically re-attaches it (`deviceName: cloudrig-games`, `autoDelete: false`) without formatting it.
   - On Linux, `lib/bootstrap.sh` detects the existing `ext4` filesystem via `blkid` and mounts it directly at `/home/gamer/Games`. On Windows, the existing NTFS partition is preserved and mounted automatically.

> **Protection on Linux ↔ Windows transitions:** Linux formats the persistent games disk directly as `ext4` (without a partition table), whereas Windows uses GPT + `NTFS`. CloudRig enforces two layers of protection against accidental cross-OS wipes:
> 1. **Control-plane `os-mode` label guard (`EnsureGamesDisk`):** Newly created games disks are labeled `os-mode=linux` or `os-mode=windows`. If you switch `VM_OS_MODE` and try to attach an existing disk with a conflicting `os-mode` label, `cloudrig gcp create` aborts before resizing or creating the VM and prompts you to snapshot/delete the disk or switch `VM_OS_MODE` back.
> 2. **Guest-side Windows `ext4` & raw-header guard:** Legacy disks created before `os-mode` labeling are still allowed to attach, and before Windows initializes any `RAW` secondary disk it reads the first 2048 bytes of `\\.\PhysicalDrive<N>`. If an `ext4` superblock signature (`0x53 0xEF` at offset `0x438`) or any non-zero bytes are present, Windows refuses to initialize or format the disk and logs a warning to `C:\cloudrig-disk.log`.

---

## 3. Cross-Zone or Cross-Region VM Transitions (GCP)

GCP persistent disks are **zonal** resources—a disk in `asia-southeast1-b` cannot be attached directly to a VM in `asia-southeast1-a` or `us-central1-a`. Use global snapshots to move your games disk across zones or regions:

1. **Snapshot the existing games disk:**
   - **GUI:** Open **Spending** → click **Create Snapshot Now**.
   - **CLI:**
     ```powershell
     cloudrig gcp snapshot create
     cloudrig gcp snapshot list
     ```
2. **Delete the old VM (and optionally the old zonal disk once the snapshot is `READY`):**
   ```powershell
   cloudrig gcp destroy
   # Optional: delete the old zonal disk and daily stop schedule after verifying the snapshot is READY
   # (keeps global snapshots intact; add --include-snapshots only if you also want to delete snapshots from that exact zonal disk)
   cloudrig gcp destroy --include-disks
   ```
3. **Switch to the new Region & Zone** in the **Machine** tab (or via `cloudrig config set GCP_ZONE <target-zone>`).
4. **Restore the games disk in the new zone** (optionally growing its size at the same time):
   ```powershell
   cloudrig gcp disk restore <snapshot-name> --size 200
   ```
5. **Create the new VM** (`Create / Build Box` or `cloudrig gcp create`). CloudRig attaches the restored `<GCP_INSTANCE_NAME>-games` disk in the new zone.

---

## 4. Upgrading to a Larger Disk Size

GCP persistent disks can **only be increased** in size (never shrunk). CloudRig supports two upgrade paths:

### Option A: Live / Online Disk Resize via CLI (No VM Rebuild Required)

You can expand either the persistent games disk or the boot disk while the VM is running or stopped:

```powershell
# Expand the persistent games disk (<GCP_INSTANCE_NAME>-games) to 250 GB
cloudrig gcp disk resize 250

# Expand the OS boot disk (<GCP_INSTANCE_NAME>) to 100 GB
cloudrig gcp disk resize 100 --boot

# Expand a specific named disk in the current zone
cloudrig gcp disk resize 300 --name my-custom-disk
```

This calls the Compute Engine `disks.resize` API and updates `GCP_GAMES_DISK_GB` (or `GCP_DISK_GB`) in `.env`.

### Option B: Automatic Resize During Next VM Transition / Rebuild

If you raise **Persistent Games Disk (GB)** (`GCP_GAMES_DISK_GB`) in the **Machine** tab and click **Save Machine Settings**, the next time you run **Create / Build Box** (`cloudrig gcp create`), `EnsureGamesDisk` compares the requested size against the existing disk's `sizeGb` and automatically grows the disk before attaching it.

### Expanding the Guest OS Filesystem

After GCP increases the underlying block device size, the guest OS filesystem must claim the new space:

- **Automatic on next boot / rebuild:**
  - **Linux (`lib/bootstrap.sh`):** Automatically runs `resize2fs "$GAMES_DEV"` after mounting `/home/gamer/Games`.
  - **Windows (fresh installs via `BuildWindowsBootstrapScript` and custom images via `BuildWindowsBootScript`):** On every boot (executed via the `CloudRigBoot` scheduled task), the shared disk setup helper brings offline secondary disks online, clears read-only flags, runs `Update-HostStorageCache`, and expands secondary Basic NTFS partitions with `Resize-Partition`. Any disk warnings or resize errors are logged to `C:\cloudrig-disk.log`.
- **Immediate expansion on an already-running VM (without rebooting):**
  - **Linux (over `cloudrig ssh`):**
    ```bash
    # For the persistent games disk:
    sudo resize2fs /dev/disk/by-id/google-cloudrig-games
    df -h /home/gamer/Games

    # For the root boot partition (if you resized --boot):
    sudo growpart /dev/sda 1 && sudo resize2fs /dev/sda1
    ```
  - **Windows (PowerShell as Administrator):**
    ```powershell
    $p = Get-Partition -DriveLetter G
    $max = (Get-PartitionSupportedSize -DiskNumber $p.DiskNumber -PartitionNumber $p.PartitionNumber).SizeMax
    Resize-Partition -DiskNumber $p.DiskNumber -PartitionNumber $p.PartitionNumber -Size $max
    ```

### AWS Persistent Games Volume, AZ Pinning, Online Resize & Cross-Zone Migration

On AWS, CloudRig separates the root EBS volume (`/dev/sda1`, `AWS_DISK_GB=80`, `DeleteOnTermination: true`) from the persistent games EBS volume (`<AWS_INSTANCE_NAME>-games` at `/dev/sdf`, `AWS_GAMES_DISK_GB=100`, `DeleteOnTermination: false`; set `AWS_GAMES_DISK_GB=0` to disable):

- **First-time launch:** `ec2 run-instances` creates `/dev/sdf` at launch via `BlockDeviceMappings` with `DeleteOnTermination: false` and tags it `Name=<AWS_INSTANCE_NAME>-games` and `ManagedBy=cloudrig-slint`. Linux and Windows guest scripts filter out ephemeral `Amazon EC2 NVMe Instance Storage` devices and mount only the persistent EBS volume (by `UUID=` in `/etc/fstab` on Linux, or NTFS `Games` partition on Windows).
- **Reusing an existing games volume (Availability Zone pinning):** EBS volumes are zonal. When an available `<AWS_INSTANCE_NAME>-games` volume already exists, CloudRig automatically pins the new EC2 launch to that volume's Availability Zone, re-attaches it at `/dev/sdf` with `DeleteOnTermination: false`, and mounts it without formatting.
- **Online resize:**
  - **On rebuild:** Increase `AWS_GAMES_DISK_GB` in your settings; CloudRig automatically calls `aws ec2 modify-volume` before re-attaching the existing volume, and guest bootstrap expands the filesystem (`resize2fs` on Linux / `Resize-Partition` on Windows).
  - **Live on a running VM:** Expand either the root or persistent games EBS volume via AWS CLI:
    ```powershell
    aws ec2 modify-volume --volume-id <vol-id> --size 200
    ```
    Then expand the guest filesystem (`sudo resize2fs /dev/<ebs-nvme-dev>` for the games volume or `sudo growpart /dev/nvme0n1 1 && sudo resize2fs /dev/nvme0n1p1` for the root volume on Linux; or Disk Management / `Resize-Partition` on Windows).
- **Cross-zone EBS snapshot migration:** If the pinned Availability Zone lacks GPU capacity (or you want to move `<AWS_INSTANCE_NAME>-games` to a different AZ in the same region):
  1. Snapshot the existing games volume:
     ```powershell
     aws ec2 create-snapshot --volume-id <old-vol-id> --description "Migrate <AWS_INSTANCE_NAME>-games"
     ```
  2. Wait for the snapshot to complete, then create a new volume in the target Availability Zone with CloudRig's tags:
     ```powershell
     aws ec2 create-volume `
       --snapshot-id <snap-id> `
       --availability-zone <target-az> `
       --volume-type gp3 `
       --tag-specifications '[{"ResourceType":"volume","Tags":[{"Key":"Name","Value":"<AWS_INSTANCE_NAME>-games"},{"Key":"ManagedBy","Value":"cloudrig-slint"}]}]'
     ```
  3. Delete (or rename the `Name` tag on) the old volume so CloudRig discovers the new volume in `<target-az>` on your next `cloudrig aws create`.
