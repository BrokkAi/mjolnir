# AWS EC2 machines

Mjolnir provisions persistent EC2 hosts with Podman. Sessions share the host
and build cache; closing a session removes its container. The host remains
until `mj ec2 destroy` terminates it.

## Persistent Podman hosts

Mjolnir uses the AWS SDK for Go v2 to make AWS requests directly and resolves
credentials through its standard AWS credential chain. You need OpenSSH to
manage the host. Installing the AWS CLI is optional.

The SDK does not use cached AWS CLI `AssumeRole` credentials or prompt for MFA
from `mfa_serial`. For unattended operations, use an already signed-in IAM
Identity Center (SSO) profile or configure `credential_process` with a
noninteractive provider that can refresh credentials.

Existing EC2 hosts and snapshots reuse the saved AWS profile name. When
changing providers, keep that profile name, AWS account, role, and region, and
ensure the provider supplies the final identity without an `mfa_serial` prompt.

```console
mj ec2 create <instance-type> --zone us-east-1a --name builder --cpus 4 --memory-gib 8
mj ec2 list
mj new --workspace work --profile codex --target builder --bundle project
mj ec2 destroy builder
```

The required `--cpus` and `--memory-gib` flags set the default size for each session container.

`create` launches the current official Ubuntu 24.04 image for the instance's
CPU architecture, installs rootless Podman, and waits for EC2 status checks and
cloud-init. It adds the SSH machine and Podman target to your live configuration,
then preloads mj's dev image through the same image refresher used by the daemon.
A session launched while that preload is running waits on mj's shared image gate
instead of starting another download. If preloading fails, creation keeps the
host registered and prints a warning; the daemon can retry the download.
Raw SSH sessions are disabled for this host; SSH is still used to manage Podman.
The VM stays running across session suspension and destruction. Its on-demand
compute, storage, and network charges continue until you stop or destroy it.

Add `--spot` to request a one-time Spot host. Optionally pass
`--spot-max-price <USD/h>`; without it the On-Demand price is the cap.
Capacity refusals advance through the requested type and zone preferences.
A maximum price below the Spot price stops the search instead, because AWS
keeps that request open and may still fill it; run `mj ec2 destroy` on the
operation to cancel it. Spot hosts cannot be stopped or started. AWS may reclaim them
with approximately two minutes of best-effort notice. A daemon-owned IMDSv2 watcher on every active Spot Podman host flushes the live checkpoint mirror and, when enabled, `.mj/keep` to S3. Add `--auto-replace` with `--spot` to provision a replacement and resume interrupted sessions automatically. `mj ec2 destroy` also cancels an outstanding Spot
request. Tagging the request requires EC2 RunInstances and CreateTags
permissions for the `spot-instances-request` resource.

Running sessions publish live-delta checkpoints to the daemon’s local `session-mirrors/` store on worker attach, turn completion, Git ref or commit changes, an EC2 Spot interruption notice, and explicit Suspend. Work after the latest published mirror can still be lost if the target disappears.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) holds large scratch files, evidence, and receipts. It is excluded from Git and daemon checkpoint mirrors. Move to another machine transfers it directly; Suspend discards it after the keep-discard consent prompt.

On Spot EC2 targets, `.mj/keep` syncs to S3 by default; on non-Spot EC2 targets, opt in with `keep_s3 = true` (the EC2 target setting; Automatic enables it on Spot) or `mj ec2 create --keep-s3`. The default bucket, `mj-keep-<account-id>-<region>`, is created lazily with public access blocked, AES-256 default encryption, versioning off, and a one-day abort-incomplete-multipart rule. Override it with `keep_bucket = "s3://bucket[/prefix]"` or `--keep-bucket s3://bucket[/prefix]`; use `keep_bucket = "off"` or `--keep-bucket off` to disable sync, including on Spot.

The daemon presigns short-lived URLs with its AWS credentials and sends them over the SSH relay; no IAM instance role is required. The worker uploads changed files directly to S3 on attach, turn completion, Git ref or commit changes, and Spot interruption notices, using multipart uploads above 16 MiB; the daemon completes multipart uploads and deletes removed keys. After EC2 host loss, automatic replacement or `mj resume` onto any target downloads and SHA-256-verifies saved files before starting the worker. A failed download or verification aborts Resume before worker start, preventing an empty directory from overwriting S3. Spot loss fencing preserves the prefix; intentional Suspend, Destroy, or Move to a target without matching S3 keep deletes the session prefix and incomplete multipart uploads.

Create also raises the host's kernel limits for many containers at once
(`/etc/sysctl.d/90-mj-limits.conf`: inotify instances and watches, keyring
quota); `mj ec2 tune <name>` re-applies that file to an existing host.

The instance type is required. `--zone` is required and supplies the region;
`--region` can override region inference. `--aws-profile` selects AWS credentials,
independently of mj's harness profiles. The default subnet must have an internet
gateway; use `--subnet` for another public subnet in that zone. The command
creates a tagged Elastic IP (stable across stop/start), a dedicated SSH key,
and a security group allowing SSH only from the
controller's discovered public IPv4, or the explicit `--ssh-cidr`. It requires
IMDSv2 and attaches an encrypted 16 GiB gp3 OS root disk plus an encrypted
200 GiB gp3 data disk formatted as XFS (`reflink=1`, mounted at `/mnt/ebs`).
`--disk-gib` sets the data disk size, `--disk-mbps` sets its throughput in
MiB/s, and `--disk-iops` sets its provisioned IOPS.
Omitted performance options use AWS's gp3 defaults (125 MiB/s and 3,000 IOPS).
AWS validates the requested size/performance combination against its
[gp3 limits](https://docs.aws.amazon.com/ebs/latest/userguide/general-purpose.html).
For example:

```console
mj ec2 create <instance-type> --zone us-east-1a --name builder --cpus 4 --memory-gib 8 \
  --disk-gib 512 --disk-mbps 500 --disk-iops 12000
```

`/tmp` and `/home/ubuntu` are bind-mounted onto `/mnt/ebs` by filesystem UUID,
keeping repository caches, staged uploads, and temporary files off the OS disk.
Every Podman host gets mj's pinned `mbx` with no linker selection, because
containers read the host's mbx configuration as-is (see
[Build cache](/containers/#build-cache-mbx)). Without local NVMe SSDs, Podman uses rootless native OverlayFS under
`/home/ubuntu/.local/share/containers/storage` and `mbx` uses `/mnt/ebs/mbx` on
the XFS EBS volume.

Instances with local NVMe SSDs, such as C8id or M8id, automatically use those
SSDs for a striped ZFS pool. Only devices identified as EC2 instance storage
enter the pool; EBS remains the OS and home disk. `--zfs-cache` additionally refuses an
instance type without suitable local NVMe storage.

The pool mounts at `/mnt/nvme` with lz4 compression, 128 KiB records,
`xattr=sa`, and relative access times. Podman's writable layers and named
volumes live at `/mnt/nvme/podman`, using rootless OverlayFS through
`fuse-overlayfs`. Each mj container has its own Podman volume mounted at `/tmp`,
so both its workspace layer and temporary files use NVMe. On local-NVMe hosts, `mbx` lives at
`/mnt/nvme/mbx`.

Local SSD contents survive a reboot but are lost on stop/start, hibernation,
or termination, including all container workspaces and `/tmp` volumes. Suspend
sessions to verified checkpoints before stopping the host when their work must
survive. A boot service imports the existing pool or recreates empty storage
after instance-store loss. Rootless user services wait for it; disks with
unrelated signatures are never formatted.

`list` shows tagged hosts and unfinished local creates. With no `--region`, it
queries regions in your saved provisioning records for the selected AWS profile,
or uses the SDK's configured default region when there are no records. Pass
`--region` to discover hosts created from another controller. Add `--json` for
machine-readable output on `create` and `list`.

Every create prints an operation ID and cleanup command before allocating cloud
resources. If bootstrap, target registration, or a cloud request fails, the
owned resources and SSH key remain available for inspection. Use `list`, then
`destroy <operation-id>` to clean up before retrying. A lost launch response is
recoverable through the same operation's AWS tags; do not manually retry an
uncertain launch with a fresh client token. An uncertain launch remains in `list`
with its client token and the discovery searches. Each `destroy` retry searches
again by instance client token and operation tags (and spot request tags for a
Spot launch). If AWS still returns no instance, the record and keys are retained.
EC2's instance inventory is eventually consistent, so `destroy` also retains the
record when it cannot see an instance ID that `RunInstances` acknowledged; retry
after AWS catches up. Once termination is confirmed, the record keeps that fact
so a retry can finish partial cleanup after EC2 stops listing the terminated VM.
After checking the AWS console yourself, `mj ec2 destroy <operation-id>
--forget-uncertain` deletes only the local operation record and its keys; it does
not delete AWS resources or remove configuration. It also accepts a record whose
acknowledged instance EC2 did not list. That case rechecks the recorded account,
region, and instance ID first and refuses while EC2 lists the instance, but a
still-lagging inventory cannot prove an instance is gone: only use this after
confirming in the AWS console that no instance runs.

`destroy` accepts a target name, instance ID, or operation ID. It permanently
terminates the selected managed VM, including all sessions and its EBS disks,
then releases its tagged Elastic IP and removes only its tagged security
group/key pair, matching mj configuration,
and local key files. It preserves credentials and configuration until cloud
termination succeeds, and can be repeated after partial cleanup. It does not
terminate VMs without the `mj:managed-by=mj-ec2` ownership tag. Any session
records on a destroyed host retain their transcript but can no longer reach
that host; suspend or destroy sessions first when you want their recovery data
or normal session cleanup preserved.

AWS permissions include EC2 instance/image/subnet/type discovery, tagged key
pair and security group creation/deletion, ingress authorization, launching,
status checks, termination, Elastic IP allocation/association/release, and SSM `GetParameter` for the public Ubuntu image.
No IAM role or VPC is created.
