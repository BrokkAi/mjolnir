// Port of mj-cli/src/ec2.rs: the user-data scripts a new EC2 host boots
// with, and the shell scripts they are made of (mj-cli/src/ec2_*.sh, copied
// under data/).

package controller

import (
	_ "embed"
	"strings"
)

//go:embed data/ec2_ebs.sh
var Ec2EBSScript string

//go:embed data/ec2_ebs_podman.sh
var Ec2EBSPodmanScript string

//go:embed data/ec2_sshd.sh
var Ec2SSHDScript string

//go:embed data/ec2_sysctl.sh
var Ec2SysctlScript string

//go:embed data/ec2_zfs.sh
var Ec2ZFSScript string

//go:embed data/ec2_zpool.sh
var Ec2ZpoolScript string

// Ec2Bootstrap is the script a Podman host boots with: SSH and kernel
// limits, rootless Podman, and the storage of the data disk (ZFS on local
// NVMe, or on the EBS volume).
func Ec2Bootstrap(zfsCache bool) string {
	storageSetup := Ec2EBSPodmanScript
	if zfsCache {
		storageSetup = Ec2ZFSScript
	}
	return strings.Join([]string{
		"#!/bin/bash\nset -euxo pipefail\n",
		Ec2SSHDScript, "\n",
		Ec2SysctlScript, "\n",
		`export DEBIAN_FRONTEND=noninteractive
apt-get update
# Match /mnt/optane so mbx can clone files immediately after writing.
printf 'options zfs zfs_bclone_enabled=1 zfs_bclone_wait_dirty=1\n' > /etc/modprobe.d/mj-zfs.conf
apt-get install -y podman uidmap slirp4netns fuse-overlayfs dbus-user-session git curl ca-certificates zfsutils-linux
modprobe zfs
`,
		Ec2ZpoolScript, "\n",
		Ec2EBSScript, "\n",
		storageSetup, "\n",
		`loginctl enable-linger ubuntu
systemctl start user@1000.service
sudo -u ubuntu XDG_RUNTIME_DIR=/run/user/1000 podman info --format '{{.Host.Security.Rootless}}:{{.Store.GraphDriverName}}'
`,
	}, "")
}

// Ec2NitroBootstrap is the script a Nitro host boots with: SSH, and the
// pinned Firecracker and crane releases.
func Ec2NitroBootstrap(architecture string) string {
	releaseArchitecture := "x86_64"
	if architecture == "arm64" {
		releaseArchitecture = "aarch64"
	}
	// Crane hashes are from the checksums.txt release asset for google/go-containerregistry v0.22.1.
	// Firecracker hashes are from the matching firecracker-v1.18.0-<arch>.tgz.sha256.txt assets.
	craneHash, firecrackerHash := "0ab7a1d6932a213aed964ce97666c3077fe691c8606413674a8b3e0b9ec4cda0", "1ac8eec866dd5eea14efecf6323e22b23eea24054545338a5b34bc5bca6623cd"
	craneArchitecture := "x86_64"
	if architecture == "arm64" {
		craneHash, firecrackerHash = "898c0cff975f898a33e8c4580bdafb0e7c02c7faa33374e946762f97c4ab7110", "2a6130ff0338901ff9d7fbd73ce046c6b1c6123889dc84a34d678aa53bd0c0c2"
		craneArchitecture = "arm64"
	}
	return strings.NewReplacer(
		"{ssh_setup}", Ec2SSHDScript,
		"{release_arch}", releaseArchitecture,
		"{firecracker_hash}", firecrackerHash,
		"{crane_hash}", craneHash,
		"{crane_arch}", craneArchitecture,
	).Replace(`#!/bin/bash
set -euxo pipefail
{ssh_setup}
# AL2023 ships curl-minimal, which provides curl and conflicts with the curl package.
dnf install -y nftables e2fsprogs dracut git tar
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fL --retry 3 -o "$tmp/firecracker.tgz" https://github.com/firecracker-microvm/firecracker/releases/download/v1.18.0/firecracker-v1.18.0-{release_arch}.tgz
echo '{firecracker_hash}  '"$tmp/firecracker.tgz" | sha256sum -c -
tar -xzf "$tmp/firecracker.tgz" -C "$tmp"
install -m 0755 "$tmp/release-v1.18.0-{release_arch}/firecracker-v1.18.0-{release_arch}" /usr/local/bin/firecracker
install -m 0755 "$tmp/release-v1.18.0-{release_arch}/jailer-v1.18.0-{release_arch}" /usr/local/bin/jailer
curl -fL --retry 3 -o "$tmp/crane.tgz" https://github.com/google/go-containerregistry/releases/download/v0.22.1/go-containerregistry_Linux_{crane_arch}.tar.gz
echo '{crane_hash}  '"$tmp/crane.tgz" | sha256sum -c -
tar -xzf "$tmp/crane.tgz" -C "$tmp" crane
install -m 0755 "$tmp/crane" /usr/local/bin/crane
# Takes effect at the next boot; ` + "`mj ec2 create`" + ` reboots once cloud-init finishes.
grubby --update-kernel=ALL --args="nitro_enclaves.mempool=95%-1G"
`)
}
