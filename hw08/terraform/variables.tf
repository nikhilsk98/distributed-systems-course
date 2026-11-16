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
