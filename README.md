# ec2-install-boot

# EVERYTHING IS CONTROLLED BY FILES IN S3.

The machines only read files in a bucket. The CLI, the UI, the images and the sample workflows here are starters:
they write those files or build those images. Use them, change them, or write your own tool: see [Use your own tool](#use-your-own-tool).
Test them in your own AWS account before you rely on them.

<img src="docs/images/s3-control.svg" alt="Change one S3 bucket with the AWS CLI, ec2-install-boot CLI, API or your own tool. The UI calls the API. At boot each EC2 instance reads its files. Hold keeps the memory OS running with SSM. Local boots the installed OS. Install wipes disk 1 and installs. With no marker the installed OS boots. The instance writes a report to S3. If SSM is unreachable, reboot through EC2." width="1000">

# A STUCK MACHINE NEEDS A REBOOT.

A file in S3 does nothing until the machine boots. When a machine hangs and SSM does not answer, put the file you want
(`hold` to look at it in the memory OS, `install` to start over) and reboot it with EC2:
`aws ec2 reboot-instances --instance-ids ID`. This is an EC2 call and needs nothing from the machine: EC2 forces the reboot after a
few minutes when the OS does not answer. Our CLI (`--reboot`, `instance reboot`) and the UI make the same call. Our tool cannot help
when EC2 itself cannot reboot the machine: then stop and start it.

Every boot of an EC2 instance lands in an OS that runs from RAM and reads S3 to learn what to do. That
memory OS is the remote boot loader of the machine. To recover a machine, put a file in S3 and reboot
it with the EC2 reboot call. You never need the serial console: the memory OS writes what it does into S3,
and it has the SSM agent. The bucket is the contract, and any tool can write it: see [Use your own tool](#use-your-own-tool).

![The machines page of the UI, with made-up machines](docs/images/machines.png)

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
├─ scripts/<name>                         scripts for stage 0 and stage 2, which a definition.env names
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
# OCI image of the stage 1 kernel and initramfs
STAGE1_IMAGE=docker.io/config0/ec2-boot-image-rocky:10-stage1
# OCI image of the full OS for disk 1
STAGE2_IMAGE=docker.io/config0/ec2-boot-image-rocky:10-stage2
# the default. kexec for a stage 2 whose kernel differs from that of stage 1
TRANSITION=switchroot
# optional: scripts/<name> objects, separated by commas, with no spaces. See "Scripts"
STAGE0_SCRIPTS=10-prepare-data-disk.sh,50-install.sh
STAGE2_SCRIPTS=10-hostname.sh,20-join-cluster.sh
```

Each key is looked up on its own, in this order. The first file that has the key gives it. That holds for a list of
scripts too: the list of an instance replaces the list of the definition, they are not merged.

1. `instances/<instance id>/definition.env`. It can also have `DEFINITION=<name>`.
2. `definitions/<DEFINITION>/definition.env`, or, without `DEFINITION`, `definitions/<group-id tag>/definition.env`.
   A `DEFINITION` whose folder does not exist is an error. A group-id without a folder is skipped.
3. `definitions/default/definition.env`

A mistake in any of these files is an error, never a reason to try the next file: a line without `=`, a
`TRANSITION` other than `switchroot` and `kexec`, `DEFINITION` in a definition. So a mistake in `default`
stops every machine that boots without `hold`. `ec2-install-boot check` finds it. An unknown key is ignored with
a warning. A missing `STAGE1_IMAGE` or `STAGE2_IMAGE`, or a missing script of `STAGE2_SCRIPTS`, fails only an install.
A list of scripts with a mistake in it, or a missing script of `STAGE0_SCRIPTS`, keeps a machine in stage 0 when it gets
there. Stage 1 ignores both lists, so stage 2 still boots.

### Scripts

`STAGE0_SCRIPTS` run in stage 0, in place of what it does by itself. `STAGE2_SCRIPTS` go onto disk 1 during an install,
and the stage 2 image runs them at every boot. Stage 1 gets nothing.

- A name has letters, digits, dots, dashes and underscores, and begins with a letter or a digit. A space, an empty
  item or another character is an error in the CLI and in `check`. On the machine, stage 0 says so, reports it and stays,
  before any write.
- The key only selects. The scripts run sorted by name, in byte order as `run-parts` does, NOT in the order of the
  key. The number at the start of a name is how you order them. Use the same number of digits: `10-` comes before `9-`.
- Every machine's role can read every script. Never put a password or a token in one.

#### STAGE0_SCRIPTS

Stage 0 checks `hold` first, and `hold` still means stay. Then it downloads all the scripts. If one is missing, it says so
and stays, and nothing is written. Then it runs them as root, one after the other. The first one that does not end with 0
stops it: stage 0 stays, and the report names the script.

They run in place of the built-in flow: the install, and the reboot into stage 1. That flow is one command, which a
script can call:

```
/usr/local/lib/ec2-install-boot/boot.sh --built-in
```

An example with `STAGE0_SCRIPTS=10-prepare-data-disk.sh,50-install.sh,90-report.sh`:

```
#!/bin/sh
# 10-prepare-data-disk.sh: a filesystem for /data on the EBS volume attached as /dev/sdf, only when that volume is blank
set -eu
for disk in /dev/nvme*n1; do
  nvme id-ctrl --raw-binary "$disk" > /run/id
  [ "$(dd if=/run/id bs=1 skip=3072 count=32 status=none | tr -d ' \0' | sed 's|^/dev/||')" = sdf ] || continue
  found=$(wipefs -n "$disk")  # on a line of its own: if wipefs fails, the script stops here
  [ -n "$found" ] || mkfs.ext4 -q -L PERSISTENT -O ^orphan_file,^metadata_csum_seed "$disk"
done
```

```
#!/bin/sh
# 50-install.sh
exec /usr/local/lib/ec2-install-boot/boot.sh --built-in
```

```
#!/bin/sh
# 90-report.sh: what it prints is in the report of stage 0
lsblk -o NAME,SIZE,LABEL
```

- A list without a script that calls the built-in flow never installs and never leaves stage 0. That is right for a machine
  type that is only inspected. The report then says that the scripts are done.
- The built-in flow does what stage 0 does without scripts. It also tries again for 5 minutes when S3 or a registry cannot be
  reached. When it ends with 0, the next script runs, and the reboot into stage 1 comes after the last one.
- The scripts run at every boot of stage 0, so each one must be safe to run again. When `90-report.sh` fails after an
  install, stage 0 stays, and a reboot runs all three again.
- A script can use `ec2-install-boot self`, `lookup` and `export`, and every tool of stage 0. A script that reboots the
  machine is the last one that runs.
- The report has the last lines that the scripts print. They must not print secrets.

#### STAGE2_SCRIPTS

During an install, stage 0 looks up the scripts together with the two images, before the wipe. It copies them with mode
0755 into `/etc/ec2-install-boot/stage2.d/` on disk 1, and nothing else stays in that directory, also nothing that the image
had there. Stage 0 places files only: it adds no unit and enables nothing in the installed system. Running them is the
work of the stage 2 image. This is the contract of every stage 2 image:

> At every boot, after the network is online, the image runs every executable file in that directory as root, in
> sorted order, stops at the first failure, output in the journal. An empty or missing directory is not an error.

- [ec2-boot-image-ubuntu](https://github.com/gear2000/ec2-boot-image-ubuntu) and
  [ec2-boot-image-rocky](https://github.com/gear2000/ec2-boot-image-rocky) do it with `stage2-scripts.service`. An image
  built `FROM` them has it too. An image from elsewhere must carry the same, or `STAGE2_SCRIPTS` does nothing on it.
- That unit also waits for the mount of `/data` (`After=data.mount`), and another image should do the same. The mount is
  `nofail`, so the boot does not wait for it. A script that comes first writes to disk 1, and the next install wipes that.
  When the disk of `/data` is missing, the scripts and `multi-user.target` come 90 seconds later. SSM does not wait.
- A script or a list that you change reaches a machine at its next install, not at its next boot.

## Use your own tool

The machines obey only the files in the bucket and their tags. The CLI and the UI are a convenience: they write these same
files, after checking them. A company can write its own API, pipeline or tool in place of them, or import nothing and use the AWS CLI.
"The bucket" above is the contract.

`B` is the bucket and `ID` the instance ID. A file acts only at the next boot of the machine.

| You want | The change in S3 | Reboot |
|---|---|---|
| Install: wipe disk 1 and install both stages | `aws s3api put-object --bucket B --key instances/ID/install` | Yes. The wipe comes at the next boot. |
| Cancel the install | `aws s3api delete-object --bucket B --key instances/ID/install` | No |
| Hold: stay in stage 0 with SSM, touch no disk | `aws s3api put-object --bucket B --key instances/ID/hold` | Yes, to get there |
| Clear hold | `aws s3api delete-object --bucket B --key instances/ID/hold` | Yes, to boot on. With `install` still there, it wipes. |
| Local: boot stage 2, even with `install` there | `aws s3api put-object --bucket B --key instances/ID/local` | Yes |
| Clear local | `aws s3api delete-object --bucket B --key instances/ID/local` | Yes. With `install` still there, it wipes. |
| Change a definition | `aws s3api get-object --bucket B --key definitions/NAME/definition.env def.env`, edit it, then `aws s3api put-object --bucket B --key definitions/NAME/definition.env --body def.env --if-match ETAG` | By key: the images and `STAGE2_SCRIPTS` act at the next install, `TRANSITION` at the next reboot, `STAGE0_SCRIPTS` at the next boot of stage 0 |
| Own values of one machine, or its `DEFINITION=NAME` | the same, with the key `instances/ID/definition.env`. These keys win over the definition. | As for the key |
| Add or replace a script | `aws s3api put-object --bucket B --key scripts/NAME --body FILE` | A stage 0 script acts at the next boot of stage 0, a stage 2 script at the next install |
| Read the report | `aws s3api get-object --bucket B --key instances/ID/report report.txt` | No |
| See which files a machine has | `aws s3api list-objects-v2 --bucket B --prefix instances/ID/` | No |

`put-object` writes the whole file. The CLI changes the keys you give and keeps the others, so an own tool reads the
file first, changes the lines, and writes it back. `hold` wins over `local`, and `local` over `install`, as "The bucket" says.

Two things are not in S3:

- The reboot: `aws ec2 reboot-instances --instance-ids ID`. A file acts only at the next boot.
- Whether a machine runs, and whether its SSM agent answers: EC2 and SSM say that.

The machine does not ask anybody, so an own tool does these itself:

- Confirm a wipe. The machine installs as soon as `install` is there.
- Check that the images and the scripts exist. A missing one keeps the machine in stage 0 and writes nothing, but only after
  the boot. `ec2-install-boot check --json` reads the whole bucket, EC2 and the registries, and exits 1 on an error. It can run in a pipeline.
- Use `If-Match` when two people can edit the same definition. S3 then refuses the second write.

S3 rights are the access control. `s3:PutObject` on `instances/*/install` is the right to wipe, and the same right on `hold`
lets a person stop a machine. Whoever may write `scripts/*` or a `definition.env` is root on the machines, as "IAM permissions" says.
A bucket policy or an IAM policy can limit a team to its own keys, such as `instances/i-0abc123/*` and `definitions/web/*`.
S3 IAM looks at the key and the action only. It does not know EC2 tags or groups, so a team gets its machines as a list of IDs
in the policy.

## What each stage does

```
Stage 0 boots (/stage0.true exists), says so in its report, and reads S3:
├─ hold          stay in memory with SSM, touch no disk, keep the flag.
├─ scripts       STAGE0_SCRIPTS names some: run them in place of everything below, which is the built-in
│                flow. One of them can call it. If one fails, or none of them leaves stage 0: stay.
├─ install (and no local)
│                Look up STAGE1_IMAGE and STAGE2_IMAGE in their registries and STAGE2_SCRIPTS in the bucket,
│                and find disk 1. If one of them is missing: stay, write nothing.
│                Write the stage 1 kernel and initramfs to disk 0 beside the old ones, sync, check them
│                against stage1.sha256 as read back from the disk, and rename them; stage1-vmlinuz last.
│                When the first bytes of STAGE2_IMAGE arrive, wipe disk 1 and unpack the image onto it, with
│                the scripts. Delete install. Remove /stage0.true. Reboot.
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
failure in stage 0, such as a wrong definition, missing rights, an image without an init or one of your scripts that
fails, stops it at once: the instance stays in stage 0, the report says why, and `install` stays in S3.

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
larger than the RAM installs. Disk 1 is wiped only when the first bytes of its image arrive: a registry that has the
image and sends no data leaves the old system on it.

Stage 0 and stage 1 take the time from the Amazon Time Sync Service at `169.254.169.123`.

## Stage 1 and stage 2 images

The boot image repositories publish a stage 1 and a stage 2 tag for every build, as `<tag>-stage1` and
`<tag>-stage2`, from the same CI run, so the pair has the same kernel. The short tag without a suffix is
the same image as `<tag>-stage2`. See [Own images](docs/own-images.md) to build your own pair.

| Stage 1 | Stage 2 |
|---|---|
| `docker.io/config0/ec2-boot-image-ubuntu:latest-stage1`, `:<commit>-stage1`, `:26.04-stage1` | `:latest-stage2`, `:<commit>-stage2`, `:26.04-stage2` |
| `docker.io/config0/ec2-boot-image-rocky:10-stage1`, `:<commit>-10-stage1` | `:10-stage2`, `:<commit>-10-stage2` |
| `docker.io/config0/ec2-boot-image-rocky:9-stage1`, `:<commit>-9-stage1` | `:9-stage2`, `:<commit>-9-stage2` |

Use a pair of commit tags in `definition.env`: moving tags such as `latest` and `10` change.

A stage 1 image holds `/stage1-vmlinuz`, `/stage1-initrd.img` and `/stage1.sha256`. The recipe is the target
`stage1` of this repository's Dockerfile, with the boot image as `STAGE1_BASE`. It removes the SSM agent,
sudo, the package manager (Rocky only: Ubuntu keeps apt and dpkg) and the unit that runs scripts, and keeps only the kernel modules stage 1 needs (nvme,
ext4, ena, virtio). A stage 2 without modules of its own for that kernel gets a copy of only these.

`STAGE2_IMAGE` must run the scripts in `/etc/ec2-install-boot/stage2.d/`, as "Scripts" says. It must have `/sbin/init` and
`/usr/lib/systemd/systemd`. With `TRANSITION=kexec` it must also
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

Whoever may write `scripts/*` and a `definition.env` is root on the machines. Every machine can read all of `scripts/*`, so
no script may hold a password or a token.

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
- `NOW=stage 0 stays`, and the report says that the scripts are done: none of `STAGE0_SCRIPTS` called the built-in flow, or
  that flow found no stage 1 on disk 0. Add a script that calls it, or set `install` with `ec2-install-boot instance install i-0abc123 --reboot`.
- `NOW=stage 0 runs`, with new lines at every look: a registry or S3 cannot be reached. It goes on by itself.
- Many machines stopped in stage 0 at once: `ec2-install-boot check`. It names the file with the mistake.
- The machine cycles between stage 1 and stage 0: `ec2-install-boot instance hold i-0abc123`. Stage 0 stays at its next pass.
- No SSM 10 minutes after a reboot: `ec2-install-boot instance hold i-0abc123 --reboot`. If no new report comes 10
  minutes after that either, stage 1 itself does not boot: rebuild the machine from the AMI.

## The UI

> [!WARNING]
> The UI and its API are experimental. We provide them as a starter. They are tested in a browser against a fake AWS, not on
> real machines, and are not fully vetted. Try them in a test account first. An install wipes disk 1.

`ec2-install-boot ui --bucket BUCKET` serves a web page and a JSON API for what the commands do. It listens on
`127.0.0.1:8484` and nowhere else, and uses your AWS credentials for the bucket. There is no login.

The program listens on the loopback address of the container it runs in, and a port that `docker run` publishes does not
reach that address. The browser on your computer cannot reach it there. Take the program out of the `cli` image, as
shown under The CLI, and run it on your computer.

The pictures show made-up machines of `task ui-demo`.

![Machines](docs/images/machines.png)

The operator sees every machine with its state, its definition and its pending file. A machine that needs attention is first.

![One machine](docs/images/machine.png)

On a machine the operator reads what it did and what its next boot does, and holds, boots local, reboots or installs it.

![The install question](docs/images/install-confirm.png)

An install asks first, names the machine and says that disk 1 is wiped. Cancel changes nothing.

![A definition](docs/images/definition.png)

The operator edits the images, the transition and the scripts of a definition. A save that somebody else changed in the meantime is refused.

![Scripts](docs/images/scripts.png)

The operator uploads, reads and deletes scripts, and sees which definition uses each one.

The user stories that `task ui-test` runs are in [docs/user-stories.md](docs/user-stories.md).

## The UI for a team

Not tested yet.

One small private EC2 server runs the UI, and each person reaches it through an SSM tunnel. The UI keeps its loopback address,
as today. The server needs no open port and no public address, when it can reach SSM, S3 and EC2. The checks of `check` and of
`instance install` also ask the image registry. Without a route to it they say `not checked` for the images.

1. Make an Amazon Linux 2023 instance on x86_64, with no public IP address and no inbound rule.
2. Give it a role with the operator rights from "IAM permissions", and `AmazonSSMManagedInstanceCore`. The role is what the UI uses.
3. Take the program out of the `cli` image, as under The CLI. On the server:

   ```
   sudo dnf install -y docker && sudo systemctl enable --now docker
   id=$(sudo docker create --platform linux/amd64 docker.io/config0/ec2-install-boot:cli) \
     && sudo docker cp "$id":/ec2-install-boot /usr/local/bin/ec2-install-boot && sudo docker rm "$id"
   ```

4. Write `/etc/systemd/system/ec2-install-boot-ui.service`:

   ```
   [Unit]
   Description=ec2-install-boot UI
   After=network-online.target
   Wants=network-online.target

   [Service]
   Environment=AWS_REGION=eu-west-1
   Environment=EC2_INSTALL_BOOT_BUCKET=my-bucket
   ExecStart=/usr/local/bin/ec2-install-boot ui --listen 127.0.0.1:8484
   DynamicUser=yes
   Restart=on-failure

   [Install]
   WantedBy=multi-user.target
   ```

   Then `sudo systemctl daemon-reload && sudo systemctl enable --now ec2-install-boot-ui`.

5. On your laptop, with the [Session Manager plugin](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html):

   ```
   aws ssm start-session --target ID --document-name AWS-StartPortForwardingSession \
     --parameters portNumber=8484,localPortNumber=8484
   ```

   Open `http://localhost:8484`.

The policy of a person. It allows the one instance and the one document, and ending the own session. The condition makes SSM
check the document too, so that no shell can be started with this policy:

```
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": "ssm:StartSession",
      "Resource": [
        "arn:aws:ec2:REGION:ACCOUNT:instance/ID",
        "arn:aws:ssm:REGION::document/AWS-StartPortForwardingSession"
      ],
      "Condition": { "BoolIfExists": { "ssm:SessionDocumentAccessCheck": "true" } }
    },
    {
      "Effect": "Allow",
      "Action": ["ssm:TerminateSession", "ssmmessages:OpenDataChannel"],
      "Resource": "arn:aws:ssm:*:*:session/*",
      "Condition": { "StringEquals": { "ssm:resourceTag/aws:ssmmessages:session-id": "${aws:userid}" } }
    }
  ]
}
```

- AWS permissions decide who gets in.
- Everyone who gets in has the rights of the server: to install, to wipe disk 1, to reboot, and to write scripts that run as root on the machines.
- It has to be a server. A Lambda function cannot be the target of the tunnel.

### With your own login

Not tested, and the company builds it. Put a proxy or API Gateway in front of the UI, with a custom Lambda authorizer that asks the
company's OAuth 2 server. Each action has its own path, so the authorizer can allow by method and path:

| Method and path | What it does |
|---|---|
| `GET /api/...` | Reads: the bucket, the check, machines, definitions, scripts |
| `POST /api/instances/hold`, `/local`, `/clear-install` | Set `hold` or `local`, or clear `install`. The body can ask for a reboot. |
| `POST /api/instances/clear-hold`, `/clear-local`, `/reboot` | Clear `hold` or `local`, or reboot. This can let an `install` run. |
| `POST /api/instances/install` | Install. This wipes disk 1. |
| `POST /api/instances/forget` | Delete the folder of a machine that is gone |
| `PUT /api/instances` | Own values of machines |
| `POST /api/definitions/NAME`, `PUT`, `DELETE` | Create, change and delete a definition |
| `PUT /api/scripts/NAME`, `DELETE` | Upload, replace and delete a script |

Its limits:

- The machine IDs, `reboot` and `yes` are in the JSON body, which an authorizer does not see. It cannot allow some machines only, and it cannot refuse `yes`.
- The UI has no login and no session. The company provides the login page and the session.
- The UI answers only on its loopback address, and only to the Host `localhost` or `127.0.0.1`. A proxy on the same server must stand
  before it and send that Host. It must also remove the `Origin` header or set it to the same value, because the UI refuses a
  change that comes from another origin.

A company that wants rules per machine writes its own API on S3, as "Use your own tool" says.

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
LIST names scripts, with commas and no spaces: 10-disk.sh,50-install.sh. They run sorted by name.

  check [--json]
      Read the whole bucket, EC2 and the registries, and print each mistake and what to do.
      Exit 1 when there is an error.
  definition list [--json]
  definition show NAME [--json]
      Each key an instance with this definition gets, and the file it comes from.
  definition create NAME [--stage0-scripts LIST] [--stage2-scripts LIST] [--stage1-image IMAGE] [--stage2-image IMAGE] [--transition switchroot|kexec]
  definition set NAME [--stage0-scripts LIST] [--stage2-scripts LIST] [--stage1-image IMAGE] [--stage2-image IMAGE] [--transition switchroot|kexec]
      Change the keys given and keep the others. An empty value removes a key: --transition=
  definition delete NAME
      Refused while an instance uses it.
  script list [--json]
  script show NAME
      The script itself, on stdout.
  script set NAME FILE [--yes]
      Upload FILE as scripts/NAME, for STAGE0_SCRIPTS and STAGE2_SCRIPTS. --yes replaces a script with other content.
      Stage 0 runs it from its next boot on. Stage 2 gets it at the next install of a machine.
  script delete NAME
      Refused while a definition or an instance names it.
  instance list [--definition NAME] [--ids] [--json]
      The instances of this bucket, where each one is, and what is wrong with it.
      --definition: only those that use NAME. --ids: only the IDs of those that run.
  instance show ID [--json]
      What is set, where each key comes from, where the instance is and what its next boot does.
  instance set ID... [--definition NAME] [--stage0-scripts LIST] [--stage2-scripts LIST] [--stage1-image IMAGE] [--stage2-image IMAGE] [--transition switchroot|kexec]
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
  ui [--listen 127.0.0.1:8484]
      Serve the UI and the JSON API on this computer, on a loopback address.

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
                                       --stage2-image docker.io/config0/ec2-boot-image-rocky:<commit>-10-stage2
ec2-install-boot instance set i-0abc123 --definition web
ec2-install-boot instance install i-0abc123 --reboot
ec2-install-boot instance show i-0abc123
ec2-install-boot instance install $(ec2-install-boot instance list --definition web --ids) --reboot --yes
```

What the commands promise:

- Only `instance install` lets the built-in flow wipe disk 1. `clear-hold` and `clear-local` without `--reboot` stop when an
  `install` that is still there would wipe disk 1 at the next boot, and say so. `reboot`, `clear-hold --reboot` and
  `clear-local --reboot` refuse whenever `install` is set, also when a mistake in the files would keep stage 0 from
  installing. What your own scripts do to a disk, no command can see.
- `hold`, `local` and `clear-install` write first and look afterwards: nothing keeps you from stopping a machine.
- Every other command that can wipe or reboot checks all instances and the right to reboot before its first write, and
  `instance install` also both images. It refuses an instance that does not read this bucket. Then it goes from one instance
  to the next. If one fails, it names those that are left.
- `--yes` is needed to install or reboot more than one instance, to install where `hold` or `local` is set, to let an older
  `install` run, to reboot an instance that is on hold, and to replace a script.
- `check` warns when a machine has no images, and exits 0 when that is all.
- `script delete` refuses while a list of a definition or an instance names the script.
- `instance show` and `definition show` print both lists, the file each one comes from, and as `STAGE0_SCRIPTS_ORDER` and
  `STAGE2_SCRIPTS_ORDER` the order in which the scripts run.
- A `definition.env` that somebody else changed in the meantime is not overwritten.
- `--json` has the same names as the text. `null` means that it could not be read.
- The exit status is 0, or 1 for an error or a refusal.

`NOW` in `instance list` and `instance show` comes from the report of stage 0:

| `NOW` | What it means |
|---|---|
| `stage 0 runs` | It installs, or tries again. `instance show` has the last lines. |
| `stage 0 stays` | It waits for you. `instance show` says why. |
| `left stage 0` | It rebooted into stage 1. A plain reboot does not change this line, because it does not go through stage 0. |
| `has not reached stage 0 yet` | `hold` or `install` is set, and stage 0 has not seen it: `instance install ID --reboot` (or `instance hold ID --reboot`), or wait. A plain `instance reboot` is refused while `install` is set. With `local` beside `install` it stays like this, because stage 2 boots instead. |
| `unknown: no report` | The instance has never booted a stage 0 that writes reports, or has no right to write one. |

`SSM` is `Online`, `ConnectionLost` or `not registered`. The agent runs in stage 0 and in stage 2, so `Online` alone does not
say which of them runs, and AWS says it for minutes after an agent has gone. Stage 2 is up when `NOW` is `left stage 0`, or
`has not reached stage 0 yet` with `local`, and `SSM_LAST_PING` is more than 10 seconds later than `NOW_SINCE` and than the
last reboot.

Rules for a fleet:

- Try a new pair of images on one machine first, with `instance set` and `instance install --reboot`. Then change the definition.
- The same for `TRANSITION`. It needs no install: a change in a definition acts at the next reboot of every machine that uses it.
- A change of `STAGE0_SCRIPTS`, or of one of these scripts, acts at the next boot of stage 0. A change of `STAGE2_SCRIPTS`, or of
  one of those, reaches a machine at its next install.
- Set both images in the same file, from the same build. `check` warns when the two image keys come from different files.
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
task ui-demo # the UI on 127.0.0.1:8484 with sample machines. The fake AWS and Docker Hub run in the container
task ui-test # clicks through the UI in Chromium, in Docker, against the demo, and writes pictures to out/ui
task fmt     # formats the Go files with gofmt
task qemu CASES="2 11"     # only some of the QEMU cases, by number (see test/boot.sh)
task stage1 BASE=docker.io/config0/ec2-boot-image-rocky:<commit>-10 TAG=my-stage1   # a stage 1 image
```

The QEMU test builds stage 1 of Ubuntu, Rocky 9 and Rocky 10 from boot images pinned by commit tag in the
Taskfile, and installs the same images as stage 2, pulled from Docker Hub by the instance itself. It drives the
machines with the CLI, and compares what `instance show` says about the next boot with what the machine does.
The fake gives the instance and the operator only the rights listed above.

The GitHub Action runs `build`, `test` (which includes `unit`) and `ui-test`, and on `main` it pushes to Docker Hub:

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

Everyone builds the AMI once in their own AWS account. You can run `task ami` on a computer with Docker, `task` and
AWS credentials, or use the sample in [examples/ami](examples/ami/).

On a computer:

```
git clone https://github.com/gear2000/ec2-install-boot && cd ec2-install-boot
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... AWS_DEFAULT_REGION=ap-northeast-1
task ami
```

`task ami` takes `disk.raw` from `docker.io/config0/ec2-install-boot:disk`, with Packer in Docker. `DISK` picks
another: `DISK=docker.io/config0/ec2-install-boot:<commit>-disk` or the local build `DISK=out/disk.raw`. `NAME`
(default `ec2-install-boot`) begins the AMI name and is the value of the tag `project`.

The AMI is private, in the account and region of the credentials. The region needs a default VPC. Every run makes a new AMI and its snapshot, and they stay until you delete them. Packer starts a `t3.micro` Ubuntu instance
with SSH open to the public IP of this machine only. It writes `disk.raw` onto a new 2 GB volume, registers the
snapshot of that volume, and deletes the instance, its key pair and its security group. The AMI is x86_64,
HVM, with ENA and boot mode `legacy-bios`. Its disks are deleted when the instance terminates:

- `/dev/xvda`: disk 0, 2 GB gp3, from `disk.raw`: GRUB, stage 0 and `/stage0.true`. No stage 1.
- `/dev/sdb`: disk 1, 8 GB gp3, empty.

Stage 0 comes only with the AMI: an install never changes it. For a new stage 0, make a new AMI and launch new machines
from it. `STAGE0_COMMIT` in `instance show` says which one a machine has.

### Sample GitHub Action

Copy [examples/ami](examples/ami/) into your AMI repository (the workflow, `policy.json` and `trust.json`). Then:

1. In IAM, create an OIDC identity provider for `token.actions.githubusercontent.com` with the audience `sts.amazonaws.com`, if you do not have one.
2. Create a role that trusts your repository with [trust.json](examples/ami/trust.json) (replace `ACCOUNT_ID`, `ORG`, `OWNER_ID`, `REPO` and `REPO_ID`; `gh api repos/ORG/REPO --jq '"\(.owner.id) \(.id)"'` prints both ids).
3. Attach [policy.json](examples/ami/policy.json) to that role for the EC2 rights Packer needs with `amazon-ebssurrogate`.
4. Set the repository variable `AWS_ROLE_ARN` to that role.
5. Run the workflow manually, pick the region, and leave the default ec2-install-boot commit or enter the full commit SHA of a published build.

The rights in `policy.json` were tried with a temporary session limited to exactly that policy, running `task ami` in one region. The sample workflow itself has not run on GitHub. The build workflow of this repository does not make an AMI.

## Proven and not proven

Proven on one `t3.small` in ap-northeast-1 on 2026-12-25, with an AMI from `task ami`, three disks (disk 0, disk 1 and a volume
for `/data`, the last two blank at first) and the published Rocky 9, Rocky 10 and Ubuntu pairs. The published CLI ran with only
the rights listed above:

- A new instance stays in stage 0 with SSM. Run Command is root. `instance list`, `instance show` and the report say where the
  machine is and why, here and in the cases below, except the two that say so. Nobody needed the serial console to operate the
  machine or to recover it.
- `install` writes both stages, deletes `install` and removes the flag. Stage 1 switches root on ENA, and stage 2 runs on the
  kernel of stage 1 with `/` read-write, `/data` mounted, its own network, DNS, time from `169.254.169.123` and its SSM
  agent online. On a running machine an install converts Rocky 10 to Ubuntu to Rocky 9.
- A reboot goes through stage 1 only. `hold` stops in stage 0 without touching a disk, `clear-hold` boots stage 2 again, and
  `local` beside `install` boots disk 1 and leaves `install`. `NOW` then says `has not reached stage 0 yet`, not that stage 2
  is up.
- `STAGE0_SCRIPTS`: the three example scripts, in order. `10-prepare-data-disk.sh` formatted the blank volume for `/data` and
  left the blank disk 1 alone. Stage 0 tells two blank disks apart by their EBS device names.
- `STAGE2_SCRIPTS`: from S3 onto disk 1, then run as root, sorted, at every boot, after the mount of `/data`. One that fails
  stops the scripts after it, but not the boot and not the SSM agent.
- A script or an image tag that does not exist: stage 0 stays, no disk is written, and the report names it. After the repair
  the install goes through.
- A stage 2 with no network and no SSM: `instance hold --reboot` reaches stage 0, and `instance install --reboot` repairs it.
  Until then the CLI says `left stage 0` and `Online`, and only the old `SSM_LAST_PING` shows that stage 2 is dead.

Proven that day with an earlier version of this kit: a 3.6 GB image from a private ECR repository installs on 2 GB of RAM,
MemAvailable never lower than 1.1 GB and nothing in `/tmp`.

Not proven:
- Instance types other than `t3.small`, and regions other than ap-northeast-1.
- More than one instance at a time. That the CLI refuses several IDs without `--yes` is tested against the fake only.
- `TRANSITION=kexec` on EC2, and an S3 or a registry that cannot be reached. Both ran in QEMU only.
- A switch root that PID 1 accepts and then fails is not handed over. A switch root that `switch-root.sh` or
  PID 1 refuses is.
- An interactive Session Manager shell. Run Command only.
- The CLI on macOS and on arm64. It is built, and nobody has run it.
- The UI on real machines. It ran in a browser against a fake AWS only. The team setup with the SSM tunnel, and a login proxy in front of the UI, were not run at all.

License: Apache License 2.0, see [LICENSE](LICENSE).
