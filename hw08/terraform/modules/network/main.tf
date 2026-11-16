# Network: reuse the default VPC (same as HW5) and add only what's free.
#  - ECS tasks run in the default public subnets with a public IP, so they
#    can pull from ECR without a NAT gateway (NAT is billed per hour).
#  - RDS gets two new private subnets with a route table that has no
#    internet route at all.
#  - A DynamoDB gateway endpoint (free) keeps DynamoDB traffic on the AWS
#    network.

data "aws_vpc" "default" {
  default = true
}

# Only two AZs for the tasks; that's all we need with desired_count = 1.
data "aws_subnets" "public" {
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
    values = var.azs
  }
}

data "aws_route_table" "main" {
  vpc_id = data.aws_vpc.default.id
  filter {
    name   = "association.main"
    values = ["true"]
  }
}

# Private subnets for RDS (a DB subnet group needs at least two AZs).
resource "aws_subnet" "private" {
  count                   = length(var.azs)
  vpc_id                  = data.aws_vpc.default.id
  availability_zone       = var.azs[count.index]
  cidr_block              = var.private_cidrs[count.index]
  map_public_ip_on_launch = false
  tags                    = { Name = "${var.name}-private-${var.azs[count.index]}" }
}

# No routes besides the implicit "local" one -> nothing in here can reach
# or be reached from the internet.
resource "aws_route_table" "private" {
  vpc_id = data.aws_vpc.default.id
  tags   = { Name = "${var.name}-private" }
}

resource "aws_route_table_association" "private" {
  count          = length(aws_subnet.private)
  subnet_id      = aws_subnet.private[count.index].id
  route_table_id = aws_route_table.private.id
}

resource "aws_vpc_endpoint" "dynamodb" {
  vpc_id            = data.aws_vpc.default.id
  service_name      = "com.amazonaws.${var.region}.dynamodb"
  vpc_endpoint_type = "Gateway"
  route_table_ids   = [data.aws_route_table.main.id]
  tags              = { Name = "${var.name}-dynamodb" }
}

# ECS task security group: the API port is open only to my IP (for smoke
# tests) and to other tasks in this same group (the in-VPC test runner).
resource "aws_security_group" "ecs" {
  name        = "${var.name}-ecs-sg"
  description = "Cart API tasks"
  vpc_id      = data.aws_vpc.default.id

  ingress {
    description = "API from my laptop"
    from_port   = var.container_port
    to_port     = var.container_port
    protocol    = "tcp"
    cidr_blocks = var.admin_cidrs
  }

  ingress {
    description = "API from the test runner task"
    from_port   = var.container_port
    to_port     = var.container_port
    protocol    = "tcp"
    self        = true
  }

  egress {
    description = "ECR, CloudWatch Logs, SSM, DynamoDB, RDS"
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }
}
