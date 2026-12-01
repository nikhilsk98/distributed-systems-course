# Shared helpers for the AWS scripts (sourced).
KEY=terraform/hw10-key.pem
SSHOPT="-i $KEY -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=10"
read -r -a PUB <bin/public_ips
read -r -a PRIV <bin/private_ips
LT=${PUB[5]}
rsh() { local h=$1; shift; ssh $SSHOPT ec2-user@"$h" "$@"; }
# node URLs as seen from inside the VPC
LF_URLS=$(for i in 0 1 2 3 4; do printf "http://%s:8080," "${PRIV[$i]}"; done | sed 's/,$//')

# start_cluster lf|ll : (re)start the kvnode container on all 5 nodes
start_cluster() {
  local mode=$1 pids=()
  for i in 0 1 2 3 4; do
    local id=n$((i + 1)) peers="" role
    for j in 0 1 2 3 4; do
      [ "$j" = "$i" ] || peers+="n$((j + 1))=http://${PRIV[$j]}:8080,"
    done
    if [ "$mode" = ll ]; then role=leaderless; elif [ "$i" = 0 ]; then role=leader; else role=follower; fi
    # Docker loads nf_conntrack; its default table on a 1 GiB t3.micro is
    # small and filled up under load (kernel: "table full, dropping packet").
    rsh "${PUB[$i]}" "sudo sysctl -qw net.netfilter.nf_conntrack_max=524288 net.netfilter.nf_conntrack_tcp_timeout_time_wait=10 net.ipv4.tcp_tw_reuse=1; docker rm -f kv >/dev/null 2>&1; docker run -d --name kv --network host --ulimit nofile=65536:65536 \
      -e NODE_ID=$id -e ROLE=$role -e PORT=8080 -e PEERS=${peers%,} -e LEADER_URL=http://${PRIV[0]}:8080 hw10-kvnode:amd64 >/dev/null" &
    pids+=($!)
  done
  for p in "${pids[@]}"; do wait "$p"; done
  for i in 0 1 2 3 4; do
    until rsh "$LT" "curl -sf http://${PRIV[$i]}:8080/health" >/dev/null; do sleep 1; done
  done
  echo "cluster $mode healthy"
}
