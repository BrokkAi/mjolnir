# `install -d` creates missing parents as root, so make ~/.config and ~/.local
# the user's own first; otherwise ubuntu cannot create directories beside these.
install -d -o ubuntu -g ubuntu /home/ubuntu/.config
install -d -o ubuntu -g ubuntu /home/ubuntu/.config/mbx
# No [linker]: containers read this file as-is, and any mbx linker selection
# makes rustc link through clang, which the session image may lack. A project
# chooses its linker in its own .mbx.toml and installs clang in its recipe.
printf 'cache_dir = "/mnt/ebs/mbx"\n' > /home/ubuntu/.config/mbx/config.toml
chown ubuntu:ubuntu /home/ubuntu/.config/mbx/config.toml

# Configure storage before the first Podman command initializes its database.
# Rootless Podman uses fuse-overlayfs over the ZFS pool.
install -d -o ubuntu -g ubuntu /home/ubuntu/.local
install -d -m 0700 -o ubuntu -g ubuntu /home/ubuntu/.local/share
install -d -m 0700 -o ubuntu -g ubuntu /home/ubuntu/.local/share/containers
install -d -m 0700 -o ubuntu -g ubuntu /home/ubuntu/.local/share/containers/storage
install -d -m 0700 -o ubuntu -g ubuntu /home/ubuntu/.config/containers
cat > /home/ubuntu/.config/containers/storage.conf <<'STORAGE'
[storage]
driver = "overlay"
runroot = "/run/user/1000/containers"
graphroot = "/home/ubuntu/.local/share/containers/storage"

[storage.options.overlay]
mount_program = "/usr/bin/fuse-overlayfs"
mountopt = "nodev"
STORAGE
chown ubuntu:ubuntu /home/ubuntu/.config/containers/storage.conf
chmod 0600 /home/ubuntu/.config/containers/storage.conf
