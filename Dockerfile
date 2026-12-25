# The memory OS plus one behaviour: at boot it installs an OCI image onto disk 1 when S3 asks for it,
# and boots the OS on disk 1.
#
#   --target os    the OCI image
#   --target disk  vmlinuz, initrd.img and disk.raw made from "os", pushed as the tag "disk"
#   --target boot  the same files and the CLI
#   --target unit  runs the Go unit tests

FROM golang:1.27 AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./

FROM source AS unit
RUN go vet . && go test -v .

FROM source AS cli
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /ec2-install-boot .

FROM docker.io/config0/ec2-memory-os AS os
LABEL org.opencontainers.image.source=https://github.com/gear2000/ec2-install-boot
RUN apt-get update \
 && apt-get install -y --no-install-recommends kexec-tools nvme-cli \
 && rm -rf /var/lib/apt/lists/*
COPY --from=cli /ec2-install-boot /usr/local/bin/
COPY rootfs/ /
RUN systemctl enable ec2-install-boot

FROM docker.io/config0/ec2-memory-os:pack AS packed
RUN --mount=type=bind,from=os,target=/os pack /os /out

FROM scratch AS disk
COPY --from=packed /out/ /

FROM disk AS boot
COPY --from=cli /ec2-install-boot /
