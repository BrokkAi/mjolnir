cat > /usr/local/sbin/mj-ec2-create-pool <<'POOL'
#!/bin/bash
set -euo pipefail
# Match the dataset settings used by /mnt/optane.
exec zpool create -o ashift=12 -O compression=lz4 -O recordsize=128K \
    -O xattr=sa -O dnodesize=auto -O atime=on -O relatime=on "$@"
POOL
chmod 0755 /usr/local/sbin/mj-ec2-create-pool
