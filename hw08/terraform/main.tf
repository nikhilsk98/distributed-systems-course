# HW8: the HW5 module layout (network, ecr, logging, ecs) plus rds and dynamodb.

module "network" {
  source         = "./modules/network"
  name           = var.name
  region         = var.aws_region
  container_port = var.container_port
  admin_cidrs    = var.admin_cidrs
}

module "ecr" {
  source          = "./modules/ecr"
  repository_name = "${var.name}-cart-api"
}

module "ecr_runner" {
  source          = "./modules/ecr"
  repository_name = "${var.name}-test-runner"
}

module "logging" {
  source            = "./modules/logging"
  service_name      = var.service_name
  retention_in_days = var.log_retention_days
}

module "rds" {
  source                = "./modules/rds"
  name                  = var.name
  vpc_id                = module.network.vpc_id
  private_subnet_ids    = module.network.private_subnet_ids
  ecs_security_group_id = module.network.ecs_security_group_id
}

module "dynamodb" {
  source = "./modules/dynamodb"
  name   = var.name
}

# Learner Lab doesn't allow iam:CreateRole, so tasks run as the pre-made
# LabRole (same as HW5). See iam.tf for the policy I'd attach otherwise.
data "aws_iam_role" "lab_role" {
  name = "LabRole"
}

module "ecs" {
  source             = "./modules/ecs"
  service_name       = var.service_name
  image              = "${module.ecr.repository_url}:${var.image_tag}"
  runner_image       = "${module.ecr_runner.repository_url}:latest"
  container_port     = var.container_port
  subnet_ids         = module.network.public_subnet_ids
  security_group_ids = [module.network.ecs_security_group_id]
  execution_role_arn = data.aws_iam_role.lab_role.arn
  task_role_arn      = data.aws_iam_role.lab_role.arn
  log_group_name     = module.logging.log_group_name
  region             = var.aws_region
  ecs_count          = var.ecs_count
  runner_cpu         = var.runner_cpu
  runner_memory      = var.runner_memory

  environment = {
    DB_BACKEND          = var.db_backend
    DB_HOST             = module.rds.address
    DB_PORT             = tostring(module.rds.port)
    DB_NAME             = module.rds.db_name
    DB_USER             = module.rds.username
    DDB_TABLE           = module.dynamodb.table_name
    DDB_CONSISTENT_READ = "false"
    ID_MODE             = var.id_mode
    DEBUG_ENDPOINTS     = "true" # pool stats + consistency probe; SG limits who can reach them
    AWS_REGION          = var.aws_region
  }
  secrets = {
    DB_PASSWORD = module.rds.password_parameter_arn
  }
}
