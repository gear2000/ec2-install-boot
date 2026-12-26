# Own boot image pair on top of Rocky Linux 10. Copy this folder into an empty repository.
#
#   docker build --target base ...
#   docker build --target stage1 --build-arg STAGE1_BASE=... ec2-install-boot.git#<commit>
#   docker build --target stage2 ...

FROM docker.io/config0/ec2-boot-image-rocky:e2a90c3e8f43b03d07f4112b1ddeee77d21b09cd-10 AS base
# What changes the kernel goes here.

FROM base AS stage2
RUN dnf install -y --setopt=install_weak_deps=False jq \
 && dnf clean all
COPY own-image.service /etc/systemd/system/own-image.service
RUN systemctl enable own-image.service