# The AMI made from disk.raw: disk 0 is a 2 GB volume with disk.raw on it, which has /stage0.true and no
# stage 1, so a new instance boots stage 0. Disk 1 is an empty 8 GB volume.
# Packer starts a small Ubuntu instance, attaches a new 2 GB volume, writes disk.raw onto it over SSH,
# and registers a snapshot of that volume as the root of the AMI. Run it with "task ami".

packer {
  required_plugins {
    amazon = {
      source  = "github.com/hashicorp/amazon"
      version = "= 1.8.4"
    }
  }
}

variable "region" {
  type    = string
  default = env("AWS_DEFAULT_REGION")
}

# The prefix of the AMI name, and the value of the tag "project" on everything Packer makes.
variable "name" {
  type = string
}

# The gzip of disk.raw. Uploading 2 GB of mostly zeros would be slow.
variable "disk" {
  type = string
}

locals {
  tags = { project = var.name, Name = "${var.name}-${formatdate("YYYYMMDDhhmmss", timestamp())}" }
}

source "amazon-ebssurrogate" "disk" {
  region        = var.region
  instance_type = "t3.micro"
  source_ami_filter {
    owners      = ["099720109477"]
    most_recent = true
    filters = {
      name                = "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-*"
      virtualization-type = "hvm"
    }
  }
  ssh_username                              = "ubuntu"
  associate_public_ip_address               = true
  temporary_security_group_source_public_ip = true
  temporary_key_pair_name                   = "${local.tags.Name}-packer"

  launch_block_device_mappings {
    device_name           = "/dev/sdf"
    volume_size           = 2
    volume_type           = "gp3"
    delete_on_termination = true
  }

  ami_name                = local.tags.Name
  ami_description         = "ec2-install-boot: disk 0 boots stage 0, disk 1 empty"
  ami_architecture        = "x86_64"
  ami_virtualization_type = "hvm"
  ena_support             = true
  boot_mode               = "legacy-bios"
  ami_root_device {
    source_device_name    = "/dev/sdf"
    device_name           = "/dev/xvda"
    volume_size           = 2
    volume_type           = "gp3"
    delete_on_termination = true
  }
  ami_block_device_mappings {
    device_name           = "/dev/sdb"
    volume_size           = 8
    volume_type           = "gp3"
    delete_on_termination = true
  }

  tags            = local.tags
  snapshot_tags   = local.tags
  run_tags        = local.tags
  run_volume_tags = local.tags
}

build {
  sources = ["source.amazon-ebssurrogate.disk"]

  provisioner "file" {
    source      = var.disk
    destination = "/tmp/disk.raw.gz"
  }

  # The new volume is the only 2 GiB disk. A new EBS volume reads as zeros, so dd can skip them.
  provisioner "shell" {
    inline_shebang = "/bin/bash -e"
    inline = [
      "set -euo pipefail",
      "disk=$(lsblk -dnbpo NAME,SIZE | awk '$2 == 2147483648 {print $1}')",
      "[ \"$(echo $disk | wc -w)\" = 1 ] || { echo \"want exactly one 2 GiB disk, found: $disk\" >&2; lsblk >&2; exit 1; }",
      "zcat /tmp/disk.raw.gz | sudo dd of=$disk bs=4M conv=sparse status=none",
      "sudo sync",
      "echo \"wrote disk.raw to $disk\"",
    ]
  }
}
