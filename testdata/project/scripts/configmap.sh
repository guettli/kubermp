#!/usr/bin/env bash
# Renders a ConfigMap that names the cluster: scripts get the cluster and
# component in the environment.
set -euo pipefail
cat <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: info
data:
  cluster: $KUBERMP_CLUSTER
  component: $KUBERMP_COMPONENT
  status: PLACEHOLDER
YAML
