# Stage 0, the memory OS with the controller ec2-install-boot, and stage 1, a small memory OS made
# from a boot image of the target system.
#
#   --target os         stage 0 as an OCI image. An operator adds an own agent on top of it.
#   --target disk       vmlinuz, initrd.img and disk.raw made from "os", pushed as the tag "disk"
#   --target boot       the same files and the CLI
#   --target cli-image  the CLI alone, for operators, pushed as the tag "cli"
#   --target stage1     stage 1 made from the boot image STAGE1_BASE: /stage1-vmlinuz,
#                       /stage1-initrd.img and /stage1.sha256. Its kernel is that of STAGE1_BASE.
#   --target unit       runs the Go unit tests, of the full build and of the stage 1 build

ARG STAGE1_BASE=docker.io/config0/ec2-boot-image-ubuntu

FROM golang:1.27 AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY ui/static/ ui/static/

# The README is here for the test that compares its usage block with --help.
FROM source AS unit-full
COPY README.md ./
COPY test/fakeaws/ test/fakeaws/
COPY test/fake/ test/fake/
RUN --mount=type=cache,target=/root/.cache/go-build ! gofmt -l . | grep . && go vet ./... && go test ./... && touch /ok

# The stage 1 build is on the path of every boot: it must not link what only stage 0 and the operator use.
FROM source AS unit-stage1
RUN --mount=type=cache,target=/root/.cache/go-build \
    go vet -tags stage1 . && go test -tags stage1 . \
 && go list -deps -tags stage1 . > /tmp/deps \
 && ! grep -E 'aws-sdk-go-v2/service/(ec2|ssm|ecr)$|go-containerregistry' /tmp/deps \
 && touch /ok

# The two run side by side.
FROM scratch AS unit
COPY --from=unit-full /ok /ok-full
COPY --from=unit-stage1 /ok /ok-stage1

# COMMIT is what "version" and the reports of stage 0 say.
FROM source AS cli
ARG COMMIT=unknown
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$COMMIT" -o /ec2-install-boot .

FROM source AS cli-others
ARG COMMIT=unknown
RUN --mount=type=cache,target=/root/.cache/go-build \
    for p in linux-arm64 darwin-arm64; do \
      CGO_ENABLED=0 GOOS=${p%-*} GOARCH=${p#*-} go build -trimpath -ldflags="-s -w -X main.version=$COMMIT" \
        -o /out/ec2-install-boot-$p . || exit 1; done

# The CA bundle is for the calls to AWS and to the registries.
FROM scratch AS cli-image
LABEL org.opencontainers.image.source=https://github.com/gear2000/ec2-install-boot
COPY --from=source /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=cli /ec2-install-boot /
COPY --from=cli-others /out/ /
ENTRYPOINT ["/ec2-install-boot"]

# Only "self show": no install code, no registry client, no operator commands.
FROM source AS cli-stage1
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -tags stage1 -trimpath -ldflags='-s -w' -o /ec2-install-boot .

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
