output "vpc_id" { value = data.aws_vpc.default.id }
output "public_subnet_ids" { value = data.aws_subnets.public.ids }
output "private_subnet_ids" { value = aws_subnet.private[*].id }
output "ecs_security_group_id" { value = aws_security_group.ecs.id }
