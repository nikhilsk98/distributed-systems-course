variable "name" { type = string }
variable "vpc_id" { type = string }
variable "private_subnet_ids" { type = list(string) }
variable "ecs_security_group_id" { type = string }

variable "db_name" {
  type    = string
  default = "carts"
}

variable "db_username" {
  type    = string
  default = "cartadmin"
}
