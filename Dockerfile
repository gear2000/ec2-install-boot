# Stage 0, the memory OS with the controller ec2-install-boot, and stage 1, a small memory OS made
# from a boot image of the target system.
#
#   --target os      stage 0 as an OCI image. An operator adds an own agent on top of it.
#   --target disk    vmlinuz, initrd.img and disk.raw made from "os", pushed as the tag "disk"
#   --target boot    the same files and the CLI
#   --target stage1  stage 1 made from the boot image STAGE1_BASE: /stage1-vmlinuz,
#                    /stage1-initrd.img and /stage1.sha256. Its kernel is that of STAGE1_BASE.
#   --target unit    runs the Go unit tests, of the full build and of the stage 1 build

ARG STAGE1_BASE=docker.io/config0/ec2-boot-image-ubuntu

FROM golang:1.27 AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./

FROM source AS unit
RUN go vet . && go vet -tags stage1 . && go test -v . && go test -v -tags stage1 .

FROM source AS cli
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /ec2-install-boot .

# Only "self": no install code, no registry client, no operator commands.
FROM source AS cli-stage1
RUN CGO_ENABLED=0 go build -tags stage1 -trimpath -ldflags='-s -w' -o /ec2-install-boot .

FROM docker.io/config0/ec2-memory-os AS os
LABEL org.opencontainers.image.source=https://github.com/gear2000/ec2-install-boot
RUN apt-get update \
 && apt-get install -y --no-install-recommends nvme-cli \
 && rm -rf /var/lib/apt/lists/*
COPY --from=cli /ec2-install-boot /usr/local/bin/
COPY rootfs/ /
COPY stage0/rootfs/ /
RUN systemctl enable ec2-install-boot

FROM docker.io/config0/ec2-memory-os:pack AS packed
RUN --mount=type=bind,from=os,target=/os pack /os /out

FROM scratch AS disk
COPY --from=packed /out/ /

FROM disk AS boot
COPY --from=cli /ec2-install-boot /

FROM ${STAGE1_BASE} AS stage1-os
COPY --from=cli-stage1 /ec2-install-boot /usr/local/bin/
COPY rootfs/ /
COPY stage1/rootfs/ /
RUN --mount=type=bind,source=stage1/slim.sh,target=/slim.sh sh /slim.sh

# The pack image has cpio and zstd. The initramfs holds the whole root filesystem except /boot.
FROM docker.io/config0/ec2-memory-os:pack AS stage1-packed
RUN --mount=type=bind,from=stage1-os,target=/os mkdir /out \
 && cp /os/boot/vmlinuz-* /out/stage1-vmlinuz \
 && cd /os && find . -path './boot/*' -prune -o -print | cpio -o -H newc --quiet | zstd -19 -T0 > /out/stage1-initrd.img \
 && cd /out && sha256sum stage1-vmlinuz stage1-initrd.img > stage1.sha256 \
 && ls -l /out

FROM scratch AS stage1
COPY --from=stage1-packed /out/ /
