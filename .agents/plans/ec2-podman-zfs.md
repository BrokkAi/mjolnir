# Use compressed ZFS on EC2 Podman data volumes

This ExecPlan follows .agents/PLANS.md. Keep Progress, Surprises & Discoveries, Decision Log, and Outcomes & Retrospective current.

## Purpose / Big Picture

New Podman hosts created by `mj ec2 create` should store data on LZ4-compressed ZFS, including instances without a local SSD. On a new host, `findmnt /mnt/ebs` should show the ZFS data pool and `zfs get compression mjebs` should report `lz4`.

## Progress

- [x] (2026-12-04 22:18Z) Confirmed the current Podman bootstrap formats secondary EBS as XFS and uses ZFS for local instance storage.
- [x] (2026-12-04 22:21Z) Updated Podman cloud-init and its launch and disk-selection fixtures.
- [x] (2026-12-04 22:23Z) Validated the EC2 fixtures and mount unit ordering.
- [x] Verified both production mbx reflink scripts on Optane and reran all 28 EC2 fixtures with the same module options in the generated bootstrap.

## Surprises & Discoveries

The local Optane inventory records `compression=lz4`, `xattr=sa`, `dnodesize=auto`, and `relatime=on`. The existing EC2 instance-store pool already uses LZ4 and the EC2 Podman bootstrap already supports rootless Podman with fuse-overlayfs on ZFS.

Review found that a file sync can return before ZFS commits the transaction group. Syncing just the first-boot probe would leave mbx's own immediate-clone probes subject to the same race.

## Decision Log

Use a separate persistent ZFS pool on the secondary EBS volume and keep the existing local instance-storage pool for Podman and mbx where available. This gives each storage tier its existing lifetime. Scope the change to new hosts because converting a populated XFS volume requires copying its data elsewhere before cutover. Decision recorded 2026-12-04.

Use the same ZFS module settings as /mnt/optane, with both block cloning and waiting for dirty data enabled. This covers the bootstrap probe and mbx's own probes using the same kernel behavior. Decision recorded 2026-12-04.

## Context and Orientation

`mj-cli/src/ec2.rs` assembles cloud-init, the first-boot script EC2 runs on a new host. For Podman it runs `mj-cli/src/ec2_ebs.sh`, then either `ec2_ebs_podman.sh` or `ec2_zfs.sh` depending on local NVMe availability. The secondary EBS volume persists across a stop and start, while local instance storage can be lost.

## Plan of Work

Use the same Optane-style ZFS pool creation settings for the persistent and local pools. Preserve secondary disk detection and reject existing on-disk signatures before pool creation. Let systemd mount the persistent ZFS dataset through fstab after ZFS import and order the home and temporary-directory bind mounts after it. Use the existing ZFS-compatible rootless overlay settings with the EBS graphroot when there is no local NVMe. Leave boot volume creation in EC2's image path.

## Concrete Steps

From the repository root, edit the Podman shell fragments and their assembly in `mj-cli/src/ec2.rs`. Update the fixture that exercises the assembled EC2 launch request and the Bash fixture that exercises device detection, repeated setup, and signature rejection. Run `bash -n` on the edited shell scripts, `git diff --check`, and `mbx test -p brokk-mjolnir --bin mj ec2::tests::` outside the sandbox. The filtered run should report passing EC2 tests, including the fixture where the first NVMe disk is the data volume and the second contains the root filesystem.

## Validation and Acceptance

The launch fixture should exercise Podman with and without local NVMe as well as Nitro. The Bash fixture should show pool creation only on the blank secondary device and verify the fstab mount ordering. The observable outcome on a newly provisioned Podman host is an LZ4-compressed pool at /mnt/ebs, with /tmp and /home/ubuntu still on EBS after reboot and Podman able to use rootless overlay.

## Idempotence and Recovery

A repeated bootstrap can reuse the imported pool. If it was exported during recovery, the bootstrap imports the expected pool using only the selected disk and its first partition. A foreign signature, missing or ambiguous secondary device, or failed mount must stop bootstrap without overwriting data. Existing hosts continue using the storage configured at their original launch.

## Artifacts and Notes

The targeted test run reported `28 passed; 0 failed; 307 filtered out`. The systemd fstab generator emitted `Requires=zfs-import.target` and `After=zfs-import.target` for EBS, and `RequiresMountsFor=/mnt/ebs` for both bind mounts. Bash syntax, rustfmt, and diff checks passed.

## Interfaces and Dependencies

Ubuntu supplies ZFS tools and its pool import units through zfsutils-linux. Use the same two storage mount paths already consumed by the host configuration and keep the EC2 CLI arguments.

## Outcomes & Retrospective

New EBS-backed Podman provisioning creates the compressed pool on the stable volume-ID device link. The existing launch fixture confirms that the local SSD layout is still selected for hosts that have one. Validation used launch fixtures and generated mount units. A live EC2 reboot was outside this validation.

Revision on 2026-12-04 recorded the persistent volume-ID link, validation results, recovery of an exported pool, and replacement of the bootstrap-only sync with the Optane block-cloning settings.
