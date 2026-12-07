#!/usr/bin/env bash
# Idempotent deploy of the Album Store to a single EC2 instance tagged Name=album-store.
# Usage: scripts/deploy.sh            (create/reuse instance, build, install, smoke test)
# Tuning knobs (written to /etc/album-store.env): WORKERS HEALTH_DRAIN PERSIST_BATCH PERSIST_INTERVAL_MS GOGC
# Override instance type for a new instance with INSTANCE_TYPE=...
# RESET_DATA=1 wipes the data dir before restart (clean state between benchmark runs).
# STAGE_PCT=50 stages uploads on a tmpfs sized to that % of RAM (movers copy them to disk later).
# ACCESS_LOG=1 (or true) writes a per-request log to /var/lib/album-store/access.log; 0 or unset disables it.
# CONN_CLOSE=1 sends "Connection: close" on every response so the server closes connections first.
set -euo pipefail
cd "$(dirname "$0")/.."
export AWS_REGION=us-west-2 AWS_DEFAULT_REGION=us-west-2
NAME=album-store
KEY_FILE=${KEY_FILE:-$PWD/album-store.pem}
KEY_NAME=${KEY_NAME:-album-store}
SSH_OPTS=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=10)

log() { echo "[deploy] $*" >&2; }

# --- key pair ---
if [[ ! -f "$KEY_FILE" ]]; then
  if aws ec2 create-key-pair --key-name "$KEY_NAME" --query KeyMaterial --output text > "$KEY_FILE.new" 2>/dev/null; then
    mv "$KEY_FILE.new" "$KEY_FILE"; chmod 400 "$KEY_FILE"; log "created key pair $KEY_NAME"
  else
    rm -f "$KEY_FILE.new"; KEY_NAME=vockey
    KEY_FILE=${VOCKEY_PEM:?create-key-pair denied; set VOCKEY_PEM to the vockey .pem path}
    log "using vockey"
  fi
fi

# --- security group ---
VPC=$(aws ec2 describe-vpcs --filters Name=isDefault,Values=true --query 'Vpcs[0].VpcId' --output text)
SG=$(aws ec2 describe-security-groups --filters Name=group-name,Values=$NAME-sg Name=vpc-id,Values=$VPC --query 'SecurityGroups[0].GroupId' --output text)
if [[ "$SG" == "None" ]]; then
  SG=$(aws ec2 create-security-group --group-name $NAME-sg --description "album store" --vpc-id "$VPC" --query GroupId --output text)
  aws ec2 authorize-security-group-ingress --group-id "$SG" --protocol tcp --port 80 --cidr 0.0.0.0/0 >/dev/null
  log "created security group $SG"
fi
MYIP=$(curl -s -m 10 https://checkip.amazonaws.com | tr -d '\n')
aws ec2 authorize-security-group-ingress --group-id "$SG" --protocol tcp --port 22 --cidr "$MYIP/32" >/dev/null 2>&1 || true

# --- instance ---
find_instance() {
  aws ec2 describe-instances --filters Name=tag:Name,Values=$NAME Name=instance-state-name,Values=pending,running,stopping,stopped \
    --query 'Reservations[].Instances[0].InstanceId' --output text | awk '{print $1}'
}
IID=$(find_instance)
USERDATA=$(cat <<'UD'
#!/bin/bash
cat > /etc/sysctl.d/99-album-store.conf <<S
net.core.somaxconn=65535
net.ipv4.tcp_max_syn_backlog=65535
net.ipv4.ip_local_port_range=1024 65535
S
sysctl --system
UD
)
launch() { # type arch volume-json
  local ami
  ami=$(aws ssm get-parameter --name "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-$2" --query Parameter.Value --output text)
  aws ec2 run-instances --image-id "$ami" --instance-type "$1" --key-name "$KEY_NAME" --security-group-ids "$SG" \
    --block-device-mappings "$3" --user-data "$USERDATA" \
    --tag-specifications "ResourceType=instance,Tags=[{Key=Name,Value=$NAME}]" --query 'Instances[0].InstanceId' --output text
}
if [[ -z "$IID" || "$IID" == "None" ]]; then
  VOL_FAST='[{"DeviceName":"/dev/xvda","Ebs":{"VolumeSize":20,"VolumeType":"gp3","Iops":3000,"Throughput":250,"DeleteOnTermination":true}}]'
  VOL_STD='[{"DeviceName":"/dev/xvda","Ebs":{"VolumeSize":20,"VolumeType":"gp3","DeleteOnTermination":true}}]'
  TYPE=${INSTANCE_TYPE:-c7g.large}
  ARCH=arm64; [[ "$TYPE" == t3* || "$TYPE" == c7i* || "$TYPE" == m5* ]] && ARCH=x86_64
  IID=$(launch "$TYPE" $ARCH "$VOL_FAST" 2>/dev/null || launch "$TYPE" $ARCH "$VOL_STD" 2>/dev/null || true)
  if [[ -z "$IID" ]]; then
    log "$TYPE not permitted, falling back to t3.medium"
    IID=$(launch t3.medium x86_64 "$VOL_FAST" 2>/dev/null || launch t3.medium x86_64 "$VOL_STD")
  fi
  log "launched $IID"
fi
STATE=$(aws ec2 describe-instances --instance-ids "$IID" --query 'Reservations[0].Instances[0].State.Name' --output text)
[[ "$STATE" == "stopped" ]] && aws ec2 start-instances --instance-ids "$IID" >/dev/null
aws ec2 wait instance-running --instance-ids "$IID"
read -r DNS ARCH ITYPE < <(aws ec2 describe-instances --instance-ids "$IID" \
  --query 'Reservations[0].Instances[0].[PublicDnsName,Architecture,InstanceType]' --output text)
GOARCH=arm64; [[ "$ARCH" == "x86_64" ]] && GOARCH=amd64
# Launching with a custom throughput is denied on Learner Lab, but modify-volume is allowed.
read -r VOL TP < <(aws ec2 describe-volumes --filters Name=attachment.instance-id,Values="$IID" --query 'Volumes[0].[VolumeId,Throughput]' --output text)
if [[ "$TP" -lt 250 ]]; then
  aws ec2 modify-volume --volume-id "$VOL" --throughput 250 --iops 3000 >/dev/null 2>&1 && log "raising $VOL throughput to 250 MB/s" || log "volume throughput stays at $TP"
fi
log "instance $IID $ITYPE $ARCH $DNS"

# --- build + install ---
mkdir -p bin
CGO_ENABLED=0 GOOS=linux GOARCH=$GOARCH go build -trimpath -ldflags="-s -w" -o bin/album-store-linux ./cmd/server
for i in $(seq 1 40); do ssh "${SSH_OPTS[@]}" -i "$KEY_FILE" ec2-user@"$DNS" true 2>/dev/null && break; sleep 5; done
scp "${SSH_OPTS[@]}" -i "$KEY_FILE" bin/album-store-linux ec2-user@"$DNS":/tmp/album-store
ssh "${SSH_OPTS[@]}" -i "$KEY_FILE" ec2-user@"$DNS" sudo bash -s <<REMOTE
set -e
id album-store >/dev/null 2>&1 || useradd --system --home-dir /var/lib/album-store --shell /sbin/nologin album-store
mkdir -p /var/lib/album-store && chown album-store: /var/lib/album-store
install -m 755 /tmp/album-store /usr/local/bin/album-store
MEM_MB=\$(awk '/MemTotal/{print int(\$2/1024)}' /proc/meminfo)
STAGE_PCT=${STAGE_PCT:-0}
MEMLIMIT_PCT=70
if [[ \$STAGE_PCT -gt 0 ]]; then
  mkdir -p /mnt/album-stage
  if mountpoint -q /mnt/album-stage; then mount -o remount,size=\${STAGE_PCT}% /mnt/album-stage
  else mount -t tmpfs -o size=\${STAGE_PCT}%,mode=0755 tmpfs /mnt/album-stage; fi
  grep -q album-stage /etc/fstab || echo "tmpfs /mnt/album-stage tmpfs size=\${STAGE_PCT}%,mode=0755 0 0" >> /etc/fstab
  sed -i "s|^tmpfs /mnt/album-stage .*|tmpfs /mnt/album-stage tmpfs size=\${STAGE_PCT}%,mode=0755 0 0|" /etc/fstab
  chown album-store: /mnt/album-stage
  MEMLIMIT_PCT=\$(( 90 - STAGE_PCT < 20 ? 20 : 90 - STAGE_PCT ))
fi
cat > /etc/album-store.env <<ENV
PUBLIC_BASE_URL=http://$DNS
DATA_DIR=/var/lib/album-store
ADDR=:80
GOMEMLIMIT=\$((MEM_MB*MEMLIMIT_PCT/100))MiB
GOGC=${GOGC:-100}
HEALTH_DRAIN=${HEALTH_DRAIN:-true}
PERSIST_BATCH=${PERSIST_BATCH:-500}
PERSIST_INTERVAL_MS=${PERSIST_INTERVAL_MS:-10}
${WORKERS:+WORKERS=$WORKERS}
\$( [[ \$STAGE_PCT -gt 0 ]] && echo STAGE_DIR=/mnt/album-stage )
ACCESS_LOG=${ACCESS_LOG:-0}
CONN_CLOSE=${CONN_CLOSE:-0}
ENV
cat > /etc/systemd/system/album-store.service <<UNIT
[Unit]
Description=Album Store
After=network-online.target
Wants=network-online.target
[Service]
User=album-store
EnvironmentFile=/etc/album-store.env
ExecStart=/usr/local/bin/album-store
Restart=always
RestartSec=1
LimitNOFILE=1048576
AmbientCapabilities=CAP_NET_BIND_SERVICE
[Install]
WantedBy=multi-user.target
UNIT
sysctl -q -w net.core.somaxconn=65535 net.ipv4.tcp_max_syn_backlog=65535 net.ipv4.ip_local_port_range="1024 65535"
systemctl daemon-reload
systemctl enable album-store >/dev/null 2>&1
if [[ "${RESET_DATA:-}" == 1 ]]; then systemctl stop album-store || true; rm -rf /var/lib/album-store/* /mnt/album-stage/* 2>/dev/null; fi
systemctl restart album-store
REMOTE
for i in $(seq 1 30); do curl -sf -m 3 "http://$DNS/health" >/dev/null && break; sleep 1; done
echo "$IID $DNS" > bin/instance.txt
log "deployed: http://$DNS"
[[ "${SKIP_SMOKE:-}" == 1 ]] || scripts/smoke.sh "http://$DNS"
