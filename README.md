# ec2-install-boot

An image on top of [ec2-memory-os](https://github.com/gear2000/ec2-memory-os) that installs an OCI image onto disk 1 of an EC2 instance and boots it, directed by S3. The same repository has the CLI that manages the S3 bucket.

It exists in the same three forms as ec2-memory-os:

- an OCI image, `config0/ec2-install-boot` on Docker Hub, public.
- `vmlinuz` and `initrd.img`.
- `disk.raw`, the image of disk 0.

## What happens at boot

Disk 0 has the label `BOOT_CTRL` and holds GRUB. While `/memory-os.true` exists on it, GRUB boots the memory OS. One service then runs `boot.sh`:

- `instances/<instance id>/install` exists in S3: wipe disk 1, unpack `IMAGE` onto it, copy its kernel and initrd to disk 0, delete `install` from S3, and boot the new OS.
  - `TRANSITION=kexec`: boot it with kexec. `/memory-os.true` stays, so the next reboot goes through the memory OS again.
  - `TRANSITION=reboot`: delete `/memory-os.true` and reboot. GRUB then boots disk 1 directly.
- `install` is missing and disk 1 has an OS: boot it with kexec.
- `install` is missing and disk 1 has no OS: stay in the memory OS.

If the metadata service, S3 or the registry cannot be reached (a network error, a time out, a download that breaks off, or an answer 5xx), the script says so on the serial console and runs again every 10 seconds. After 5 minutes it reboots the instance, and the memory OS tries again. Every other failure, such as a wrong definition, missing rights or an image without a kernel, stops the script at once: the instance stays in the memory OS and the serial console says why. In both cases `install` stays in S3, so the next boot of the memory OS tries again.

After `TRANSITION=reboot`, S3 is not read any more. To install again, create `/memory-os.true` on the `BOOT_CTRL` disk and reboot.

Disk 1 is the NVMe disk besides disk 0 that has the label `TARGET_ROOT`, not counting instance store. If two disks have it, the install fails. If no disk has it, disk 1 is a blank disk: one with no filesystem and no partition table. If there are more blank disks, it is the one with the first EBS device name (`sdb` before `sdc`). A disk that has anything on it and not the label `TARGET_ROOT` is never wiped. If no disk qualifies, the install fails and names the disks: wipe one (`wipefs -a`) or give it the label `TARGET_ROOT`.

A filesystem labelled `PERSISTENT`, on any disk, is mounted on `/data` in the installed OS: the install adds `LABEL=PERSISTENT /data <its type> defaults,nofail 0 2` to its `/etc/fstab`. The install never formats or changes it. The OS checks it at boot, so make it with features its fsck knows. For ext4 and Rocky 9: `mkfs.ext4 -L PERSISTENT -O ^orphan_file,^metadata_csum_seed`.

The memory OS takes the time from the Amazon Time Sync Service at `169.254.169.123`.

## The instance

Tags. "Allow tags in instance metadata" must be on:

```
ec2-install-boot-bucket    = my-bucket
ec2-install-boot-group-id  = web        (optional)
```

The instance role needs, on a bucket in the same region:

- `s3:GetObject` on `definitions/*` and `instances/*`
- `s3:DeleteObject` on `instances/*/install`
- `s3:ListBucket` on the bucket. Without it S3 answers "access denied" for a missing file, and the boot stops there.
- for an `IMAGE` in a private ECR repository: `ecr:GetAuthorizationToken` on `*`, and `ecr:BatchGetImage` and `ecr:GetDownloadUrlForLayer` on the repository.

It also needs 2 GB of RAM.

## The bucket

```
my-bucket/
├─ definitions/
│  ├─ default/definition.env
│  └─ web/
│     ├─ definition.env       IMAGE=docker.io/me/my-os:1
│     │                       TRANSITION=reboot
│     └─ rc.local             (optional)
└─ instances/
   └─ i-0abc123/
      ├─ definition.env       (optional) DEFINITION=web, or IMAGE, and TRANSITION
      ├─ rc.local             (optional)
      └─ install              (empty; its presence means "install")
```

`TRANSITION` is `kexec` or `reboot`. Missing means `kexec`.

The first of these that exists gives `IMAGE` and `TRANSITION`:

1. `IMAGE` in the file of the instance
2. the definition that `DEFINITION` in the file of the instance names. If that definition does not exist, the install fails.
3. `definitions/<group-id tag>/definition.env`. If the folder does not exist, the next one counts.
4. `definitions/default/definition.env`

A `TRANSITION` in the file of the instance, alone or beside `DEFINITION`, wins over the `TRANSITION` of the definition that gives `IMAGE`.

A mistake in these files is an error, never a reason to try the next file:

- A definition without `IMAGE` makes the install fail.
- In the file of an instance, a wrong `TRANSITION` or a line without `=` stops the boot service, even when no install is pending.

A key other than `IMAGE`, `TRANSITION` and `DEFINITION` is ignored, with a warning on the serial console (and on stderr for the CLI).

`rc.local`: the first one found in the folder of the instance, the folder of its `DEFINITION` or else of its group-id tag, and `definitions/default/`. It runs as root in place of `boot.sh`. It can use `ec2-install-boot self` and `ec2-install-boot export`.

`IMAGE` must be public, or in a private ECR repository (`<account>.dkr.ecr.<region>.amazonaws.com/...`), which the instance reads with a token it gets with its role. No other registry gets a login. The image must be for amd64, and bootable: `/boot` has `vmlinuz-<version>` and `initrd.img-<version>` or `initramfs-<version>.img`. A plain `ubuntu:26.04` has neither. The initrd must be able to mount root by label from an NVMe disk.

## The CLI

`ec2-install-boot` uses your normal AWS credentials and region. The bucket comes from `--bucket` or `EC2_INSTALL_BOOT_BUCKET`.

```
ec2-install-boot definition list
ec2-install-boot definition set web --image docker.io/me/my-os:1 --transition reboot
ec2-install-boot definition show web
ec2-install-boot definition delete web
ec2-install-boot definition set-rc-local web ./rc.local
ec2-install-boot definition delete-rc-local web

ec2-install-boot instance set i-0abc123 --definition web
ec2-install-boot instance set i-0abc123 --image docker.io/me/my-os:2
ec2-install-boot instance set i-0abc123 --transition reboot              # the IMAGE of the group or the default
ec2-install-boot instance show i-0abc123 --group-id web    # the resolved values, and if an install is pending
ec2-install-boot instance install i-0abc123
ec2-install-boot instance cancel i-0abc123
ec2-install-boot instance delete i-0abc123
ec2-install-boot instance set-rc-local i-0abc123 ./rc.local
ec2-install-boot instance delete-rc-local i-0abc123
```

`definition delete` and `instance delete` delete the whole folder. `show` cannot read the tags of the instance, so give it the group with `--group-id`.

## Build and test

```
task build   # writes out/vmlinuz, out/initrd.img, out/disk.raw and out/ec2-install-boot
task test    # runs the unit tests, then installs and boots in QEMU with fakes of the metadata service, S3 and a registry
             # It also installs the published Rocky 9, Rocky 10 and Ubuntu boot images from Docker Hub, and converts between them
```

The GitHub Action does both, and on `main` it pushes the OCI image as `latest` and `<commit>`, and `vmlinuz`, `initrd.img` and `disk.raw` alone as `disk` and `<commit>-disk`.

To copy a public image into a private ECR repository, with Docker and AWS credentials in the environment:

```
task copy-to-ecr SRC=docker.io/config0/ec2-boot-image-ubuntu:latest DST=<account>.dkr.ecr.<region>.amazonaws.com/<repository>:latest
```

## Make the AMI

No local build is needed. It needs Docker, `task`, AWS credentials and a default VPC:

```
git clone https://github.com/gear2000/ec2-install-boot && cd ec2-install-boot
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... AWS_DEFAULT_REGION=ap-northeast-1
task ami
```

`task ami` takes `disk.raw` from `docker.io/config0/ec2-install-boot:disk`, with Packer in Docker. `DISK` picks another: `DISK=docker.io/config0/ec2-install-boot:<commit>-disk` or the local build `DISK=out/disk.raw`. `NAME` (default `ec2-install-boot`) begins the AMI name and is the value of the tag `project`.

The AMI is private, in the account and region of the credentials. Packer starts a `t3.micro` Ubuntu instance with SSH open to the public IP of this machine only. It writes `disk.raw` onto a new 2 GB volume, registers the snapshot of that volume, and deletes the instance, its key pair and its security group. The AMI is x86_64, HVM, with ENA and boot mode `legacy-bios`. Its disks are deleted when the instance terminates:

- `/dev/xvda`: disk 0, 2 GB gp3, from `disk.raw`: GRUB, the memory OS with ec2-install-boot, and `/memory-os.true`.
- `/dev/sdb`: disk 1, 8 GB gp3, empty.

Old AMIs and their snapshots stay until you delete them. The GitHub Action does not make the AMI: it has no AWS credentials.

## Not proven

- Proven on one `t3.small` in ap-northeast-1 with an AMI from `task ami`, using the published Ubuntu, Rocky 10 and Rocky 9 images: the first boot, an install by kexec and by reboot, conversion between the three images, the way back through `/memory-os.true`, and an `rc.local`.
- Proven on 2026-12-25 on one more `t3.small` there, with three and then four disks: Ubuntu from a private ECR repository with the token of the instance role, `DEFINITION` in the file of the instance, `TRANSITION=reboot` alone there (through GRUB), `instance cancel`, an `rc.local` in `definitions/default` with a group-id that has no folder, the refusal when every disk without the label has data (those disks stayed byte-identical), the `PERSISTENT` disk on `/data` through four installs, and time sync in the memory OS, Ubuntu, Rocky 9 and Rocky 10.
- The retry and reboot is proven in QEMU only, for S3 answering 503 and a registry that refuses connections. That the metadata service, a server that hangs up and a download that breaks off count as "cannot be reached" is proven by unit tests only.
- Finding disk 1 by EBS device name among more than one blank disk. QEMU disks have no EBS name.

License: Apache License 2.0, see [LICENSE](LICENSE).
