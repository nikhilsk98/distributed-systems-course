variable "aws_region" {
  type    = string
  default = "us-east-1"
}

variable "name" {
  type        = string
  default     = "hw08"
  description = "Prefix for every resource"
}

variable "service_name" {
  type    = string
  default = "hw08-carts"
}

variable "container_port" {
  type    = number
  default = 8080
}

# memory | mysql | dynamodb. Switching only creates a new task definition
# revision; the RDS instance and DynamoDB table stay up the whole time.
variable "db_backend" {
  type    = string
  default = "mysql"
  validation {
    condition     = contains(["memory", "mysql", "dynamodb"], var.db_backend)
    error_message = "db_backend must be memory, mysql or dynamodb."
  }
}

# Partition key experiment: how DynamoDB cart ids are generated.
# random (final design) or counter (single counter item, the design I had
# rejected on paper and later built to measure).
variable "id_mode" {
  type    = string
  default = "random"
  validation {
    condition     = contains(["random", "counter"], var.id_mode)
    error_message = "id_mode must be random or counter."
  }
}

# The runner generates up to 100 concurrent sessions in Python threads.
# At 0.25 vCPU the client itself would be the bottleneck, so it gets
# 1 vCPU; it only runs for a few minutes. The API stays at 0.25 vCPU.
variable "runner_cpu" {
  type    = string
  default = "1024"
}

variable "runner_memory" {
  type    = string
  default = "2048"
}

variable "ecs_count" {
  type    = number
  default = 1
  validation {
    condition     = var.ecs_count >= 0 && var.ecs_count <= 2
    error_message = "Cost cap: at most 2 tasks."
  }
}

variable "log_retention_days" {
  type    = number
  default = 1
}

variable "image_tag" {
  type    = string
  default = "latest"
}

variable "admin_cidrs" {
  type        = list(string)
  description = "My public IP as /32, for curl smoke tests"
}
