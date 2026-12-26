# Own boot images

ec2-install-boot installs two OCI images on every machine: a small memory OS (stage 1) and the full OS (stage 2). They must run the same kernel, so you always build, test and push them together in one CI run.

## What a pair is

```
Your repository (one CI run)
├─ base          boot image plus whatever changes the kernel (usually nothing)
├─ stage 1       memory OS: kernel + initramfs only (recipe from ec2-install-boot)
└─ stage 2       full OS on disk 1 (FROM base, plus your packages and units)
```

Stage 0 on the AMI writes the stage 1 files to disk 0 and unpacks stage 2 onto disk 1. Stage 1 switches root into stage 2 and keeps running the kernel of stage 1. Nothing fails when the kernels differ: stage 2 then runs on the kernel of stage 1, and stage 1 copies its own modules to disk 1 when stage 2 has none for that kernel. Stage 2 never gets its own kernel unless you set `TRANSITION=kexec`. Build both from the same `base` in one CI run, so that this never happens.

Stage 1 is built from `base`, not from the finished stage 2 image. The recipe packs the whole root filesystem into the initramfs. Software you add for stage 2 would therefore land in RAM and on the 2 GB boot disk, not only on disk 1.

## The usual way

1. Copy [examples/own-image](../examples/own-image/) into the root of a new empty repository.
2. Add the secret `DOCKERHUB_TOKEN` (an access token of your registry) to the repository, and set `IMAGE`, `DOCKER_USER` and `RECIPE_COMMIT` in the `env` block at the top of `.github/workflows/build.yml`. `IMAGE` is a full name, such as `docker.io/YOUR_NAME/my-boot-image`.
3. Edit the `Dockerfile`: change the `FROM` of `base` to the boot image you want, and put changes of the kernel there. Add your packages, files and units to `stage2`. The sample installs `jq` with `dnf` for Rocky. For Ubuntu, use the `apt-get` line that the sample has as a comment.
4. Push to `main`.

The `Dockerfile` has two targets:

```dockerfile
FROM docker.io/config0/ec2-boot-image-rocky:<commit>-10 AS base
# What changes the kernel goes here.

FROM base AS stage2
RUN dnf install -y --setopt=install_weak_deps=False jq \
 && dnf clean all
# Ubuntu instead:
# RUN apt-get update && apt-get install -y jq && rm -rf /var/lib/apt/lists/*
COPY own-image.service /etc/systemd/system/own-image.service
RUN systemctl enable own-image.service
```

CI builds `base`, builds stage 1 from it with the recipe of ec2-install-boot, builds stage 2, stops if the kernels differ, logs in, and pushes two tags for the commit of your repository: `<commit>-stage1` and `<commit>-stage2`. A commit tag never moves. Each push makes a new pair, and a definition names the pair a machine uses (next section).

## Use the pair on a machine

```bash
export EC2_INSTALL_BOOT_BUCKET=my-bucket AWS_REGION=eu-west-1
ec2-install-boot definition create web \
  --stage1-image docker.io/YOUR_NAME/my-boot-image:<commit>-stage1 \
  --stage2-image docker.io/YOUR_NAME/my-boot-image:<commit>-stage2
ec2-install-boot instance set i-0abc123 --definition web
ec2-install-boot check
ec2-install-boot instance install i-0abc123 --reboot
```

## Private images in ECR

Only Amazon ECR in the same AWS account as the instance is supported for private images. Start with an empty ECR repository and the repository of the sample.

1. Create the ECR repository.

   ```bash
   aws ecr create-repository --repository-name my-boot-image --region eu-west-1
   ```

2. Print the owner id and the repository id of your GitHub repository. GitHub puts both in the subject of its token.

   ```bash
   gh api repos/OWNER/REPO --jq '"\(.owner.id) \(.id)"'
   ```

3. In IAM, create an OIDC identity provider for `token.actions.githubusercontent.com` with the audience `sts.amazonaws.com`, if you do not have one. Create a role with [examples/ami/trust.json](../examples/ami/trust.json). Replace `ACCOUNT_ID`, `ORG`, `OWNER_ID`, `REPO` and `REPO_ID`.
4. Attach this push policy to the role. Replace `ACCOUNT_ID`.

   ```json
   {
     "Version": "2012-10-17",
     "Statement": [
       {
         "Effect": "Allow",
         "Action": "ecr:GetAuthorizationToken",
         "Resource": "*"
       },
       {
         "Effect": "Allow",
         "Action": [
           "ecr:BatchCheckLayerAvailability",
           "ecr:BatchGetImage",
           "ecr:InitiateLayerUpload",
           "ecr:UploadLayerPart",
           "ecr:CompleteLayerUpload",
           "ecr:PutImage"
         ],
         "Resource": "arn:aws:ecr:eu-west-1:ACCOUNT_ID:repository/my-boot-image"
       }
     ]
   }
   ```

5. Set the variable `AWS_ROLE_ARN` to the ARN of that role, in the repository of the image:

   ```bash
   gh variable set AWS_ROLE_ARN --body arn:aws:iam::ACCOUNT_ID:role/ROLE_NAME
   ```

6. In `.github/workflows/build.yml`, set `IMAGE` to `ACCOUNT_ID.dkr.ecr.eu-west-1.amazonaws.com/my-boot-image`. `DOCKER_USER` and `DOCKERHUB_TOKEN` are not needed. Add `id-token: write` to `permissions`, and a step before the login:

   ```yaml
   permissions:
     contents: read
     id-token: write
   ```

   ```yaml
         - uses: aws-actions/configure-aws-credentials@v4
           with:
             role-to-assume: ${{ vars.AWS_ROLE_ARN }}
             aws-region: eu-west-1
   ```

7. Replace the step "Log in" with the ECR login. The push step stays as it is.

   ```yaml
         - name: Log in
           run: aws ecr get-login-password --region eu-west-1 | docker login --username AWS --password-stdin "${IMAGE%%/*}"
   ```

8. Push to `main`. In the definition, use the ECR names of the pair. The instance role needs `ecr:GetAuthorizationToken` on `*`, and `ecr:BatchGetImage` and `ecr:GetDownloadUrlForLayer` on the repository. See [IAM permissions](../README.md#iam-permissions) in the main README.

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
