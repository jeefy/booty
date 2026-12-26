#!/usr/bin/env bash
# Opt-in Tier 2 End-to-End test against a real ephemeral kind Kubernetes cluster.
# Exercises compiled `booty` + `bootyctl` binaries against a real Kubernetes API
# server (live node/pod inspection via the lightweight monitor, Secret creation,
# app catalog, alert receivers + silences, and the irreversible Solo -> Fleet
# promotion ratchet).
#
# Usage:
#   ./hack/e2e-cluster.sh
#   KEEP_CLUSTER=1 ./hack/e2e-cluster.sh   # inspect cluster after run
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CLUSTER_NAME="${CLUSTER_NAME:-booty-e2e-$$}"
KEEP_CLUSTER="${KEEP_CLUSTER:-0}"
TMPDIR="$(mktemp -d "${TMPDIR:-/tmp}/booty-e2e.XXXXXX")"
BOOTY_PID=""

cleanup() {
  local rc=$?
  if [[ -n "${BOOTY_PID}" ]] && kill -0 "${BOOTY_PID}" 2>/dev/null; then
    kill "${BOOTY_PID}" 2>/dev/null || true
    wait "${BOOTY_PID}" 2>/dev/null || true
  fi
  if [[ "${KEEP_CLUSTER}" != "1" ]]; then
    kind delete cluster --name "${CLUSTER_NAME}" >/dev/null 2>&1 || true
    rm -rf "${TMPDIR}"
  else
    echo "KEEP_CLUSTER=1 set; leaving kind cluster '${CLUSTER_NAME}' and ${TMPDIR}"
  fi
  exit "${rc}"
}
trap cleanup EXIT

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "ERROR: required command '$1' not found in PATH" >&2
    exit 1
  fi
}

require_cmd go
require_cmd kind
require_cmd curl

# Auto-detect container provider for kind (prefer Docker if daemon is up, else Podman).
if [[ -z "${KIND_EXPERIMENTAL_PROVIDER:-}" ]]; then
  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    echo "==> Using Docker provider for kind"
  elif command -v podman >/dev/null 2>&1; then
    export KIND_EXPERIMENTAL_PROVIDER=podman
    echo "==> Using Podman provider for kind (KIND_EXPERIMENTAL_PROVIDER=podman)"
  else
    echo "ERROR: neither a running Docker daemon nor Podman was found" >&2
    exit 1
  fi
fi

# Pick free localhost TCP & UDP ports for booty.
find_free_port() {
  python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()'
}
find_free_udp_port() {
  python3 -c 'import socket; s=socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()'
}

BOOTY_PORT="${BOOTY_PORT:-$(find_free_port)}"
TFTP_PORT="${TFTP_PORT:-$(find_free_udp_port)}"
BOOTY_URL="http://127.0.0.1:${BOOTY_PORT}"

echo "==> Building booty and bootyctl binaries"
if [[ ! -f "${REPO_ROOT}/web/dist/index.html" ]]; then
  (cd "${REPO_ROOT}/web" && npm ci && npm run build)
fi
(cd "${REPO_ROOT}" && go build -o "${TMPDIR}/booty" ./cmd && go build -o "${TMPDIR}/bootyctl" ./cmd/bootyctl)

echo "==> Creating ephemeral kind cluster '${CLUSTER_NAME}'"
kind create cluster --name "${CLUSTER_NAME}" --kubeconfig "${TMPDIR}/kubeconfig" --wait 120s

echo "==> Starting booty daemon on ${BOOTY_URL} against live kind API"
"${TMPDIR}/booty" \
  --dataDir="${TMPDIR}/data" \
  --serverIP="127.0.0.1" \
  --httpPort="${BOOTY_PORT}" \
  --tftpPort="${TFTP_PORT}" \
  --controlPlane=external \
  --kubeconfig="${TMPDIR}/kubeconfig" \
  --platform=solo \
  --flatcarChannel=none \
  --coreOSChannel=none \
  --updateSchedule="0 0 1 1 *" \
  >"${TMPDIR}/booty.log" 2>&1 &
BOOTY_PID=$!

for _ in $(seq 1 50); do
  if curl -fsS "${BOOTY_URL}/platform/status" >/dev/null 2>&1; then
    break
  fi
  if ! kill -0 "${BOOTY_PID}" 2>/dev/null; then
    echo "ERROR: booty exited prematurely:" >&2
    cat "${TMPDIR}/booty.log" >&2
    exit 1
  fi
  sleep 0.2
done
curl -fsS "${BOOTY_URL}/platform/status" >/dev/null

echo "==> 1. Verifying solo status and live Kubernetes connectivity"
STATUS_OUT="$("${TMPDIR}/bootyctl" --server "${BOOTY_URL}" status)"
echo "${STATUS_OUT}"
grep -q "Mode:        solo" <<<"${STATUS_OUT}"
grep -q "connected=true" <<<"${STATUS_OUT}"
grep -q "nodes=1" <<<"${STATUS_OUT}"

echo "==> 2. Verifying curated app catalog"
CAT_OUT="$("${TMPDIR}/bootyctl" --server "${BOOTY_URL}" app catalog)"
grep -q "jellyfin" <<<"${CAT_OUT}"

echo "==> 3. Verifying alert receiver + active alerts (live lite monitor against kind)"
"${TMPDIR}/bootyctl" --server "${BOOTY_URL}" alert add \
  --type webhook \
  --name kind-test-hook \
  --webhook "http://127.0.0.1:9/noop"
ALERT_LIST="$("${TMPDIR}/bootyctl" --server "${BOOTY_URL}" alert list)"
grep -q "kind-test-hook" <<<"${ALERT_LIST}"
ACTIVE_JSON="$(curl -fsS "${BOOTY_URL}/alerts/active")"
grep -q '"alerts"' <<<"${ACTIVE_JSON}"
if command -v kubectl >/dev/null 2>&1; then
  kubectl --kubeconfig="${TMPDIR}/kubeconfig" -n monitoring get secret booty-alert-secrets >/dev/null
  echo "    Verified live K8s Secret monitoring/booty-alert-secrets in kind cluster"
fi

echo "==> 4. Verifying irreversible Solo -> Fleet promotion & downgrade refusal"
BAD_CODE="$(curl -s -o /dev/null -w '%{http_code}' -X POST "${BOOTY_URL}/platform/promote" \
  -H 'Content-Type: application/json' \
  -d '{"confirm":false,"endpoint":"192.168.50.10"}')"
if [[ "${BAD_CODE}" != "409" ]]; then
  echo "ERROR: expected 409 for unconfirmed promote, got ${BAD_CODE}" >&2
  exit 1
fi

"${TMPDIR}/bootyctl" --server "${BOOTY_URL}" fleet promote --endpoint 192.168.50.10 --yes
STATUS_FLEET="$("${TMPDIR}/bootyctl" --server "${BOOTY_URL}" status)"
grep -q "Mode:        fleet" <<<"${STATUS_FLEET}"

TOKEN_OUT="$("${TMPDIR}/bootyctl" --server "${BOOTY_URL}" fleet token)"
grep -q "bootyctl join" <<<"${TOKEN_OUT}"

DOWNGRADE_CODE="$(curl -s -o /dev/null -w '%{http_code}' -X PUT "${BOOTY_URL}/platform/mode" \
  -H 'Content-Type: application/json' \
  -d '{"mode":"solo"}')"
if [[ "${DOWNGRADE_CODE}" != "409" ]]; then
  echo "ERROR: expected 409 for fleet->solo downgrade, got ${DOWNGRADE_CODE}" >&2
  exit 1
fi

echo "==> PASS: Tier 2 live kind cluster E2E completed cleanly!"
