variable "service_name" { type = string }
variable "image" { type = string }
variable "runner_image" { type = string }
variable "container_port" { type = number }
variable "subnet_ids" { type = list(string) }
variable "security_group_ids" { type = list(string) }
variable "execution_role_arn" { type = string }
variable "task_role_arn" { type = string }
variable "log_group_name" { type = string }
variable "region" { type = string }

variable "environment" {
  type    = map(string)
  default = {}
}

variable "secrets" {
  type        = map(string)
  default     = {}
  description = "env var name -> SSM parameter ARN"
}

variable "ecs_count" {
  type    = number
  default = 1
}

variable "runner_cpu" {
  type    = string
  default = "256"
}

variable "runner_memory" {
  type    = string
  default = "512"
}

# Smallest Fargate size.
variable "cpu" {
  type    = string
  default = "256"
}

variable "memory" {
  type    = string
  default = "512"
}
