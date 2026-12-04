# Keep home and temporary files on the persistent EBS ZFS pool.
udevadm settle
root_source=$(findmnt -n -o SOURCE /)
root_parent=$(lsblk -ndo PKNAME "$root_source")
if [ -z "$root_parent" ]; then
    echo "Cannot determine parent disk of / ($root_source)" >&2
    exit 1
fi
root_disk="/dev/$root_parent"
ebs_disks=()
partition_suffix=-part1
# The volume-ID link survives changes in NVMe enumeration across stop/start.
# Match just the whole-disk alias, omitting partition and namespace aliases.
for disk in /dev/disk/by-id/nvme-Amazon_Elastic_Block_Store_vol*; do
    [[ -e "$disk" && "${disk##*/}" =~ ^nvme-Amazon_Elastic_Block_Store_vol[[:xdigit:]]+$ ]] || continue
    device=$(readlink -f "$disk")
    if [ "$device" != "$root_disk" ]; then
        ebs_disks+=("$disk")
    fi
done
if [ "${#ebs_disks[@]}" -eq 0 ] && [ "$root_disk" = /dev/xvda ] && [ -b /dev/xvdf ]; then
    ebs_disks=(/dev/xvdf)
    partition_suffix=1
fi
if [ "${#ebs_disks[@]}" -ne 1 ]; then
    echo "Expected 1 secondary EBS volume besides $root_disk, found ${#ebs_disks[@]}: ${ebs_disks[*]:-none}" >&2
    exit 1
fi
ebs_disk=${ebs_disks[0]}
if ! zpool list -H -o name mjebs >/dev/null 2>&1; then
    signatures=$(wipefs --no-act --noheadings --output TYPE "$ebs_disk")
    if [ -z "$signatures" ]; then
        /usr/local/sbin/mj-ec2-create-pool -m legacy mjebs "$ebs_disk"
    else
        # Whole-disk pools put their labels on partition 1 when ZFS partitions the disk.
        import_devices=(-d "$ebs_disk")
        ebs_partition="$ebs_disk$partition_suffix"
        if [ -e "$ebs_partition" ]; then
            import_devices+=(-d "$ebs_partition")
        fi
        if ! zpool import -N "${import_devices[@]}" mjebs; then
            echo "Refusing to format $ebs_disk with existing signatures: $signatures" >&2
            exit 1
        fi
    fi
fi
mkdir -p /mnt/ebs
# A legacy mount lets systemd order the bind mounts after ZFS pool import.
awk '$1 !~ /^#/ && $2 == "/mnt/ebs" { found=1 } END { exit !found }' /etc/fstab \
    || printf 'mjebs /mnt/ebs zfs defaults,x-systemd.requires=zfs-import.target 0 0\n' >> /etc/fstab
mountpoint -q /mnt/ebs || mount /mnt/ebs
if [ "$(findmnt -n -o SOURCE --mountpoint /mnt/ebs)" != mjebs ]; then
    echo '/mnt/ebs is not mounted from the mjebs pool' >&2
    exit 1
fi
install -d -m 1777 -o root -g root /mnt/ebs/tmp
install -d -o ubuntu -g ubuntu /mnt/ebs/mbx
if [ ! -d /mnt/ebs/ubuntu ]; then
    mkdir -p /mnt/ebs/ubuntu
    cp -a /home/ubuntu/. /mnt/ebs/ubuntu/
fi
awk '$1 !~ /^#/ && $2 == "/tmp" { found=1 } END { exit !found }' /etc/fstab \
    || printf '/mnt/ebs/tmp /tmp none bind,x-systemd.requires-mounts-for=/mnt/ebs 0 0\n' >> /etc/fstab
awk '$1 !~ /^#/ && $2 == "/home/ubuntu" { found=1 } END { exit !found }' /etc/fstab \
    || printf '/mnt/ebs/ubuntu /home/ubuntu none bind,x-systemd.requires-mounts-for=/mnt/ebs 0 0\n' >> /etc/fstab
install -d /etc/systemd/system/user@1000.service.d
cat > /etc/systemd/system/user@1000.service.d/mj-ebs.conf <<'UNIT'
[Unit]
RequiresMountsFor=/mnt/ebs /home/ubuntu /tmp
UNIT
systemctl daemon-reload
mountpoint -q /tmp || mount /tmp
mountpoint -q /home/ubuntu || mount /home/ubuntu
chmod 1777 /tmp
for path in /tmp /home/ubuntu; do
    if [ "$(findmnt -n -o FSTYPE --mountpoint "$path")" != zfs ]; then
        echo "$path is not mounted on ZFS" >&2
        exit 1
    fi
done
reflink_probe=$(mktemp /mnt/ebs/mbx/.mj-reflink.XXXXXX)
printf x > "$reflink_probe"
# Older OpenZFS releases reject clones of blocks in an uncommitted transaction group.
zpool sync mjebs
cp --reflink=always "$reflink_probe" "$reflink_probe.clone"
rm -f "$reflink_probe" "$reflink_probe.clone"
