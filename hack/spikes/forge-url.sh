#!/usr/bin/env bash
# Phase 0 spike (#857), results in docs/design/software-factory-agent-runners.md
# ("The forge's URL from a job"): without Cilium, does the agent Runner's
# egress NetworkPolicy let a job pod reach the forge at its ROOT_URL, the
# ingress host?
#
# The policy has the shape agentEgressRules writes for a Forge with an
# ingress: cluster DNS, plus every pod in the ingress-nginx namespace (what
# ingressPeers returns for class nginx), with no port. A job connects to the
# address the host resolves to, not to a pod, so the rule only matches if the
# node rewrites that address to the controller's pod before the CNI checks the
# policy.
#
# A two-node kind cluster, kube-proxy in MODE and a NetworkPolicy CNI (Calico,
# or kindnet's own), with:
#   - ingress-nginx on the worker, behind a MetalLB LoadBalancer, with
#     hostPort 443 as minikube's ingress addon has, and an Ingress for
#     forge.spike.test in front of agnhost
#   - "cloud-lb", a socat container outside the cluster forwarding 443 to the
#     worker's NodePort, standing in for a cloud load balancer, and a second
#     LoadBalancer Service whose status the script sets to its address with
#     ipMode VIP, with ipMode Proxy, and to a host name only (AWS's ELB)
#   - curl pods on both nodes, which try each path with no policy, with the
#     operator's policy, with the policy less its ingress rule (control), and
#     with the operator's policy plus the cloud LB's and the worker's
#     addresses as agent.egress.cidrs would add them
#
# Needs Docker, kind >= 0.27 (KIND to pick the binary), kubectl, curl.
# K8S_IMAGE picks the node image; KEEP=1 leaves the cluster running.
#
# Usage: hack/spikes/forge-url.sh [iptables|ipvs|nftables] [calico|kindnet]
set -euo pipefail

MODE=${1:-iptables}
CNI=${2:-calico}
case $MODE in iptables | ipvs | nftables) ;; *) echo "unknown kube-proxy mode $MODE" >&2; exit 2 ;; esac
case $CNI in calico | kindnet) ;; *) echo "unknown CNI $CNI" >&2; exit 2 ;; esac
KIND=${KIND:-kind}
K8S_IMAGE=${K8S_IMAGE:-kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5}
CALICO_VERSION=${CALICO_VERSION:-v3.33.1}
METALLB_VERSION=${METALLB_VERSION:-v0.16.2}
INGRESS_NGINX_VERSION=${INGRESS_NGINX_VERSION:-controller-v1.15.1}
NAME=spike-forge-url-$MODE-$CNI
NET=spike-forge-url
SUBNET=172.30.0.0/16
POOL=172.30.255.200-172.30.255.220
CLOUD_LB_IP=172.30.255.10
HOST=forge.spike.test
OUT=${OUT:-$PWD/results-forge-url-$MODE-$CNI.txt}
CTX=kind-$NAME
k() { kubectl --context "$CTX" "$@"; }

cleanup() {
	"$KIND" delete cluster --name "$NAME" >/dev/null 2>&1 || true
	docker rm -f "$NAME-cloud-lb" >/dev/null 2>&1 || true
}
cleanup
[ -n "${KEEP:-}" ] || trap cleanup EXIT
: >"$OUT"
log() { printf '\n== %s\n' "$*" | tee -a "$OUT"; }

docker network inspect $NET >/dev/null 2>&1 || docker network create --subnet $SUBNET $NET >/dev/null

log "cluster $NAME: kube-proxy $MODE, $CNI"
disable_cni=false
[ "$CNI" = calico ] && disable_cni=true
KIND_EXPERIMENTAL_DOCKER_NETWORK=$NET "$KIND" create cluster --name "$NAME" --image "$K8S_IMAGE" --wait 0s --config - <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: $disable_cni
  kubeProxyMode: $MODE
  podSubnet: 192.168.0.0/16
nodes:
- role: control-plane
- role: worker
EOF
CP=$NAME-control-plane
WORKER=$NAME-worker
until [ "$(k get nodes -o name 2>/dev/null | wc -l)" -eq 2 ]; do sleep 2; done
k taint nodes "$CP" node-role.kubernetes.io/control-plane- >/dev/null
if [ "$CNI" = calico ]; then
	k apply -f "https://raw.githubusercontent.com/projectcalico/calico/$CALICO_VERSION/manifests/calico.yaml" >/dev/null
	k -n kube-system rollout status ds/calico-node --timeout=300s
fi
k wait --for=condition=Ready nodes --all --timeout=300s
WORKER_IP=$(k get node "$WORKER" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')

log "MetalLB $METALLB_VERSION, pool $POOL"
k apply -f "https://raw.githubusercontent.com/metallb/metallb/$METALLB_VERSION/config/manifests/metallb-native.yaml" >/dev/null
k -n metallb-system rollout status deploy/controller --timeout=300s
until k apply -f - >/dev/null 2>&1 <<EOF; do sleep 3; done
apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata: {name: spike, namespace: metallb-system}
spec: {addresses: ["$POOL"]}
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata: {name: spike, namespace: metallb-system}
EOF

log "ingress-nginx $INGRESS_NGINX_VERSION on $WORKER, hostPort 443"
k apply -f "https://raw.githubusercontent.com/kubernetes/ingress-nginx/$INGRESS_NGINX_VERSION/deploy/static/provider/cloud/deploy.yaml" >/dev/null
k -n ingress-nginx patch deploy ingress-nginx-controller --type json -p "[
 {\"op\":\"add\",\"path\":\"/spec/template/spec/nodeSelector/kubernetes.io~1hostname\",\"value\":\"$WORKER\"},
 {\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/ports/1/hostPort\",\"value\":443}]" >/dev/null
k -n ingress-nginx rollout status deploy/ingress-nginx-controller --timeout=300s
until LB_IP=$(k -n ingress-nginx get svc ingress-nginx-controller -o jsonpath='{.status.loadBalancer.ingress[0].ip}') && [ -n "$LB_IP" ]; do sleep 2; done
NODE_PORT=$(k -n ingress-nginx get svc ingress-nginx-controller -o jsonpath='{.spec.ports[?(@.name=="https")].nodePort}')

# The cloud load balancer: outside the cluster, it forwards to a NodePort, as
# an AWS NLB or ELB in instance mode does. MetalLB ignores the Service of
# another class, so its status is the script's to set.
docker run -d --name "$NAME-cloud-lb" --network $NET --ip $CLOUD_LB_IP alpine/socat:latest \
	TCP-LISTEN:443,fork,reuseaddr "TCP:$WORKER_IP:$NODE_PORT" >/dev/null
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Service
metadata: {name: cloud-lb, namespace: ingress-nginx}
spec:
  type: LoadBalancer
  loadBalancerClass: spike.test/cloud
  selector: {app.kubernetes.io/component: controller, app.kubernetes.io/instance: ingress-nginx, app.kubernetes.io/name: ingress-nginx}
  ports: [{name: https, port: 443, targetPort: https}]
EOF
cloud_status() {
	k -n ingress-nginx patch svc cloud-lb --subresource=status --type merge -p "{\"status\":{\"loadBalancer\":{\"ingress\":[$1]}}}" >/dev/null
	sleep 5 # kube-proxy's sync
}

log "a forge stand-in behind an Ingress for $HOST"
k create namespace forge >/dev/null
k create namespace jobs >/dev/null
# Until ingress-nginx's admission webhook answers.
until k apply -f - >/dev/null 2>&1 <<EOF; do sleep 3; done
apiVersion: apps/v1
kind: Deployment
metadata: {name: forge, namespace: forge}
spec:
  selector: {matchLabels: {app: forge}}
  template:
    metadata: {labels: {app: forge}}
    spec:
      containers:
      - name: forge
        image: registry.k8s.io/e2e-test-images/agnhost:2.53
        args: [netexec, --http-port=3000]
        ports: [{name: http, containerPort: 3000}]
---
apiVersion: v1
kind: Service
metadata: {name: forge, namespace: forge}
spec:
  selector: {app: forge}
  ports: [{name: http, port: 3000, targetPort: http}]
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata: {name: forge, namespace: forge}
spec:
  ingressClassName: nginx
  rules:
  - host: $HOST
    http:
      paths: [{path: /, pathType: Prefix, backend: {service: {name: forge, port: {name: http}}}}]
EOF
for node in "$CP" "$WORKER"; do
	k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: job-${node##*-}
  namespace: jobs
  labels: {hyperspike.io/runner: agents, hyperspike.io/runner-job: "true", hyperspike.io/role: runner}
spec:
  nodeName: $node
  containers:
  - name: job
    image: curlimages/curl:latest
    command: [sleep, infinity]
EOF
done
k -n forge rollout status deploy/forge --timeout=300s
k -n jobs wait --for=condition=Ready pod --all --timeout=300s

# policy rules: the agent Runner's job policy with the given egress rules.
policy() {
	k apply -f - >/dev/null <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: agents-jobs, namespace: jobs}
spec:
  podSelector: {matchLabels: {hyperspike.io/runner: agents, hyperspike.io/runner-job: "true"}}
  policyTypes: [Egress]
  egress:
  - to:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: kube-system}}
      podSelector: {matchLabels: {k8s-app: kube-dns}}
    ports: [{protocol: UDP, port: 53}, {protocol: TCP, port: 53}]
$1
EOF
	sleep 5
}
INGRESS_RULE='  - to:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: ingress-nginx}}'

# try pod ip port: ok when the pod gets the forge's answer for $HOST at ip,
# blocked when it gets no answer, else the HTTP status it got.
try() {
	local code
	code=$(k -n jobs exec "$1" -- curl -sk -m 4 -o /dev/null -w '%{http_code}' --resolve "$HOST:$3:$2" "https://$HOST:$3/hostname" 2>/dev/null) || true
	case $code in 200) echo ok ;; 000 | "") echo blocked ;; *) echo "http-$code" ;; esac
}

# Until ingress-nginx serves the Ingress, through its ClusterIP.
CLUSTER_IP=$(k -n ingress-nginx get svc ingress-nginx-controller -o jsonpath='{.spec.clusterIP}')
for _ in $(seq 1 60); do
	[ "$(try job-worker "$CLUSTER_IP" 443)" = ok ] && break
	sleep 2
done

declare -A RESULT
CASES="metallb-vip cloud-vip cloud-proxy cloud-hostname hostport-same-node hostport-other-node nodeport-same-node nodeport-other-node"
run() { # run label
	local c pod ip port
	for c in $CASES; do
		case $c in
		metallb-vip) ip=$LB_IP port=443 ;;
		cloud-vip) cloud_status "{\"ip\":\"$CLOUD_LB_IP\",\"ipMode\":\"VIP\"}"; ip=$CLOUD_LB_IP port=443 ;;
		cloud-proxy) cloud_status "{\"ip\":\"$CLOUD_LB_IP\",\"ipMode\":\"Proxy\"}"; ip=$CLOUD_LB_IP port=443 ;;
		cloud-hostname) cloud_status "{\"hostname\":\"lb.spike.test\"}"; ip=$CLOUD_LB_IP port=443 ;;
		hostport-*) ip=$WORKER_IP port=443 ;;
		nodeport-*) ip=$WORKER_IP port=$NODE_PORT ;;
		esac
		# The controller runs on the worker.
		case $c in
		*-same-node) pods=job-worker ;;
		*-other-node) pods=job-plane ;;
		*) pods="job-plane job-worker" ;;
		esac
		for pod in $pods; do
			RESULT[$1,$c,$pod]=$(try "$pod" "$ip" "$port")
		done
	done
}

log "no policy"
run none
log "the operator's policy: DNS and the ingress-nginx namespace"
policy "$INGRESS_RULE"
run operator
log "control: DNS only"
policy ""
run control
log "the operator's policy and cidrs: $CLOUD_LB_IP/32, $WORKER_IP/32"
policy "$INGRESS_RULE
  - to:
    - ipBlock: {cidr: $CLOUD_LB_IP/32}
    - ipBlock: {cidr: $WORKER_IP/32}"
run cidrs

log "results: kube-proxy $MODE, $CNI; LB $LB_IP, cloud LB $CLOUD_LB_IP, worker $WORKER_IP:$NODE_PORT"
{
	printf '%-22s %-11s %-8s %-9s %-8s %-8s\n' case pod none operator control cidrs
	for c in $CASES; do
		for pod in job-plane job-worker; do
			[ -n "${RESULT[none,$c,$pod]:-}" ] || continue
			printf '%-22s %-11s %-8s %-9s %-8s %-8s\n' "$c" "$pod" "${RESULT[none,$c,$pod]}" "${RESULT[operator,$c,$pod]}" "${RESULT[control,$c,$pod]}" "${RESULT[cidrs,$c,$pod]}"
		done
	done
} | tee -a "$OUT"
