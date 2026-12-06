#!/usr/bin/env bash
# Start ~4 minutes of vmstat and a SYN/RST/FIN packet capture on the instance (for diagnosing a run).
set -euo pipefail
cd "$(dirname "$0")/.."
DNS=$(awk '{print $2}' bin/instance.txt)
ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -i album-store.pem ec2-user@"$DNS" '
  command -v tcpdump >/dev/null || sudo dnf install -q -y tcpdump >/dev/null 2>&1
  sudo pkill vmstat; sudo pkill tcpdump; rm -f /tmp/vm.log; sudo rm -f /tmp/flags.pcap
  nohup vmstat -t 1 240 > /tmp/vm.log 2>&1 &
  sudo nohup timeout 240 tcpdump -i any -nn -s 96 -w /tmp/flags.pcap "tcp port 80 and tcp[tcpflags] & (tcp-syn|tcp-rst|tcp-fin) != 0" >/dev/null 2>&1 &
  sleep 1; echo monitor started'
