# A machine with systemd, to try the installer on. BASE: debian:13, ubuntu:24.04 or fedora:43.
ARG BASE=debian:13
FROM ${BASE}
RUN if command -v apt-get; then apt-get update && apt-get install -y --no-install-recommends systemd curl ca-certificates python3 procps && rm -rf /var/lib/apt/lists/*; \
    else dnf install -y systemd curl python3 procps-ng util-linux && dnf clean all; fi
# What a container has no use for, and what would reach for the host's devices.
RUN systemctl mask systemd-udevd.service systemd-udev-trigger.service systemd-modules-load.service getty.target console-getty.service systemd-logind.service systemd-binfmt.service proc-sys-fs-binfmt_misc.automount systemd-networkd.service systemd-resolved.service
# Docker mounts the container's own cgroups read-only. Nothing of the host is visible in them.
CMD ["/bin/sh", "-c", "mount -o remount,rw /sys/fs/cgroup && exec $(command -v /usr/lib/systemd/systemd /lib/systemd/systemd | head -1)"]
STOPSIGNAL SIGRTMIN+3
