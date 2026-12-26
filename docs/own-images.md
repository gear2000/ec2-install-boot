# Own boot images

ec2-install-boot installs two OCI images on every machine: a small memory OS (stage 1) and the full OS (stage 2). They must run the same kernel, so you always build, test and push them together in one CI run.

## What a pair is

```
Your repository (one CI run)
├─ base          boot image plus whatever changes the kernel (usually nothing)
├─ stage 1       memory OS: kernel + initramfs only (recipe from ec2-install-boot)
└─ stage 2       full OS on disk 1 (FROM base, plus your packages and units)
```

Stage 0 on the AMI writes the stage 1 files to disk 0 and unpacks stage 2 onto disk 1. Stage 1 switches root into stage 2 on the kernel of stage 1. If the kernels differ, switch root fails unless you set `TRANSITION=kexec`.

Stage 1 is built from `base`, not from the finished stage 2 image. The recipe packs the whole root filesystem into the initramfs. Software you add for stage 2 would therefore land in RAM and on the 2 GB boot disk, not only on disk 1.

## The usual way

1. Copy [examples/own-image](../examples/own-image/) into the root of a new empty repository.
2. Add `DOCKERHUB_TOKEN` (or your registry secret) to the repository secrets and set `IMAGE` and `DOCKER_USER` in the workflow `env` block.
3. Edit the `base` target in the `Dockerfile`: change the `FROM` line to the boot image you want, and add kernel changes only if you need them.
4. Edit the `stage2` target: add your packages, files and systemd units.
5. Push to `main`. CI builds `base`, builds stage 1 from it with the ec2-install-boot recipe, builds stage 2, checks that the kernel matches, and pushes `<commit>-stage1` and `<commit>-stage2`.

The moving tags are `<commit>-stage1` and `<commit>-stage2` for each push. Pin those commit tags in `definition.env`, not `latest`.

## Use the pair on a machine

```bash
export EC2_INSTALL_BOOT_BUCKET=my-bucket AWS_REGION=eu-west-1
ec2-install-boot definition create web \
  --stage1-image docker.io/you/my-own-boot-image:<commit>-stage1 \
  --stage2-image docker.io/you/my-own-boot-image:<commit>-stage2
ec2-install-boot check
ec2-install-boot instance install i-0abc123 --reboot
```

## Private images in ECR

Only Amazon ECR in the same AWS account as the instance is supported for private images. The instance role needs `ecr:GetAuthorizationToken`, `ecr:BatchGetImage` and `ecr:GetDownloadUrlForLayer` on the repository. See [IAM permissions](../README.md#iam-permissions) in the main README.

In the sample workflow, change the `env` block and the push steps:

```yaml
env:
  REGISTRY: 123456789012.dkr.ecr.eu-west-1.amazonaws.com
  IMAGE: my-repository
```

```yaml
      - name: Log in to ECR
        run: |
          aws ecr get-login-password --region eu-west-1 | docker login --username AWS --password-stdin ${{ env.REGISTRY }}

      - name: Push the pair
        run: |
          docker tag my-own-boot-image-stage1 ${{ env.REGISTRY }}:${{ github.sha }}-stage1
          docker tag my-own-boot-image-stage2 ${{ env.REGISTRY }}:${{ github.sha }}-stage2
          docker push ${{ env.REGISTRY }}:${{ github.sha }}-stage1
          docker push ${{ env.REGISTRY }}:${{ github.sha }}-stage2
```

The instance role still needs the ECR rights on that repository.

## Another system than Ubuntu 26.04, Rocky 9 or Rocky 10

Your `base` image must be amd64 and must provide what the stage 1 recipe in ec2-install-boot expects:

- Exactly one kernel version under `/boot` as `vmlinuz-*` and matching modules under `/lib/modules/<version>` (the recipe reads `ls /lib/modules` and `vmlinuz-*`).
- `CONFIG_RD_ZSTD=y` for that kernel (initramfs is compressed with zstd).
- systemd as PID 1 (`/usr/lib/systemd/systemd`, `/sbin/init` linked to it).
- DHCP on ethernet: Ubuntu uses systemd-networkd; Rocky uses NetworkManager (as the published images do).
- The AWS SSM agent and `sudo` packages installed so the recipe can remove them in stage 1 (Rocky: `amazon-ssm-agent` RPM and `sudo`; Ubuntu: `amazon-ssm-agent` deb and `sudo`).
- `dnf` or `apt` so `stage1/slim.sh` can install `kexec-tools` and `iproute` / `iproute2` before it removes the package manager (Rocky removes `dnf`; Ubuntu keeps `apt` but clears its caches).
- `stage2-scripts.service` and `/usr/local/sbin/stage2-scripts` enabled if you use `STAGE2_SCRIPTS` (the recipe deletes them from stage 1).
- CA certificates for TLS to S3 (Ubuntu: `/etc/ssl/certs/ca-certificates.crt`; Rocky: `/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem`).

Stage 2 must still have `/sbin/init`, `/usr/lib/systemd/systemd`, and the contract for `/etc/ec2-install-boot/stage2.d/` described in the main README.

Only Ubuntu 26.04, Rocky 9 and Rocky 10 are tested end to end.