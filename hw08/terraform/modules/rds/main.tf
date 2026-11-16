# RDS MySQL 8.0, sized for the cheapest possible run.

resource "random_password" "db" {
  length  = 24
  special = false # keeps the DSN simple; 24 alphanumerics is still ~143 bits
}

# Password lives in SSM Parameter Store (standard tier = free), not
# Secrets Manager (billed per secret per month). ECS injects it as an env var.
resource "aws_ssm_parameter" "db_password" {
  name  = "/${var.name}/db/password"
  type  = "SecureString"
  tier  = "Standard"
  value = random_password.db.result
}

resource "aws_db_subnet_group" "this" {
  name       = "${var.name}-db-subnets"
  subnet_ids = var.private_subnet_ids
}

# Only the ECS task security group can reach 3306. No CIDR rules at all.
resource "aws_security_group" "db" {
  name        = "${var.name}-rds-sg"
  description = "MySQL from ECS tasks only"
  vpc_id      = var.vpc_id

  ingress {
    description     = "MySQL from cart API tasks"
    from_port       = 3306
    to_port         = 3306
    protocol        = "tcp"
    security_groups = [var.ecs_security_group_id]
  }
}

resource "aws_db_instance" "this" {
  identifier     = "${var.name}-mysql"
  engine         = "mysql"
  engine_version = "8.0"
  instance_class = "db.t3.micro"

  allocated_storage     = 20 # minimum
  max_allocated_storage = 0  # no storage autoscaling
  storage_type          = "gp3"
  storage_encrypted     = true # free with the AWS-managed key

  db_name  = var.db_name
  username = var.db_username
  password = random_password.db.result
  port     = 3306

  db_subnet_group_name   = aws_db_subnet_group.this.name
  vpc_security_group_ids = [aws_security_group.db.id]
  publicly_accessible    = false
  multi_az               = false

  # Cost knobs: no backups, no Performance Insights, no enhanced monitoring.
  backup_retention_period      = 0
  performance_insights_enabled = false
  monitoring_interval          = 0

  # Assignment settings: easy teardown.
  skip_final_snapshot = true
  deletion_protection = false
  apply_immediately   = true
}
