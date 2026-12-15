# VM Transitions & Persistent Disk Upgrades

CloudRig separates the ephemeral **OS boot disk** from your **persistent games library disk** on GCP and AWS so you can swap GPU types, switch between Spot and On-Demand, move across zones/regions, or expand storage without re-downloading your games.

## 1. Storage Layout in CloudRig

| Disk | Naming | Default Setting | `autoDelete` | Purpose |
| :--- | :--- | :--- | :--- | :--- |
| **GCP Boot Disk** | `<GCP_INSTANCE_NAME>` | `GCP_DISK_GB=60` | `true` | OS (Ubuntu 22.04 or Windows 11 Pro), NVIDIA drivers, Tailscale, Sunshine, Steam client. |
| **GCP Persistent Games Disk** | `<GCP_INSTANCE_NAME>-games` | `GCP_GAMES_DISK_GB=100` | `false` | Secondary disk mounted at `/home/gamer/Games` (Linux) or `G:\` (Windows). Survives VM deletion unless you explicitly opt to purge disks. |
| **AWS Root EBS Volume** | `/dev/sda1` (`<AWS_INSTANCE_NAME>`) | `AWS_DISK_GB=80` | `true` | OS boot EBS volume (`gp3`/`gp2`/`io2`). Persist across transitions via EBS Snapshot/AMI. |
| **AWS Persistent Games Volume** | `/dev/sdf` (`<AWS_INSTANCE_NAME>-games`) | `AWS_GAMES_DISK_GB=100` | `false` | Separate persistent EBS volume (`DeleteOnTermination: false`) mounted at `/home/gamer/Games` (Linux, by filesystem `UUID=`) or as the `Games` drive (Windows). Survives VM deletion unless you purge disks. |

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
   - `EnsureGamesDisk` detects the existing `<GCP_INSTANCE_NAME>-games` disk (`HTTP 200`) and automatically re-attaches it (`deviceName: cloudrig-games`, `autoDelete: false`) without formatting it.
   - On Linux, `lib/bootstrap.sh` detects the existing `ext4` filesystem via `blkid` and mounts it directly at `/home/gamer/Games`. On Windows, the existing NTFS partition is preserved and mounted automatically.

> **Note on Linux ↔ Windows transitions:** Linux formats the persistent games disk as `ext4`, whereas Windows uses `NTFS`. If you switch OS families, back up saves or use a separate disk/snapshot rather than reusing an `ext4` disk directly on Windows.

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
   # Optional: delete the old zonal disk after verifying the snapshot is READY
   # cloudrig gcp destroy --include-disks  (NOTE: also deletes snapshots matching the disk prefix — prefer deleting only the old disk in GCP Console or keeping the snapshot first!)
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
  - **Windows (`BuildWindowsBootstrapScript`):** Automatically runs `Resize-Partition` on secondary Basic partitions when unallocated space is detected.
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

### AWS Persistent Games Volume & EBS Upgrades

On AWS, CloudRig provisions a root EBS volume (`/dev/sda1`, `AWS_DISK_GB=80`, `DeleteOnTermination: true`) and, when `AWS_GAMES_DISK_GB > 0` (default `100`), a separate persistent EBS games volume at `/dev/sdf` (`DeleteOnTermination: false`, tagged `Name=<AWS_INSTANCE_NAME>-games` and `ManagedBy=cloudrig-slint`):

- **First-time launch:** `/dev/sdf` is included atomically in `ec2 run-instances --block-device-mappings` with `DeleteOnTermination: false` and tagged after launch. If a Spot Availability Zone has no GPU capacity, `run-instances` fails cleanly without creating an orphaned EBS volume and retries the next Availability Zone.
- **VM rebuilds (same Availability Zone):** When you destroy a VM without purging disks and create a new one, CloudRig finds the existing `available` `<AWS_INSTANCE_NAME>-games` volume, places the new instance in that volume's Availability Zone, and re-attaches it at `/dev/sdf` with `DeleteOnTermination: false` without reformatting it.
- **Ephemeral NVMe exclusion:** AWS Nitro GPU families (`g4dn.*`, `g5.*`, `g6.*`, `g6e.*`) include local ephemeral `Amazon EC2 NVMe Instance Storage` disks whose contents are wiped on stop/start. Both Linux (`lib/bootstrap.sh`, inspecting `/sys/block/nvme*n1/device/model` and writing a `UUID=` entry to `/etc/fstab` to survive NVMe renumbering) and Windows (`BuildWindowsBootstrapScript`, filtering `Get-Disk`) ignore `Amazon EC2 NVMe Instance Storage` and mount only the persistent `Amazon Elastic Block Store` games volume.

To expand an existing AWS EBS volume (either root or `<AWS_INSTANCE_NAME>-games`):

- **Automatic games volume resize on rebuild:** Increase `AWS_GAMES_DISK_GB` in `.env` (or the **Machine** tab) before creating the rebuilt VM; CloudRig calls `aws ec2 modify-volume` automatically before attaching the existing volume.
- **Live / online resize without rebuilding:**

```powershell
aws ec2 modify-volume --volume-id <vol-id> --size 200
```

Then expand the guest filesystem:
- **Linux:** For the persistent games disk (mounted at `/home/gamer/Games`), run `sudo resize2fs "$(findmnt -n -o SOURCE /home/gamer/Games)"` (or reboot/rebuild, where `lib/bootstrap.sh` runs `resize2fs` automatically). For the root boot volume, run `sudo growpart /dev/nvme0n1 1 && sudo resize2fs /dev/nvme0n1p1`.
- **Windows:** Disk Management or `Resize-Partition` on the `Games` drive (also expanded automatically on rebuild by `BuildWindowsBootstrapScript`).

To keep root OS state across EC2 instance-type transitions, stop the instance and change its instance type (`aws ec2 modify-instance-attribute`), or create an AMI/EBS snapshot and set `AWS_CUSTOM_AMI`.
