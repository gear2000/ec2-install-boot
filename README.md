# ec2-install-boot

Every boot of an EC2 instance lands in an OS that runs from RAM and reads S3 to learn what to do. That
memory OS is the remote boot loader of the machine. To recover a machine, put a file in S3 and reboot
it with the EC2 reboot call. You never need the serial console: the memory OS writes what it does into S3,
and it has the SSM agent.

## The three stages

```
Disk 0 (label BOOT_CTRL) holds GRUB, stage 0 and stage 1.
├─ Stage 0: the memory OS with ec2-install-boot, Ubuntu 26.04. Never replaced. It holds all the logic,
│           the SSM agent, sudo and the installer. It is the one image an operator customises, to add
│           an own agent: FROM docker.io/config0/ec2-install-boot.
├─ Stage 1: a small memory OS of the target system, such as Rocky Linux 10: a kernel and an initramfs
│           on disk 0. It never stays up and never installs.
└─ Stage 2: the full OS on disk 1 (label TARGET_ROOT). Same system and same kernel as stage 1, so
            stage 1 enters it by systemctl switch-root.
```

A memory OS runs only from RAM. It mounts disk 0 only to write the flag or the stage 1 files, and then
unmounts it.

GRUB on disk 0 reads `/grub/grub.cfg`, which nothing rewrites:

```
if [ -e /stage0.true ]; then
  linux /stage0-vmlinuz console=ttyS0 kho=off selinux=0 systemd.journald.forward_to_console=1
  initrd /stage0-initrd.img
else
  linux /stage1-vmlinuz console=ttyS0 kho=off selinux=0 systemd.journald.forward_to_console=1
  initrd /stage1-initrd.img
fi
boot
```

The AMI ships with `/stage0.true` and no stage 1, so a new instance boots stage 0.

## The bucket

The instance tags give the bucket and the group:

```
ec2-install-boot-bucket    = my-bucket
ec2-install-boot-group-id  = web        (optional)
```

```
my-bucket/
├─ definitions/<name>/definition.env      what a group of machines installs. default/ is the fallback
├─ scripts/<name>                         scripts for stage 0, which a definition.env names
└─ instances/<instance id>/
   ├─ definition.env   (optional) what is different for this machine
   ├─ hold             (empty file; only the operator deletes it)
   ├─ local            (empty file; only the operator deletes it)
   ├─ install          (empty file; stage 0 deletes it after a successful install)
   └─ report           (stage 0 writes it: what it does, and why)
```

| File | What the machine does |
|---|---|
| `hold` | Stays in stage 0 with the SSM agent and touches no disk. Wins over every other file. |
| `local` | Boots stage 2, even when `install` is there. `install` is left in S3. |
| `install` | Stage 0 writes stage 1 to disk 0 and stage 2 to disk 1, deletes `install`, and boots stage 1. |
| none of them | Boots stage 2. |

Precedence, always: `hold`, `local`, `install`.

`definition.env` is text. Nothing runs it:

```
STAGE1_IMAGE=docker.io/config0/ec2-boot-image-rocky:10-stage1    OCI image of the stage 1 kernel and initramfs
STAGE2_IMAGE=docker.io/config0/ec2-boot-image-rocky:10           OCI image of the full OS for disk 1
TRANSITION=switchroot                                            the default. kexec for a stage 2 whose
                                                                 kernel differs from that of stage 1
STAGE0_SCRIPT=wipe-cache.sh                                      optional: stage 0 runs scripts/wipe-cache.sh first
```

Each key is looked up on its own, in this order. The first file that has the key gives it:

1. `instances/<instance id>/definition.env`. It can also have `DEFINITION=<name>`.
2. `definitions/<DEFINITION>/definition.env`, or, without `DEFINITION`, `definitions/<group-id tag>/definition.env`.
   A `DEFINITION` whose folder does not exist is an error. A group-id without a folder is skipped.
3. `definitions/default/definition.env`

A mistake in any of these files is an error, never a reason to try the next file: a line without `=`, a
`TRANSITION` other than `switchroot` and `kexec`, `DEFINITION` in a definition. So a mistake in `default`
stops every machine that boots without `hold`. `ec2-install-boot check` finds it. An unknown key is ignored with
a warning. A missing `STAGE1_IMAGE` or `STAGE2_IMAGE` fails only an install.

### A script for stage 0

- `STAGE0_SCRIPT=<name>` in any `definition.env` names `scripts/<name>` in the bucket. It is looked up like
  every other key, so a script for one machine is a line in the file of that instance.
- It runs only in stage 0: as root, after `hold` is checked and before anything else, once in each boot of
  stage 0. Stage 1 and stage 2 never run it.
- When it ends with 0, stage 0 goes on: it installs, or boots stage 1.
- When it ends with anything else, or is not in the bucket, stage 0 writes nothing and stays. The report has
  the last lines it printed, so it must not print secrets.
- It can use `ec2-install-boot self`, `lookup` and `export`, and every tool of stage 0. It can also take over: a script
  that reboots the machine is the last thing that runs.

## What each stage does

```
Stage 0 boots (/stage0.true exists), says so in its report, and reads S3:
├─ hold          stay in memory with SSM, touch no disk, keep the flag.
├─ STAGE0_SCRIPT run it. If it fails: stay.
├─ install (and no local)
│                Look up STAGE1_IMAGE and STAGE2_IMAGE in their registries, and find disk 1. If an image or
│                the disk is missing: stay, write nothing.
│                Write the stage 1 kernel and initramfs to disk 0 beside the old ones, sync, check them
│                against stage1.sha256 as read back from the disk, and rename them; stage1-vmlinuz last.
│                Wipe disk 1 and unpack STAGE2_IMAGE onto it. Delete install. Remove /stage0.true. Reboot.
└─ else          disk 0 has no stage 1: stay in memory and say so. A new instance waits here.
                 the flag holds a reason from stage 1: say it, empty the flag, and stay.
                 else: remove /stage0.true and reboot into stage 1.

Stage 1 boots (/stage0.true missing) and reads S3:
├─ hold          hand over to stage 0: create /stage0.true and reboot.
├─ else local    boot stage 2. install is left in S3.
├─ else install  hand over to stage 0.
└─ else          boot stage 2: by switch root, or with TRANSITION=kexec by kexec.
```

What stage 1 cannot do itself hands over to stage 0:

- Disk 1 has no OS: no disk labelled `TARGET_ROOT`, no `/etc/ec2-install-boot.installed` on it (stage 0 writes that
  file last), or no `/sbin/init` and `/usr/lib/systemd/systemd`. Also a mistake in a `definition.env`, and a switch root
  that fails. Stage 1 writes the reason into `/stage0.true`. Stage 0 then says it in its report, empties the
  flag and stays: a reboot tries stage 1 again, and `install` installs again.
- The metadata service or S3 cannot be reached for 5 minutes. The flag is empty, and stage 0 boots stage 1
  again once S3 answers.

If the metadata service, S3 or the registry cannot be reached (a network error, a time out, a download that
breaks off, an answer 5xx, or 429: the pull limit is used up), the script says so and runs again every 10
seconds. After 5 minutes stage 0 reboots, into stage 0 again, and stage 1 hands over to stage 0. Every other
failure in stage 0, such as a wrong definition, missing rights or an image without an init, stops the script at
once: the instance stays in stage 0, the report says why, and `install` stays in S3.

A stage 1 image that does not boot cannot be recovered from S3: GRUB has no fallback. Rebuild the machine
from the AMI.

### The report

`instances/<instance id>/report` has one line `<time> <commit of stage 0> <word>` and then the last 10 lines that the
boot service printed. The word is `runs` (stage 0 has started, or tries again), `stays` (it waits for you) or
`left` (it reboots into stage 1). A report that cannot be written never stops a boot. Stage 1 and stage 2 write
none. `ec2-install-boot instance show` reads it.

### The switch root

Stage 1 mounts disk 1 read-only on `/mnt/target`. Stage 2 checks and remounts it read-write, as at any boot.

- The kernel and its command line stay those of stage 1, with `selinux=0`. Files unpacked from an OCI
  image carry no SELinux labels.
- When disk 1 has no `/lib/modules/$(uname -r)`, the modules of stage 1 are copied there. For a stage 2
  with the kernel of stage 1 this does nothing.
- systemd switches root only from an initrd, and then deletes the old root from RAM. It reads whether it
  is in an initrd from `/etc/initrd-release` when it starts. So stage 1 writes that file, makes PID 1 run
  itself again (`systemctl daemon-reexec`), and isolates `ec2-install-boot-switch-root.target`. That stops
  every service of stage 1. Then `switch-root.sh` stops udev, kills what a stopped service left, takes the
  network down (links down, addresses flushed, the state of systemd-networkd and NetworkManager in `/run`
  deleted), and runs `systemctl switch-root /mnt/target`. systemd-networkd or NetworkManager of stage 2 then
  get their own DHCP lease, and chrony or systemd-timesyncd of stage 2 take over the time.

### Disk 1

Disk 1 is the NVMe disk besides disk 0 that has the label `TARGET_ROOT`, not counting instance store. If two
disks have it, the install fails. If no disk has it, disk 1 is a blank disk: one with no filesystem and no
partition table. If there are more blank disks, it is the one with the first EBS device name (`sdb` before
`sdc`). A disk that has anything on it and not the label `TARGET_ROOT` is never wiped. If no disk qualifies,
the install fails and names the disks: wipe one (`wipefs -a`) or give it the label `TARGET_ROOT`. An image
larger than disk 1 fails and says that disk 1 is too small.

A filesystem labelled `PERSISTENT`, on any disk, is mounted on `/data` in stage 2: the install adds
`LABEL=PERSISTENT /data <its type> defaults,nofail 0 2` to its `/etc/fstab`. The install never formats or
changes it. Stage 2 checks it at boot, so make it with features its fsck knows. For ext4 and Rocky 9:
`mkfs.ext4 -L PERSISTENT -O ^orphan_file,^metadata_csum_seed`.

The images are streamed from the registry to the disk. Nothing passes through RAM or `/tmp`, so an image
larger than the RAM installs.

Stage 0 and stage 1 take the time from the Amazon Time Sync Service at `169.254.169.123`.

## Stage 1 images

The boot image repositories publish a stage 1 beside each of their tags, as `<tag>-stage1`, made from the
same build, so the pair has the same kernel:

| Stage 2 | Stage 1 |
|---|---|
| `docker.io/config0/ec2-boot-image-ubuntu:latest`, `:<commit>` | `:latest-stage1`, `:<commit>-stage1` |
| `docker.io/config0/ec2-boot-image-rocky:10`, `:<commit>-10` | `:10-stage1`, `:<commit>-10-stage1` |
| `docker.io/config0/ec2-boot-image-rocky:9`, `:<commit>-9` | `:9-stage1`, `:<commit>-9-stage1` |

Use a pair of commit tags in `definition.env`: `latest` moves.

A stage 1 image holds `/stage1-vmlinuz`, `/stage1-initrd.img` and `/stage1.sha256`. The recipe is the target
`stage1` of this repository's Dockerfile, with the boot image as `STAGE1_BASE`. It removes the SSM agent,
sudo and the package manager, and keeps only the kernel modules stage 1 needs (nvme, ext4, ena, virtio).
A stage 2 without modules of its own for that kernel gets a copy of only these.

`STAGE2_IMAGE` must have `/sbin/init` and `/usr/lib/systemd/systemd`. With `TRANSITION=kexec` it must also
have `/boot/vmlinuz-<version>` and `initrd.img-<version>` or `initramfs-<version>.img`, and the initrd must
be able to mount root by label from an NVMe disk. Stage 1 boots it with
`root=LABEL=TARGET_ROOT ro console=ttyS0 selinux=0`.

Both images must be public, or in a private ECR repository (`<account>.dkr.ecr.<region>.amazonaws.com/...`),
which the instance reads with a token it gets with its role. No other registry gets a login. They must be
for amd64.

## IAM permissions

The instance role, on a bucket in the region of the instance. Stage 0 and stage 1 use the same role:

- `s3:GetObject` on `definitions/*`, `scripts/*` and `instances/*`
- `s3:PutObject` on `instances/*/report`
- `s3:DeleteObject` on `instances/*/install`
- `s3:ListBucket` on the bucket. Without it S3 answers "access denied" for a missing file, and the boot stops there.
- for an image in a private ECR repository: `ecr:GetAuthorizationToken` on `*`, and `ecr:BatchGetImage` and
  `ecr:GetDownloadUrlForLayer` on the repository.
- `AmazonSSMManagedInstanceCore` for the SSM agent of stage 0 and stage 2.

"Allow tags in instance metadata" must be on. The instance needs 2 GB of RAM.

Whoever may write `scripts/*` and a `definition.env` is root on the machines.

The operator who runs the CLI:

- `s3:GetObject`, `s3:PutObject` and `s3:DeleteObject` on `definitions/*`, `scripts/*` and `instances/*`, and
  `s3:ListBucket` on the bucket
- `ec2:DescribeInstances`, to read the tags and the state of the instances
- `ec2:RebootInstances` on the instances, for `--reboot` and `instance reboot`
- `ssm:DescribeInstanceInformation`, optional: without it the columns `SSM` say `not read`
- for `check` and `instance install` with an image in a private ECR repository, the same `ecr` rights as the role. Without
  them the image is reported as not checked.

Turn on versioning of the bucket. It is the undo for every file that is changed or deleted.

## Recover a broken machine

Every reboot goes through stage 1 or stage 0, and both read S3 first. `ec2-install-boot instance show i-0abc123` says
where the machine is and what its next boot does.

- Stage 2 does not come up, or does not answer: `ec2-install-boot instance install i-0abc123 --reboot`.
  Stage 1 hands over to stage 0, which installs both stages again.
- To look at the machine without touching its disks: `ec2-install-boot instance hold i-0abc123 --reboot`, then
  SSM into stage 0. `ec2-install-boot instance clear-hold i-0abc123 --reboot` boots stage 2 again.
- `NOW=stage 0 stays`, and the report says that stage 1 could not boot stage 2: install again, as above. After a
  repair of the files in S3, `ec2-install-boot instance reboot i-0abc123` twice does it too: the first reboot only takes
  the reason away.
- `NOW=stage 0 runs`, with new lines at every look: a registry or S3 cannot be reached. It goes on by itself.
- Many machines stopped in stage 0 at once: `ec2-install-boot check`. It names the file with the mistake.
- The machine cycles between stage 1 and stage 0: `ec2-install-boot instance hold i-0abc123`. Stage 0 stays at its next pass.
- No SSM 10 minutes after a reboot: `ec2-install-boot instance hold i-0abc123 --reboot`. If no new report comes 10
  minutes after that either, stage 1 itself does not boot: rebuild the machine from the AMI.

## The CLI

`ec2-install-boot` writes the files above, and checks them first. It is one static program. Take it out of its image:

```
id=$(docker create --platform linux/amd64 docker.io/config0/ec2-install-boot:cli) && docker cp "$id":/ec2-install-boot . && docker rm "$id"
```

or, with [crane](https://github.com/google/go-containerregistry/tree/main/cmd/crane) in place of Docker:

```
crane export docker.io/config0/ec2-install-boot:cli - | tar -xf - ec2-install-boot
```

That file is for linux/amd64, the only one that the GitHub Action runs. The image also has
`/ec2-install-boot-linux-arm64` and `/ec2-install-boot-darwin-arm64`. The tag `cli` moves. Automation uses `<commit>-cli`,
with the commit of the AMI.

The image also runs by itself. It sees no files of yours, so an AWS profile and `script set` need the program above:

```
docker run --rm -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e AWS_SESSION_TOKEN -e AWS_REGION \
  -e EC2_INSTALL_BOOT_BUCKET docker.io/config0/ec2-install-boot:cli instance list
```

```
usage: ec2-install-boot COMMAND [--bucket BUCKET]

The bucket can also come from EC2_INSTALL_BOOT_BUCKET, the region and the credentials from the usual AWS
settings, such as AWS_REGION and AWS_PROFILE. COMMAND --help prints the lines of one command.
--reboot reboots each instance with EC2 after its file is written.
--yes goes on after a warning. Without it, a command that needs it prints the warning and stops.

  check [--json]
      Read the whole bucket, EC2 and the registries, and print each mistake and what to do.
      Exit 1 when there is an error.
  definition list [--json]
  definition show NAME [--json]
      Each key an instance with this definition gets, and the file it comes from.
  definition create NAME [--stage0-script NAME] [--stage1-image IMAGE] [--stage2-image IMAGE] [--transition switchroot|kexec]
  definition set NAME [--stage0-script NAME] [--stage1-image IMAGE] [--stage2-image IMAGE] [--transition switchroot|kexec]
      Change the keys given and keep the others. An empty value removes a key: --transition=
  definition delete NAME
      Refused while an instance uses it.
  script list [--json]
  script show NAME
      The script itself, on stdout.
  script set NAME FILE [--yes]
      Upload FILE as scripts/NAME, for STAGE0_SCRIPT. --yes replaces a script with other content.
  script delete NAME
      Refused while a definition or an instance names it.
  instance list [--definition NAME] [--ids] [--json]
      The instances of this bucket, where each one is, and what is wrong with it.
      --definition: only those that use NAME. --ids: only the IDs of those that run.
  instance show ID [--json]
      What is set, where each key comes from, where the instance is and what its next boot does.
  instance set ID... [--definition NAME] [--stage0-script NAME] [--stage1-image IMAGE] [--stage2-image IMAGE] [--transition switchroot|kexec]
      Change the keys given for these instances only. An empty value removes a key.
  instance install ID... [--reboot] [--yes]
      The next boot wipes disk 1 and installs stage 1 and stage 2.
  instance clear-install ID... [--reboot] [--yes]
  instance hold ID... [--reboot] [--yes]
      The next boot stays in stage 0, with SSM, and touches no disk.
  instance clear-hold ID... [--reboot] [--yes]
  instance local ID... [--reboot] [--yes]
      The next boots boot stage 2, also with install there.
  instance clear-local ID... [--reboot] [--yes]
  instance reboot ID... [--yes]
  instance forget ID...
      Delete the folder of an instance that is gone. It does not terminate anything.
  version
      The commit this program was built from.

On the instance, with the bucket from its tags:

  self show
      What S3 says about this instance, for the boot scripts.
  self get KEY
      Write an object of the bucket to stdout.
  self delete KEY
      Delete an object of the bucket.
  self report runs|stays|left
      Write instances/<id>/report, with the last lines of the boot service.
  lookup IMAGE...
      Fail when a registry does not have one of the images.
  export IMAGE
      Write the files of an OCI image to stdout, as tar.
```

The first machine, and then a group of them:

```
export EC2_INSTALL_BOOT_BUCKET=my-bucket AWS_REGION=eu-west-1
ec2-install-boot definition create web --stage1-image docker.io/config0/ec2-boot-image-rocky:<commit>-10-stage1 \
                                       --stage2-image docker.io/config0/ec2-boot-image-rocky:<commit>-10
ec2-install-boot instance install i-0abc123 --reboot
ec2-install-boot instance show i-0abc123
ec2-install-boot instance install $(ec2-install-boot instance list --definition web --ids) --reboot --yes
```

What the commands promise:

- Only `instance install` lets a machine wipe disk 1. `clear-hold`, `clear-local` and `reboot` stop when an `install` is
  still there, and say so.
- `hold`, `local` and `clear-install` write first and look afterwards: nothing keeps you from stopping a machine.
- Every other command that can wipe or reboot checks all instances, both images and the right to reboot before
  its first write. Then it goes from one instance to the next. If one fails, it names those that are left.
- `--yes` is needed to install or reboot more than one instance, to let an older `install` run, to reboot an instance
  that is on hold, and to replace a script.
- A `definition.env` that somebody else changed in the meantime is not overwritten.
- `--json` has the same names as the text. `null` means that it could not be read.
- The exit status is 0, or 1 for an error or a refusal.

`NOW` in `instance list` and `instance show` comes from the report of stage 0:

| `NOW` | What it means |
|---|---|
| `stage 0 runs` | It installs, or tries again. `instance show` has the last lines. |
| `stage 0 stays` | It waits for you. `instance show` says why. |
| `left stage 0` | It rebooted into stage 1. When the last SSM ping is more than a minute later than that, stage 2 is up. |
| `has not reached stage 0 yet` | `hold` or `install` is set, and stage 0 has not seen it: reboot the instance, or wait. |
| `unknown: no report` | The instance has never booted a stage 0 that writes reports, or has no right to write one. |

`SSM` is `Online`, `ConnectionLost` or `not registered`. The agent runs in stage 0 and in stage 2, so `Online` alone does not
say which of them runs.

Rules for a fleet:

- Try a new pair of images on one machine first, with `instance set` and `instance install --reboot`. Then change the definition.
- The same for `TRANSITION`. It needs no install: a change in a definition acts at the next reboot of every machine that uses it.
- Set both images in the same file, from the same build. `check` warns about a mixed pair.
- Stage 0 reads the files once, when it starts. An image that is set while it installs is not the one it installs: the report has
  the line `installed <image>`. Run `instance install --reboot` again if that is the old one.
- Install a fleet from a private ECR repository, with commit tags. Docker Hub limits the pulls of one IP address,
  and every install is two pulls.
- Put `hold` on both machines before you attach the disk 1 of one to the other. Its label says that it may be wiped.

## Build and test

```
task build   # writes out/vmlinuz, out/initrd.img, out/disk.raw (stage 0 and the flag) and out/ec2-install-boot
task test    # runs the unit tests, tries the image of the CLI, then boots disk.raw in QEMU through the
             # three stages, with a fake of the metadata service, S3, EC2 and SSM, and a registry
task unit    # the unit tests: every command of the CLI against that same fake
task qemu CASES="2 11"     # only some of the QEMU cases, by number (see test/boot.sh)
task stage1 BASE=docker.io/config0/ec2-boot-image-rocky:<commit>-10 TAG=my-stage1   # a stage 1 image
```

The QEMU test builds stage 1 of Ubuntu, Rocky 9 and Rocky 10 from boot images pinned by commit tag in the
Taskfile, and installs the same images as stage 2, pulled from Docker Hub by the instance itself. It drives the
machines with the CLI, and compares what `instance show` says about the next boot with what the machine does.
The fake gives the instance and the operator only the rights listed above.

The GitHub Action does both, and on `main` it pushes to Docker Hub:

| Tag | What |
|---|---|
| `latest`, `<commit>` | stage 0 as an OCI image |
| `disk`, `<commit>-disk` | `vmlinuz`, `initrd.img` and `disk.raw` alone |
| `cli`, `<commit>-cli` | the CLI |

To copy a public image into a private ECR repository, with Docker and AWS credentials in the environment:

```
task copy-to-ecr SRC=docker.io/config0/ec2-boot-image-ubuntu:latest DST=<account>.dkr.ecr.<region>.amazonaws.com/<repository>:latest
task big-to-ecr SRC=... DST=...   # the same with 3 GB of random data added, to test an image larger than the RAM
task cli -- instance show i-0abc123   # runs out/ec2-install-boot
```

## Make the AMI

No local build is needed. It needs Docker, `task`, AWS credentials and a default VPC:

```
git clone https://github.com/gear2000/ec2-install-boot && cd ec2-install-boot
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... AWS_DEFAULT_REGION=ap-northeast-1
task ami
```

`task ami` takes `disk.raw` from `docker.io/config0/ec2-install-boot:disk`, with Packer in Docker. `DISK` picks
another: `DISK=docker.io/config0/ec2-install-boot:<commit>-disk` or the local build `DISK=out/disk.raw`. `NAME`
(default `ec2-install-boot`) begins the AMI name and is the value of the tag `project`.

The AMI is private, in the account and region of the credentials. Packer starts a `t3.micro` Ubuntu instance
with SSH open to the public IP of this machine only. It writes `disk.raw` onto a new 2 GB volume, registers the
snapshot of that volume, and deletes the instance, its key pair and its security group. The AMI is x86_64,
HVM, with ENA and boot mode `legacy-bios`. Its disks are deleted when the instance terminates:

- `/dev/xvda`: disk 0, 2 GB gp3, from `disk.raw`: GRUB, stage 0 and `/stage0.true`. No stage 1.
- `/dev/sdb`: disk 1, 8 GB gp3, empty.

Old AMIs and their snapshots stay until you delete them. The GitHub Action does not make the AMI: it has no AWS
credentials.

## Proven and not proven

Proven on one `t3.small` in ap-northeast-1 on 2026-12-25, with an AMI from `task ami`, three disks (disk 0,
an empty disk 1, a `PERSISTENT` volume) and the published Rocky 9, Rocky 10 and Ubuntu pairs, every step
through the CLI of that day and `--reboot`:
- a new instance stays in stage 0 with SSM; Run Command is root, `sudo` is there;
- `install` writes both stages, deletes `install` and removes the flag; stage 1 switches root on ENA, and
  stage 2 runs on the kernel of stage 1 with `/` read-write, `/data` mounted, its own network, DNS, time
  from `169.254.169.123` and its SSM agent online;
- a reboot goes through stage 1 only; `hold` stops in stage 0 without touching a disk, also from a stage 2
  with no network and no SSM; `clear-hold` boots stage 2 again; `install` on a running machine converts
  Rocky 10 to Ubuntu to Rocky 9; `local` beside `install` boots disk 1 and leaves `install`;
- a 3.6 GB image from a private ECR repository installs on 2 GB of RAM, MemAvailable never lower than
  1.1 GB and nothing in `/tmp`.

Not proven:
- What came after that day ran in QEMU and against the fake of AWS only, never on EC2: the report, `STAGE0_SCRIPT`,
  the lookup of both images before an install, the shorter wait for the network in stage 0 and stage 1, the memory OS
  without the drivers it never uses, and the commands `check`, `script`, `instance list` and `instance reboot`. Before a fleet uses
  them, run `instance list`, `instance show`, `instance hold --reboot`, `instance clear-hold --reboot` and
  `instance install --reboot` once on EC2.
- Instance types other than `t3.small`, and regions other than ap-northeast-1.
- `TRANSITION=kexec` on EC2. It ran in QEMU only.
- A switch root that PID 1 accepts and then fails is not handed over. A switch root that `switch-root.sh` or
  PID 1 refuses is.
- Finding disk 1 by EBS device name among more than one blank disk. The EC2 run had one blank disk.
- An interactive Session Manager shell. Run Command only.
- The CLI on macOS and on arm64. It is built, and nobody has run it.

License: Apache License 2.0, see [LICENSE](LICENSE).
