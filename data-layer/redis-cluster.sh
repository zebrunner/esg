#!/bin/bash
sleep 10

# find nodes ip addresses
# with --cluster-replicas 1 6 nodes is a min
# 3 nodes for master
node_1_ip=$(getent hosts redis-node-1 | awk '{ print $1 }')
node_2_ip=$(getent hosts redis-node-2 | awk '{ print $1 }')
node_3_ip=$(getent hosts redis-node-3 | awk '{ print $1 }')
# 3 nodes for replica
node_4_ip=$(getent hosts redis-node-4 | awk '{ print $1 }')
node_5_ip=$(getent hosts redis-node-5 | awk '{ print $1 }')
node_6_ip=$(getent hosts redis-node-6 | awk '{ print $1 }')

nodes_ips="$node_1_ip $node_2_ip $node_3_ip $node_4_ip $node_5_ip $node_6_ip"
known_nodes=$(redis-cli -h "$node_1_ip" cluster info | grep cluster_known_nodes | cut -d: -f2 | tr -d '\r')

if [ "$known_nodes" = "1" ]; then
  # --cluster-replicas 1 == 1 slave per master
  redis-cli --cluster create $node_1_ip:6379 $node_2_ip:6379 $node_3_ip:6379 $node_4_ip:6379 $node_5_ip:6379 $node_6_ip:6379 --cluster-replicas 1 --cluster-yes
else
  # cluster already exists, docker may have assigned new ip addresses to the nodes after restart
  for node_ip in $nodes_ips; do
    for peer_ip in $nodes_ips; do
      if [ "$node_ip" != "$peer_ip" ]; then
        redis-cli -h "$node_ip" cluster meet "$peer_ip" 6379
      fi
    done
  done
fi
