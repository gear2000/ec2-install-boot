# Own boot image pair on top of Rocky Linux 10. Copy this folder into an empty repository.
# The workflow builds base, then stage 1 from base with the recipe of ec2-install-boot, then stage 2.

FROM docker.io/config0/ec2-boot-image-rocky:e2a90c3e8f43b03d07f4112b1ddeee77d21b09cd-10 AS base
# What changes the kernel goes here.

FROM base AS stage2
RUN dnf install -y --setopt=install_weak_deps=False jq \
 && dnf clean all
# Ubuntu instead:
# RUN apt-get update && apt-get install -y jq && rm -rf /var/lib/apt/lists/*
COPY own-image.service /etc/systemd/system/own-image.service
RUN systemctl enable own-image.service
