variable "name" { type = string }
variable "region" { type = string }
variable "container_port" { type = number }

variable "azs" {
  type    = list(string)
  default = ["us-east-1a", "us-east-1b"]
}

# Unused /24s inside the default VPC (its default subnets stop at 172.31.95.255).
variable "private_cidrs" {
  type    = list(string)
  default = ["172.31.96.0/24", "172.31.97.0/24"]
}

variable "admin_cidrs" {
  type        = list(string)
  description = "CIDRs allowed to call the API directly (my laptop)"
}
