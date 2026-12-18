#!/usr/bin/env bash
# usage: hack/send-event.sh <namespace> [amount]
set -euo pipefail
NS=${1:?namespace, e.g. relay-demo or merchant-lagos-bakery}
AMOUNT=${2:-5000}

# A throwaway curl pod inside the cluster, so the relay's Service name resolves.
kubectl run "send-event-$RANDOM" --rm -i --restart=Never --image=curlimages/curl -- \
  curl -sS -X POST "http://relay.${NS}.svc.cluster.local/events" \
  -H 'Content-Type: application/json' \
  -d "{\"type\":\"charge.succeeded\",\"amount\":${AMOUNT},\"currency\":\"NGN\"}" \
  -w '\nrelay answered HTTP %{http_code}\n'