output "ecs_cluster_name" { value = module.ecs.cluster_name }
output "ecs_service_name" { value = module.ecs.service_name }
output "runner_task_family" { value = module.ecs.runner_task_family }
output "ecr_repository_url" { value = module.ecr.repository_url }
output "ecr_runner_repository_url" { value = module.ecr_runner.repository_url }
output "rds_endpoint" { value = module.rds.endpoint }
output "rds_identifier" { value = module.rds.identifier }
output "dynamodb_table_name" { value = module.dynamodb.table_name }
output "log_group_name" { value = module.logging.log_group_name }
output "public_subnet_ids" { value = module.network.public_subnet_ids }
output "ecs_security_group_id" { value = module.network.ecs_security_group_id }
output "db_backend" { value = var.db_backend }
output "id_mode" { value = var.id_mode }

output "least_privilege_task_policy_json" {
  value = data.aws_iam_policy_document.cart_api_task.json
}
