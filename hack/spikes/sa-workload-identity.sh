#!/usr/bin/env bash
# Phase 0 spike (#857), results in docs/design/software-factory-workload-identity.md: does a Forgejo Authorized
# Integration accept a projected ServiceAccount token, with the cluster's own ServiceAccount issuer, pinned to
# sub=system:serviceaccount:<ns>:<sa>? This is the local (kind) pass; EKS and GKE are not covered.
#
# A kind cluster runs Forgejo in namespace forge, and a client pod (curl and git) in namespace agents, where the
# ServiceAccounts triage and other live. Forgejo gets a bot with two repositories: api (listed in the integration) and
# other (public, unlisted). The script walks through what the cluster's issuer needs before Forgejo accepts it,
# changing one thing at a time, then calls the API and git with ServiceAccount tokens. Each check prints the result it
# got next to the one it expects.
#
# Needs Docker, kind (v0.2x or later) and kubectl. FORGEJO_IMAGE picks another release, KIND another kind binary and
# NODE_IMAGE another Kubernetes; EXPIRY=1 also waits for a 10-minute token to expire (about 11 minutes); KEEP=1 leaves
# the cluster running.
#
# Usage: hack/spikes/sa-workload-identity.sh
set -euo pipefail

FORGEJO_IMAGE=${FORGEJO_IMAGE:-codeberg.org/forgejo/forgejo:17.0.5-rootless}
KIND=${KIND:-kind}
CLUSTER=${CLUSTER:-spike-sa-issuer}
NODE=$CLUSTER-control-plane
BOT=bot:spike-bot-pw-1
FORGE=http://forgejo.forge.svc:3000
FAILED=0

k() { kubectl --context kind-$CLUSTER "$@"; }
cleanup() { "$KIND" delete cluster --name $CLUSTER >/dev/null 2>&1 || true; }
cleanup
[ -n "${KEEP:-}" ] || trap cleanup EXIT

# check NAME WANT GOT
check() {
	if [ "$2" = "$3" ]; then echo "ok    $1: $3"; else echo "FAIL  $1: want $2, got $3"; FAILED=1; fi
}
# grepcheck NAME PATTERN TEXT: ok when TEXT matches PATTERN.
grepcheck() {
	if grep -q -- "$2" <<<"$3"; then echo "ok    $1: $2"; else echo "FAIL  $1: want $2, got $3"; FAILED=1; fi
}
client() { k exec -n agents client -- "$@"; }
code() { client curl -s -o /dev/null -w '%{http_code}' "$@"; }
api() { client curl -s -u "$BOT" -H 'Content-Type: application/json' "$@"; }
forgejo() { k exec -n forge deploy/forgejo -- forgejo "$@"; }
# issue TOKEN [REPO] opens an issue with the token and prints the status. Anonymous requests get 401 here, so a 201
# means the token itself was accepted.
issue() {
	code -H "Authorization: Bearer $1" -H 'Content-Type: application/json' -d '{"title":"sa"}' \
		"$FORGE/api/v1/repos/bot/${2:-api}/issues"
}
# token SA [kubectl create token flags...] prints a ServiceAccount token from the TokenRequest API, which is what the
# kubelet asks for when it fills a projected serviceAccountToken volume.
token() { local sa=$1; shift; k create token -n agents "$sa" "$@"; }
# claim TOKEN NAME prints one claim of a JWT.
claim() {
	python3 -c 'import sys,json,base64;p=sys.argv[1].split(".")[1];print(json.loads(base64.urlsafe_b64decode(p+"="*(-len(p)%4)))[sys.argv[2]])' "$1" "$2"
}
# set_env VAR=VALUE... restarts Forgejo with its environment changed (VAR- removes one), keeping its data.
set_env() {
	[ $# = 0 ] || k set env -n forge deploy/forgejo "$@" >/dev/null
	k rollout status -n forge deploy/forgejo --timeout=180s >/dev/null
	for _ in $(seq 60); do [ "$(code $FORGE/api/v1/version 2>/dev/null)" = 200 ] && return; sleep 2; done
	echo "Forgejo didn't start" >&2
	exit 1
}
# create_integration NAME SUB prints the integration's generated audience, or the CLI's error.
create_integration() {
	{ forgejo admin user create-authorized-integration -u bot --name "$1" --issuer "$ISSUER" --claim-eq "sub=$2" \
		--scope write:repository --scope write:issue --repo bot/api 2>&1 || true; } |
		python3 -c 'import sys,json
s=sys.stdin.read()
try: print(json.loads(s[s.index("{"):])["audience"])
except Exception: print([l for l in s.strip().splitlines() if "command terminated" not in l][-1])'
}

echo "== cluster"
"$KIND" create cluster --name $CLUSTER ${NODE_IMAGE:+--image "$NODE_IMAGE"} --wait 180s >/dev/null 2>&1
k version | tail -1 | sed 's/^/      /'
DISCOVERY=$(k get --raw /.well-known/openid-configuration)
ISSUER=$(python3 -c 'import sys,json;print(json.loads(sys.argv[1])["issuer"])' "$DISCOVERY")
ISSUER_HOST=${ISSUER#https://}
echo "      discovery: $DISCOVERY"

k create namespace forge >/dev/null
k create namespace agents >/dev/null
k create serviceaccount -n agents triage >/dev/null
k create serviceaccount -n agents other >/dev/null
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: forgejo, namespace: forge}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Gi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: forgejo, namespace: forge}
spec:
  strategy: {type: Recreate}
  selector: {matchLabels: {app: forgejo}}
  template:
    metadata: {labels: {app: forgejo}}
    spec:
      automountServiceAccountToken: false
      securityContext: {fsGroup: 1000}
      containers:
      - name: forgejo
        image: $FORGEJO_IMAGE
        env:
        - {name: FORGEJO__security__INSTALL_LOCK, value: "true"}
        - {name: FORGEJO__database__DB_TYPE, value: sqlite3}
        - {name: FORGEJO__server__ROOT_URL, value: $FORGE/}
        volumeMounts:
        - {name: data, mountPath: /var/lib/gitea}
        # The cluster CA, as every namespace has it. Forgejo trusts it only once SSL_CERT_DIR names this directory.
        - {name: kube-ca, mountPath: /kube-ca}
      volumes:
      - {name: data, persistentVolumeClaim: {claimName: forgejo}}
      - {name: kube-ca, configMap: {name: kube-root-ca.crt}}
---
apiVersion: v1
kind: Service
metadata: {name: forgejo, namespace: forge}
spec:
  selector: {app: forgejo}
  ports: [{port: 3000}]
---
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: agents}
spec:
  automountServiceAccountToken: false
  containers:
  - name: client
    image: alpine:3
    command: [sh, -c, "apk add -q --no-cache curl git && touch /ready && sleep infinity"]
EOF
k wait -n agents pod/client --for=condition=Ready --timeout=180s >/dev/null
for _ in $(seq 60); do client test -f /ready 2>/dev/null && break; sleep 2; done
k rollout status -n forge deploy/forgejo --timeout=180s >/dev/null
for _ in $(seq 60); do [ "$(code $FORGE/api/v1/version 2>/dev/null)" = 200 ] && break; sleep 2; done

forgejo admin user create --username bot --email bot@example.test --password "${BOT#*:}" \
	--must-change-password=false >/dev/null
api -d '{"name":"api"}' $FORGE/api/v1/user/repos >/dev/null
api -d '{"name":"other"}' $FORGE/api/v1/user/repos >/dev/null

echo "== what the issuer needs"
out=$(create_integration probe system:serviceaccount:agents:triage)
grepcheck "defaults: issuer on a private address" "ALLOWED_DOMAINS" "$out"
set_env FORGEJO__authorized_integration__ALLOWED_DOMAINS="$ISSUER_HOST"
out=$(create_integration probe system:serviceaccount:agents:triage)
grepcheck "ALLOWED_DOMAINS only: the API server's CA" "unknown authority" "$out"
# SSL_CERT_DIR adds the cluster CA to the system roots rather than replacing them, as SSL_CERT_FILE would, so public
# issuers and every other https connection Forgejo makes keep working.
set_env SSL_CERT_DIR=/etc/ssl/certs:/kube-ca
out=$(create_integration probe system:serviceaccount:agents:triage)
# kubeadm binds system:service-account-issuer-discovery to system:serviceaccounts only, and Forgejo fetches anonymously.
grepcheck "anonymous discovery: kubeadm's default RBAC" "403 Forbidden" "$out"
k create clusterrolebinding spike-oidc-anonymous --clusterrole=system:service-account-issuer-discovery \
	--group=system:unauthenticated >/dev/null
out=$(create_integration probe system:serviceaccount:agents:triage)
grepcheck "jwks_uri on the API server's address, not the issuer's host" "jwks_uri host mismatch" "$out"
# --service-account-jwks-uri changes only what discovery advertises; the API server serves the keys on every host.
docker exec $NODE sed -i \
	"s|- --service-account-issuer=|- --service-account-jwks-uri=$ISSUER/openid/v1/jwks\n    - --service-account-issuer=|" \
	/etc/kubernetes/manifests/kube-apiserver.yaml
for _ in $(seq 90); do
	k get --raw /.well-known/openid-configuration 2>/dev/null | grep -q "\"jwks_uri\":\"$ISSUER/" && break
	sleep 2
done
echo "      discovery: $(k get --raw /.well-known/openid-configuration)"
# Forgejo caches the discovery document it fetched for the last probe, with the old jwks_uri, for CACHE_TTL (10m).
k rollout restart -n forge deploy/forgejo >/dev/null
set_env
AUD=$(create_integration triage system:serviceaccount:agents:triage)
OTHER_AUD=$(create_integration someone-else system:serviceaccount:agents:other)
echo "      audience generated by Forgejo: $AUD"
[[ $AUD == u:* ]] || { echo "FAIL  creating the integration: $AUD"; exit 1; }

echo "== calls with ServiceAccount tokens"
T=$(token triage --audience "$AUD")
check "no token" 401 "$(code -H 'Content-Type: application/json' -d '{"title":"sa"}' $FORGE/api/v1/repos/bot/api/issues)"
check "issue on a listed repo" 201 "$(issue "$T")"
check "ServiceAccount doesn't match the rule" 401 "$(issue "$(token other --audience "$AUD")")"
check "another integration's audience" 401 "$(issue "$(token triage --audience "$OTHER_AUD")")"
check "the API server's audience (the default)" 401 "$(issue "$(token triage)")"
check "two audiences" 401 "$(issue "$(token triage --audience "$AUD" --audience extra)")"

echo "== a pod with a projected token"
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: triage, namespace: agents}
spec:
  serviceAccountName: triage
  automountServiceAccountToken: false
  containers:
  - name: triage
    image: alpine:3
    command: [sh, -c, "apk add -q --no-cache curl git && touch /ready && sleep infinity"]
    volumeMounts: [{name: forge-token, mountPath: /var/run/forge, readOnly: true}]
  volumes:
  - name: forge-token
    projected:
      sources:
      - serviceAccountToken: {audience: "$AUD", expirationSeconds: 600, path: token}
EOF
k wait -n agents pod/triage --for=condition=Ready --timeout=180s >/dev/null
for _ in $(seq 60); do k exec -n agents triage -- test -f /ready 2>/dev/null && break; sleep 2; done
P=$(k exec -n agents triage -- cat /var/run/forge/token)
echo "      projected token: sub $(claim "$P" sub), aud $(claim "$P" aud), lifetime $(($(claim "$P" exp) - $(claim "$P" iat)))s"
check "issue from the pod" 201 "$(k exec -n agents triage -- sh -c \
	"curl -s -o /dev/null -w '%{http_code}' -H \"Authorization: Bearer \$(cat /var/run/forge/token)\" \
	-H 'Content-Type: application/json' -d '{\"title\":\"pod\"}' $FORGE/api/v1/repos/bot/api/issues")"
for repo in api other; do
	got=$(k exec -n agents triage -- sh -c "rm -rf /w && git init -q /w && cd /w &&
		git -c user.name=b -c user.email=b@x commit -q --allow-empty -m m &&
		git push -q http://x:\$(cat /var/run/forge/token)@forgejo.forge.svc:3000/bot/$repo.git HEAD:main >/dev/null 2>&1 &&
		echo pushed || echo refused")
	want=$([ $repo = api ] && echo pushed || echo refused)
	check "git push over HTTP from the pod, token as password, $repo" $want "$got"
done

echo "== lifetime"
# The kubelet asks for 3607s when a pod doesn't say, and the API server may then issue a pod-bound token valid for a
# year (--service-account-extend-token-expiration). Forgejo would accept such a token for that long.
E=$(token triage --audience "$AUD" --duration 3607s --bound-object-kind Pod --bound-object-name triage)
echo "      3607s pod-bound token for the integration's audience: lifetime $(($(claim "$E" exp) - $(claim "$E" iat)))s"
# Forgejo checks the JWT offline against the cached JWKS, so revoking a bound token at the API server doesn't reach it.
B=$(token triage --audience "$AUD" --bound-object-kind Pod --bound-object-name triage)
k delete pod -n agents triage --wait >/dev/null
# A TokenReview leaves authenticated out when it's false.
review=$(k create -o jsonpath='{.status.authenticated}' -f - <<EOF
apiVersion: authentication.k8s.io/v1
kind: TokenReview
spec: {token: "$B", audiences: ["$AUD"]}
EOF
)
check "API server: token bound to the deleted pod" false "${review:-false}"
check "Forgejo: token bound to the deleted pod (not revoked)" 201 "$(issue "$B")"
if [ -n "${EXPIRY:-}" ]; then
	X=$(token triage --audience "$AUD" --duration 600s)
	check "10-minute token, fresh" 201 "$(issue "$X")"
	sleep 630
	check "10-minute token, expired" 401 "$(issue "$X")"
fi

exit $FAILED
