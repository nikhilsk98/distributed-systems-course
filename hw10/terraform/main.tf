# HW10: 5 KV nodes + 1 load-tester instance, all t3.micro in one default
# public subnet. No ALB/NAT/ECR: the image is scp'd in and docker-loaded.
terraform {
  required_providers {
    aws   = { source = "hashicorp/aws", version = "~> 5.0" }
    tls   = { source = "hashicorp/tls", version = "~> 4.0" }
    local = { source = "hashicorp/local", version = "~> 2.0" }
  }
}

provider "aws" { region = var.region }

variable "region" {
  type    = string
  default = "us-east-1"
}
variable "instance_type" {
  type    = string
  default = "t3.micro"
}
variable "my_ip_cidr" {
  type        = string
  description = "Your public IP /32, for SSH only"
}

data "aws_vpc" "default" { default = true }

data "aws_subnets" "default" {
  filter {
    name   = "vpc-id"
    values = [data.aws_vpc.default.id]
  }
  filter {
    name   = "default-for-az"
    values = ["true"]
  }
  filter {
    name   = "availability-zone"
    values = ["${var.region}a"]
  }
}

data "aws_subnet" "chosen" { id = data.aws_subnets.default.ids[0] }

data "aws_ssm_parameter" "al2023" {
  name = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64"
}

resource "tls_private_key" "ssh" {
  algorithm = "ED25519"
}

resource "aws_key_pair" "hw10" {
  key_name   = "hw10-kv"
  public_key = tls_private_key.ssh.public_key_openssh
}

resource "local_sensitive_file" "ssh_key" {
  content         = tls_private_key.ssh.private_key_openssh
  filename        = "${path.module}/hw10-key.pem"
  file_permission = "0600"
}

resource "aws_security_group" "hw10" {
  name        = "hw10-kv"
  description = "HW10 KV cluster"
  vpc_id      = data.aws_vpc.default.id

  ingress {
    description = "SSH from my IP"
    from_port   = 22
    to_port     = 22
    protocol    = "tcp"
    cidr_blocks = [var.my_ip_cidr]
  }
  ingress {
    description = "KV port, only inside this group"
    from_port   = 8080
    to_port     = 8080
    protocol    = "tcp"
    self        = true
  }
  egress {
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }
}

locals {
  # index 0..4 = DB nodes n1..n5, index 5 = load tester
  names = ["n1", "n2", "n3", "n4", "n5", "loadtester"]
}

resource "aws_instance" "node" {
  count                                = 6
  ami                                  = data.aws_ssm_parameter.al2023.value
  instance_type                        = var.instance_type
  subnet_id                            = data.aws_subnet.chosen.id
  private_ip                           = cidrhost(data.aws_subnet.chosen.cidr_block, 10 + count.index)
  key_name                             = aws_key_pair.hw10.key_name
  vpc_security_group_ids               = [aws_security_group.hw10.id]
  associate_public_ip_address          = true
  instance_initiated_shutdown_behavior = "terminate"

  # Docker, plus a hard stop after 150 minutes in case teardown is forgotten.
  user_data = <<-EOT
    #!/bin/bash
    shutdown -h +150
    dnf install -y docker
    systemctl enable --now docker
    usermod -aG docker ec2-user
  EOT

  tags = { Name = "hw10-${local.names[count.index]}", Project = "hw10" }
}

output "public_ips" { value = aws_instance.node[*].public_ip }
output "private_ips" { value = aws_instance.node[*].private_ip }
