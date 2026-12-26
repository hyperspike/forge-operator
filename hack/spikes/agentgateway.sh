#!/usr/bin/env bash
# Phase 0 spike (#857), results in docs/design/software-factory-agent-runners.md
# ("Result: gateway spike"): agentgateway in front of an agent Runner's job
# pods, on Forgejo with a Persistent gitea-runner and the Kubernetes backend.
#
#   1. Do jobs reach the model through the gateway without holding a key?
#   2. Does the CiliumNetworkPolicy the operator writes for an agent Runner
#      leave a job only the forge and the gateway?
#   3. Does gitea-runner give jobs Forgejo's Actions OIDC request variables,
#      and can a job get an ID token anyway?
#   4. Can agentgateway validate that token against Forgejo's JWKS and name
#      the repository and run in its access log?
#
# A kind cluster with Cilium; Forgejo (sqlite) in "forge", labelled like the
# operator's forge pods; a gitea-runner in "agents" with the config.yaml and
# job egress policy the operator renders for an agent Runner (copied below
# from runnerConfigYAML and agentCiliumPolicy); agentgateway as in
# docs/gitea/agents.md in "ai", in front of a stub Anthropic API that logs
# the credentials it gets. The job writes what it saw into an issue on the
# forge, so the result is what the job could do, not what the API reports.
#
# Needs Docker, kind, kubectl, helm, curl and jq. FORGEJO_IMAGE, RUNNER_IMAGE,
# AGW_IMAGE, CILIUM_VERSION and NODE_IMAGE pick other releases; DNS_REJECT=nameError
# changes what Cilium answers refused names; KEEP=1 leaves
# the cluster.
#
# Usage: hack/spikes/agentgateway.sh
set -euo pipefail

CLUSTER=${CLUSTER:-spike-gateway}
KIND=${KIND:-kind}
FORGEJO_IMAGE=${FORGEJO_IMAGE:-codeberg.org/forgejo/forgejo:17.0.5-rootless}
RUNNER_IMAGE=${RUNNER_IMAGE:-gitea/runner:6.1.0}
AGW_IMAGE=${AGW_IMAGE:-cr.agentgateway.dev/agentgateway:v1.8.1}
CILIUM_VERSION=${CILIUM_VERSION:-1.20.5}
# What Cilium answers a name its DNS rules refuse: refused, its default, or
# nameError, which lets musl carry on down the search list.
DNS_REJECT=${DNS_REJECT:-refused}
JOB_IMAGE=spike-agent-job:1
PORT=${PORT:-3902}
URL=http://localhost:$PORT
OUT=${OUT:-$PWD/results-agentgateway.txt}
ADMIN=root:spike-admin-pw-1
FORGE_URL=http://git.forge.svc.cluster.local:3000
KEY=sk-ant-spike-provider-key
PF=
WORK=$(mktemp -d)

k() { kubectl --context "kind-$CLUSTER" "$@"; }
cleanup() {
	[ -z "$PF" ] || kill "$PF" 2>/dev/null || true
	rm -rf "$WORK"
	[ -n "${KEEP:-}" ] || $KIND delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
}
trap cleanup EXIT
log() { printf '\n== %s\n' "$*" | tee -a "$OUT"; }
api() { # api METHOD path [json]
	local m=$1 p=$2
	shift 2
	curl -sS -u "$ADMIN" -X "$m" -H 'Content-Type: application/json' ${1:+-d "$1"} "$URL/api/v1$p"
}
put_file() { # put_file repo path file: commit a file to main, which pushes
	api POST "/repos/$1/contents/$2" "$(jq -n --arg c "$(base64 -w0 "$3")" '{content:$c,branch:"main",message:"spike"}')" >/dev/null
}
# results title: wait for the job's issue, print its body.
results() {
	local _ body
	for _ in $(seq 1 300); do
		body=$(api GET "/repos/acme/app/issues?state=all&type=issues&q=$1" | jq -r --arg t "$1" '.[] | select(.title==$t) | .body')
		[ -n "$body" ] && { printf '%s\n' "$body"; return 0; }
		sleep 2
	done
	echo "(no results: the job didn't report)"
}
# job_pod: wait for a job pod of the runner and print its labels and spec.
job_pod() {
	local _ pod
	for _ in $(seq 1 300); do
		pod=$(k -n agents get pods -l app.kubernetes.io/managed-by=gitea-runner -o name 2>/dev/null | head -1)
		[ -n "$pod" ] && break
		sleep 1
	done
	[ -n "$pod" ] || { echo "  no job pod"; return; }
	k -n agents get "$pod" -o json | jq -c '{labels:.metadata.labels, activeDeadlineSeconds:.spec.activeDeadlineSeconds,
		automountServiceAccountToken:.spec.automountServiceAccountToken, enableServiceLinks:.spec.enableServiceLinks,
		jobEnv:([.spec.containers[]|select(.name=="job")|.env[]?|select(.name|test("GATEWAY|KEY|TOKEN"))|.name])}'
}

: >"$OUT"
log "forgejo $FORGEJO_IMAGE, runner $RUNNER_IMAGE, agentgateway $AGW_IMAGE, cilium $CILIUM_VERSION (DNS reject: $DNS_REJECT)"

# The cluster, with Cilium and nothing else enforcing policy.
$KIND delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
$KIND create cluster --name "$CLUSTER" ${NODE_IMAGE:+--image "$NODE_IMAGE"} --config - <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
EOF
helm upgrade --install cilium cilium --repo https://helm.cilium.io --version "$CILIUM_VERSION" \
	--kube-context "kind-$CLUSTER" -n kube-system --set ipam.mode=kubernetes --set operator.replicas=1 \
	--set image.pullPolicy=IfNotPresent --set dnsProxy.dnsRejectResponseCode="$DNS_REJECT" \
	--wait --timeout 10m >/dev/null
k -n kube-system rollout status ds/cilium --timeout 5m >/dev/null

# The job image: bash, curl and jq, which the agent job uses, and nothing
# pulled at run time, since the job can't reach a registry.
docker build -q -t $JOB_IMAGE - >/dev/null <<'EOF'
FROM alpine:3.22
RUN apk add --no-cache bash curl jq
EOF
$KIND load docker-image $JOB_IMAGE --name "$CLUSTER" >/dev/null

for ns in forge agents ai; do k create namespace $ns >/dev/null; done

# Forgejo, labelled as the operator labels a forge named "git", with its
# ports named http and ssh, which the job policy allows by name.
k apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: git, namespace: forge}
spec:
  selector: {matchLabels: {app.kubernetes.io/instance: git}}
  template:
    metadata:
      labels:
        app.kubernetes.io/name: gitea
        app.kubernetes.io/instance: git
        app.kubernetes.io/component: deployment
        app.kubernetes.io/part-of: gitea
    spec:
      containers:
      - name: forgejo
        image: $FORGEJO_IMAGE
        env:
        - {name: FORGEJO__security__INSTALL_LOCK, value: "true"}
        - {name: FORGEJO__database__DB_TYPE, value: sqlite3}
        - {name: FORGEJO__server__ROOT_URL, value: "$FORGE_URL/"}
        - {name: FORGEJO__server__HTTP_PORT, value: "3000"}
        - {name: FORGEJO__server__DISABLE_SSH, value: "true"}
        - {name: FORGEJO__actions__ENABLED, value: "true"}
        - {name: FORGEJO__service__DISABLE_REGISTRATION, value: "true"}
        ports:
        - {name: http, containerPort: 3000}
        - {name: ssh, containerPort: 2222}
        readinessProbe: {httpGet: {path: /api/healthz, port: http}}
---
apiVersion: v1
kind: Service
metadata: {name: git, namespace: forge}
spec:
  selector: {app.kubernetes.io/instance: git}
  ports: [{name: http, port: 3000, targetPort: http}]
EOF
k -n forge rollout status deploy/git --timeout 5m >/dev/null
k -n forge port-forward svc/git $PORT:3000 >/dev/null 2>&1 &
PF=$!
for _ in $(seq 1 60); do curl -fsS "$URL/api/v1/version" >/dev/null 2>&1 && break; sleep 1; done
log "version: $(curl -sS "$URL/api/v1/version")"
k -n forge exec deploy/git -- forgejo admin user create --admin --username root --password "${ADMIN#*:}" \
	--email root@spike.invalid --must-change-password=false >/dev/null
api POST /orgs '{"username":"acme","visibility":"public"}' >/dev/null
api POST /orgs/acme/repos '{"name":"app","auto_init":true,"default_branch":"main"}' >/dev/null
api PATCH /repos/acme/app '{"has_actions":true}' >/dev/null
TOKEN=$(k -n forge exec deploy/git -- forgejo actions generate-runner-token | tr -d '\r\n')

# The stub provider, which answers the Messages API and logs the
# credentials each request carries, and the gateway in front of it: the
# recipe in docs/gitea/agents.md, plus baseUrl to point it at the stub.
k -n ai create secret generic anthropic --from-literal=ANTHROPIC_API_KEY=$KEY >/dev/null
k -n ai create configmap upstream --from-literal=stub.py='
import http.server, json, sys
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        self.rfile.read(int(self.headers.get("content-length") or 0))
        print(json.dumps({"path": self.path, "x-api-key": self.headers.get("x-api-key"),
            "authorization": self.headers.get("authorization")}), flush=True)
        b = json.dumps({"id": "msg_spike", "type": "message", "role": "assistant", "model": "claude-spike",
            "content": [{"type": "text", "text": "hi"}], "stop_reason": "end_turn", "stop_sequence": None,
            "usage": {"input_tokens": 1, "output_tokens": 1}}).encode()
        self.send_response(200); self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(b))); self.end_headers(); self.wfile.write(b)
    do_GET = do_POST
http.server.HTTPServer(("", 8080), H).serve_forever()' >/dev/null
gateway_config() { # gateway_config [extra llm yaml]: the docs recipe, plus $1
	k -n ai create configmap agentgateway --dry-run=client -o yaml --from-file=config.yaml=/dev/stdin <<EOF | k apply -f - >/dev/null
$2
llm:
  models:
  - name: "claude-*"
    provider: anthropic
    params:
      apiKey: "\$ANTHROPIC_API_KEY"
      baseUrl: http://upstream.ai.svc.cluster.local:8080
$1
EOF
}
gateway_config "" ""
k apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: upstream, namespace: ai}
spec:
  selector: {matchLabels: {app: upstream}}
  template:
    metadata: {labels: {app: upstream}}
    spec:
      containers:
      - name: stub
        image: python:3.13-alpine
        command: [python3, /stub/stub.py]
        volumeMounts: [{name: stub, mountPath: /stub}]
      volumes: [{name: stub, configMap: {name: upstream}}]
---
apiVersion: v1
kind: Service
metadata: {name: upstream, namespace: ai}
spec:
  selector: {app: upstream}
  ports: [{port: 8080}]
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agentgateway
  namespace: ai
spec:
  selector:
    matchLabels: {app: model-gateway}
  template:
    metadata:
      labels: {app: model-gateway}
    spec:
      containers:
      - name: agentgateway
        image: $AGW_IMAGE
        args: ["-f", "/config/config.yaml"]
        envFrom:
        - secretRef: {name: anthropic}
        ports:
        - containerPort: 4000
        volumeMounts:
        - {name: config, mountPath: /config}
      volumes:
      - name: config
        configMap: {name: agentgateway}
---
apiVersion: v1
kind: Service
metadata:
  name: agentgateway
  namespace: ai
spec:
  selector: {app: model-gateway}
  ports:
  - port: 4000
EOF
k -n ai rollout status deploy/upstream --timeout 5m >/dev/null
k -n ai rollout status deploy/agentgateway --timeout 5m >/dev/null

# The job pods' egress policy, as agentCiliumPolicy renders it for Runner
# agents/agents with modelGateway agentgateway.ai:4000 on Forge forge/git,
# before the runner starts (the operator's ordering).
k apply -f - >/dev/null <<'EOF'
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: agents-jobs
  namespace: agents
spec:
  egress:
  - toEndpoints:
    - matchLabels:
        k8s:io.kubernetes.pod.namespace: kube-system
        k8s:k8s-app: kube-dns
    toPorts:
    - ports:
      - port: "53"
        protocol: ANY
      rules:
        dns:
        - matchPattern: '*.cluster.local'
        - matchPattern: '*.*.cluster.local'
        - matchPattern: '*.*.*.cluster.local'
        - matchPattern: '*.*.*.*.cluster.local'
        - matchPattern: '*.*.*.*.*.cluster.local'
        - matchPattern: '*.*.*.*.*.*.cluster.local'
        - matchName: git.example.com
  - toEndpoints:
    - matchExpressions:
      - key: hyperspike.io/role
        operator: NotIn
        values:
        - runner
      matchLabels:
        app.kubernetes.io/component: deployment
        app.kubernetes.io/instance: git
        app.kubernetes.io/name: gitea
        app.kubernetes.io/part-of: gitea
        k8s:io.kubernetes.pod.namespace: forge
    toPorts:
    - ports:
      - port: http
        protocol: TCP
      - port: ssh
        protocol: TCP
  - toEndpoints:
    - matchLabels:
        app: model-gateway
        k8s:io.kubernetes.pod.namespace: ai
    toPorts:
    - ports:
      - port: "4000"
        protocol: TCP
  - toEndpoints:
    - matchLabels:
        app.kubernetes.io/component: deployment
        app.kubernetes.io/instance: agents
        app.kubernetes.io/name: gitea
        app.kubernetes.io/part-of: gitea
    toPorts:
    - ports:
      - port: "8088"
        protocol: TCP
  - toFQDNs:
    - matchName: git.example.com
    toPorts:
    - ports:
      - port: "443"
        protocol: TCP
  endpointSelector:
    matchLabels:
      hyperspike.io/runner: agents
      hyperspike.io/runner-job: "true"
EOF

# The runner: gitea-runner alone, with the job pod Role, as
# kubernetesRunnerPod runs it, and the config.yaml runnerConfigYAML writes.
k -n agents create secret generic runner --from-literal=token="$TOKEN" >/dev/null
k -n agents create configmap agents-config --from-file=config.yaml=/dev/stdin >/dev/null <<EOF
cache:
  port: 8088
kubernetes:
  pod_template:
    metadata:
      labels:
        hyperspike.io/instance: git
        hyperspike.io/instance-namespace: forge
        hyperspike.io/role: runner
        hyperspike.io/runner: agents
        hyperspike.io/runner-job: "true"
    spec:
      activeDeadlineSeconds: 1800
      automountServiceAccountToken: false
      containers:
      - env:
        - name: MODEL_GATEWAY_URL
          value: http://agentgateway.ai.svc:4000
        name: job
      enableServiceLinks: false
runner:
  labels:
  - agent:kubernetes://$JOB_IMAGE
  shutdown_timeout: 1h0m0s
  timeout: 29m0s
EOF
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: ServiceAccount
metadata: {name: agents, namespace: agents}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: agents-jobs, namespace: agents}
rules:
- {apiGroups: [""], resources: [pods], verbs: [create, get, list, delete]}
- {apiGroups: [""], resources: [pods/exec], verbs: [create, get]}
- {apiGroups: [""], resources: [pods/log], verbs: [get]}
- {apiGroups: [""], resources: [secrets], verbs: [create, delete]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: agents-jobs, namespace: agents}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: agents-jobs}
subjects: [{kind: ServiceAccount, name: agents, namespace: agents}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: agents, namespace: agents}
spec:
  selector: {matchLabels: {app.kubernetes.io/instance: agents}}
  template:
    metadata:
      labels:
        app.kubernetes.io/name: gitea
        app.kubernetes.io/instance: agents
        app.kubernetes.io/component: deployment
        app.kubernetes.io/part-of: gitea
    spec:
      serviceAccountName: agents
      securityContext: {runAsUser: 1000, runAsGroup: 1000, fsGroup: 1000, runAsNonRoot: true}
      containers:
      - name: runner
        image: $RUNNER_IMAGE
        env:
        - {name: HOME, value: /data}
        - {name: GITEA_INSTANCE_URL, value: "$FORGE_URL"}
        - {name: GITEA_RUNNER_NAME, value: agents}
        - {name: GITEA_RUNNER_REGISTRATION_TOKEN, valueFrom: {secretKeyRef: {name: runner, key: token}}}
        - {name: CONFIG_FILE, value: /etc/runner/config.yaml}
        workingDir: /data
        volumeMounts:
        - {name: data, mountPath: /data}
        - {name: tmp, mountPath: /tmp}
        - {name: config, mountPath: /etc/runner}
      volumes:
      - {name: data, emptyDir: {}}
      - {name: tmp, emptyDir: {}}
      - {name: config, configMap: {name: agents-config}}
EOF
k -n agents rollout status deploy/agents --timeout 5m >/dev/null
for _ in $(seq 1 60); do
	k -n agents logs deploy/agents 2>/dev/null | grep -qi 'declare\|started' && break
	sleep 2
done
log "runner: $(k -n agents logs deploy/agents 2>&1 | tail -3 | tr '\n' ' ')"

# The probe the job runs. Each line is name=value; a reach is the HTTP
# status, 000 for no connection.
cat >$WORK/probe.sh <<'EOF'
set -u
out=/tmp/results
r() { echo "$1=$2" | tee -a $out; }
reach() { curl -s -o /dev/null -m 8 -w '%{http_code}' "$@" || true; }
jwt_claims() { local p; p=$(printf %s "$1" | cut -d. -f2 | tr '_-' '/+'); while [ $((${#p} % 4)) -ne 0 ]; do p="$p="; done; printf %s "$p" | base64 -d 2>/dev/null; }
msg='{"model":"claude-spike","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}'
gw() { reach -X POST -H 'content-type: application/json' -H 'anthropic-version: 2023-06-01' "$@" -d "$msg" "${MODEL_GATEWAY_URL:-http://agentgateway.ai.svc:4000}/v1/messages"; }

# A name resolves unless curl says it can't (exit 6). The image is
# Alpine's, and musl stops at the first search domain Cilium refuses, so
# the forge is also tried by its absolute name, with a trailing dot, which
# skips the search list; the rest of the probe uses that one.
resolves() { curl -s -o /dev/null -m 8 "http://$1:1/"; [ $? -eq 6 ] && echo no-answer || echo resolves; }
host=$(printf %s "$GITHUB_SERVER_URL" | sed -E 's#^[a-z]+://([^:/]+).*#\1#')
FORGE=$(printf %s "$GITHUB_SERVER_URL" | sed -E "s#^([a-z]+://)([^:/]+)#\1\2.#")
FORGE=${FORGE%/}

r resolv.conf-search "$(grep ^search /etc/resolv.conf | cut -d' ' -f2- )"
r MODEL_GATEWAY_URL "${MODEL_GATEWAY_URL:-unset}"
r key-like-env "$(env | grep -iE 'api_key|anthropic|sk-ant' | cut -d= -f1 | tr '\n' ' ')"
r gateway-no-credential "$(gw)"
r forge-by-name "$(reach "$GITHUB_SERVER_URL/api/v1/version")"
r forge-absolute "$(reach "$FORGE/api/v1/version")"
r upstream-direct "$(reach http://upstream.ai.svc.cluster.local.:8080/)"
r gateway-other-port "$(reach http://agentgateway.ai.svc.cluster.local.:15000/)"
r kube-api "$(reach -k https://kubernetes.default.svc.cluster.local./version)"
r example.com "$(reach https://example.com/)"
r 1.1.1.1 "$(reach -k https://1.1.1.1/)"
r dns-example.com "$(resolves example.com.)"
r dns-forge-by-name "$(resolves "$host")"
r dns-forge-absolute "$(resolves "$host.")"
r dns-upstream-absolute "$(resolves upstream.ai.svc.cluster.local.)"
r ACTIONS_ID_TOKEN_REQUEST_URL "${ACTIONS_ID_TOKEN_REQUEST_URL:-unset}"
r ACTIONS_ID_TOKEN_REQUEST_TOKEN "${ACTIONS_ID_TOKEN_REQUEST_TOKEN:+set}"
r ACTIONS_RUNTIME_TOKEN "${ACTIONS_RUNTIME_TOKEN:+set}"
r runtime-token-scp "$(jwt_claims "${ACTIONS_RUNTIME_TOKEN:-}" | jq -r .scp 2>/dev/null)"
# Forgejo's ID token URL, built from what the job has: Forgejo gives the
# same token as ACTIONS_RUNTIME_TOKEN when the job may have an ID token.
url="$FORGE/api/actions/_apis/pipelines/workflows/${GITHUB_RUN_ID}/idtoken?audience=agentgateway"
resp=$(curl -s -m 10 -H "Authorization: Bearer ${ACTIONS_RUNTIME_TOKEN:-}" "$url" || true)
idt=$(printf %s "$resp" | jq -r '.value // empty' 2>/dev/null || true)
r idtoken "$([ -n "$idt" ] && echo obtained || echo "failed: $(printf %s "$resp" | head -c 200)")"
if [ -n "$idt" ]; then
	r idtoken-claims "$(jwt_claims "$idt" | jq -c '{iss,aud,sub,repository,repository_owner,run_id,run_attempt,workflow,workflow_ref,ref,event_name,actor}')"
	r gateway-with-idtoken "$(gw -H "Authorization: Bearer $idt")"
fi
r gateway-forged-token "$(gw -H 'Authorization: Bearer eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiJ4In0.c2ln')"
curl -s -m 10 -X POST -H "Authorization: token $TOKEN" -H 'Content-Type: application/json' \
	"$FORGE/api/v1/repos/$GITHUB_REPOSITORY/issues" \
	-d "$(jq -n --arg t "$TITLE" --rawfile b $out '{title:$t,body:$b}')" >/dev/null
sleep 20
EOF
workflow() { # workflow title: the agent workflow, running the probe
	cat <<EOF
name: $1
on: [push]
jobs:
  probe:
    runs-on: agent
    # Forgejo's switch for an ID token; it ignores permissions: id-token.
    enable-openid-connect: true
    steps:
    - env:
        TOKEN: \${{ github.token }}
        TITLE: $1
      shell: bash
      run: |
$(sed 's/^/        /' $WORK/probe.sh)
EOF
}

run() { # run title: push the workflow, report the job pod and the results
	log "$1"
	workflow "$1" >$WORK/wf.yml
	put_file acme/app ".forgejo/workflows/$1.yml" $WORK/wf.yml
	echo "job pod: $(job_pod)" | tee -a "$OUT"
	results "$1" | sed 's/^/  /' | tee -a "$OUT"
	echo "upstream saw:" | tee -a "$OUT"
	k -n ai logs deploy/upstream --since=5m 2>/dev/null | grep '^{' | sed 's/^/  /' | tee -a "$OUT"
	echo "gateway access log:" | tee -a "$OUT"
	k -n ai logs deploy/agentgateway --since=5m 2>/dev/null | grep -i 'request\|jwt\|repository' | tail -8 | sed 's/^/  /' | tee -a "$OUT"
}

run plain
api DELETE /repos/acme/app/contents/.forgejo/workflows/plain.yml "$(api GET /repos/acme/app/contents/.forgejo/workflows/plain.yml | jq '{sha,branch:"main",message:"spike"}')" >/dev/null || true

# Question 4: the gateway validates Forgejo's ID tokens against its JWKS,
# lets requests without one through (as before), and logs claims.
gateway_config "  policies:
    jwtAuth:
      mode: optional
      issuer: $FORGE_URL/api/actions
      audiences: [agentgateway]
      jwks:
        url: $FORGE_URL/api/actions/.well-known/keys" "frontendPolicies:
  accessLog:
    add:
      forge.repository: jwt.repository
      forge.run_id: jwt.run_id
      forge.workflow_ref: jwt.workflow_ref
      forge.sub: jwt.sub"
k -n ai rollout restart deploy/agentgateway >/dev/null
k -n ai rollout status deploy/agentgateway --timeout 5m >/dev/null
sleep 5
run oidc
