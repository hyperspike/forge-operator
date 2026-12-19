#!/usr/bin/env bash
# Phase 0 spike (#857), results in docs/design/software-factory-workload-identity.md: does a Forgejo Authorized
# Integration accept a JWT-SVID from SPIRE's OIDC discovery provider, pinned to a SPIFFE ID?
#
# SPIRE server, agent (join token, unix workload attestor) and OIDC discovery provider serve the issuer
# https://oidc.spire.test over TLS from a throwaway CA. Forgejo gets a bot with three repositories: api (listed in the
# integration), other (public, unlisted) and secret (private, unlisted). JWT-SVIDs come from the agent's Workload API,
# as a pod's would. Each check prints the HTTP status it got next to the one it expects.
#
# Needs Docker, curl, openssl and python3. FORGEJO_IMAGE and SPIRE_VERSION pick other releases; ROTATION=1 also
# rotates SPIRE's JWT key and waits for Forgejo to accept the new one (about 10 minutes); KEEP=1 leaves the
# containers running.
#
# Usage: hack/spikes/spire-workload-identity.sh
set -euo pipefail

FORGEJO_IMAGE=${FORGEJO_IMAGE:-codeberg.org/forgejo/forgejo:17.0.4}
SPIRE_VERSION=${SPIRE_VERSION:-1.16.1}
P=spike-spire
PORT=${PORT:-3902}
URL=http://localhost:$PORT
BOT=bot:spike-bot-pw-1
ISSUER=https://oidc.spire.test
SPIFFE_ID=spiffe://example.org/ns/agents/sa/triage
WORK=
FAILED=0

cleanup() {
	docker rm -f $P-server $P-agent $P-oidc $P-forgejo >/dev/null 2>&1 || true
	docker volume rm $P-sock $P-agent $P-forgejo >/dev/null 2>&1 || true
	docker network rm $P >/dev/null 2>&1 || true
	[ -z "$WORK" ] || rm -rf "$WORK"
}
cleanup
WORK=$(mktemp -d)
[ -n "${KEEP:-}" ] || trap cleanup EXIT

# check NAME WANT GOT
check() {
	if [ "$2" = "$3" ]; then echo "ok    $1: $3"; else echo "FAIL  $1: want $2, got $3"; FAILED=1; fi
}
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
api() { curl -s -u "$BOT" -H 'Content-Type: application/json' "$@"; }
spire_server() { docker exec $P-server /opt/spire/bin/spire-server "$@" -socketPath /run/spire/server/api.sock; }
# svid AUDIENCE... prints a JWT-SVID from the agent's Workload API. It retries, because the agent briefly answers
# "no identity issued" while it switches keys, and an empty token would make every request anonymous.
svid() {
	local args=() t=
	for a in "$@"; do args+=(-audience "$a"); done
	for _ in $(seq 10); do
		t=$(docker exec $P-agent /opt/spire/bin/spire-agent api fetch jwt -socketPath /run/spire/agent/api.sock \
			"${args[@]}" 2>/dev/null | sed -n 2p | tr -d '\t') || true
		[ -n "$t" ] && { echo "$t"; return; }
		sleep 2
	done
	echo "no JWT-SVID from the agent" >&2
	exit 1
}
# issue TOKEN [REPO] opens an issue with the token and prints the status. Anonymous requests get 401 here, unlike
# reads of the public repositories, so a 201 means the token itself was accepted.
issue() {
	code -H "Authorization: Bearer $1" -H 'Content-Type: application/json' -d '{"title":"spire"}' \
		"$URL/api/v1/repos/bot/${2:-api}/issues"
}
# kid TOKEN prints the JWT's key ID. JWTs drop base64 padding, which base64 -d needs, so Python decodes the header.
kid() { python3 -c 'import sys,json,base64;h=sys.argv[1].split(".")[0];print(json.loads(base64.urlsafe_b64decode(h+"="*(-len(h)%4)))["kid"])' "$1"; }
forgejo() { docker exec -u git $P-forgejo forgejo "$@"; }

# Forgejo NAME [ENV...] starts Forgejo with extra environment, keeping its data.
start_forgejo() {
	docker rm -f $P-forgejo >/dev/null 2>&1 || true
	local env=()
	for e in "$@"; do env+=(-e "$e"); done
	docker run -d --name $P-forgejo --network $P --network-alias forgejo -p 127.0.0.1:$PORT:3000 \
		-v "$WORK/tls:/tls:ro" -v $P-forgejo:/data \
		-e FORGEJO__security__INSTALL_LOCK=true -e FORGEJO__database__DB_TYPE=sqlite3 \
		-e FORGEJO__server__ROOT_URL=http://forgejo:3000/ "${env[@]}" "$FORGEJO_IMAGE" >/dev/null
	for _ in $(seq 60); do curl -sf $URL/api/v1/version >/dev/null && return; sleep 1; done
	echo "Forgejo didn't start" >&2
	exit 1
}

# create_integration NAME SUB prints the integration's generated audience, or the CLI's error.
create_integration() {
	{ forgejo admin user create-authorized-integration -u bot --name "$1" --issuer $ISSUER --claim-eq "sub=$2" \
		--scope write:repository --scope write:issue --repo bot/api 2>&1 || true; } |
		python3 -c 'import sys,json
s=sys.stdin.read()
try: print(json.loads(s[s.index("{"):])["audience"])
except Exception: print(s.strip().splitlines()[-1])'
}

mkdir -p "$WORK"/{tls,server,oidc,agent}
(
	cd "$WORK/tls"
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -subj "/CN=spike CA" \
		-keyout ca.key -out ca.crt 2>/dev/null
	openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=oidc.spire.test" \
		-keyout oidc.key -out oidc.csr 2>/dev/null
	printf 'subjectAltName=DNS:oidc.spire.test\nextendedKeyUsage=serverAuth\n' >ext
	openssl x509 -req -in oidc.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 1 -extfile ext -out oidc.crt 2>/dev/null
	chmod 644 ./*.key
)
cat >"$WORK/server/server.conf" <<EOF
server {
  bind_address = "0.0.0.0"
  bind_port = "8081"
  socket_path = "/run/spire/server/api.sock"
  trust_domain = "example.org"
  data_dir = "/run/spire/data"
  jwt_issuer = "$ISSUER"
  default_jwt_svid_ttl = "5m"
}
plugins {
  DataStore "sql" { plugin_data { database_type = "sqlite3" connection_string = "/run/spire/data/datastore.sqlite3" } }
  KeyManager "memory" { plugin_data {} }
  NodeAttestor "join_token" { plugin_data {} }
}
EOF
cat >"$WORK/oidc/oidc.conf" <<EOF
domains = ["oidc.spire.test"]
jwt_issuer = "$ISSUER"
serving_cert_file { addr = ":443" cert_file_path = "/tls/oidc.crt" key_file_path = "/tls/oidc.key" }
server_api { address = "unix:///run/spire/server/api.sock" }
EOF
cat >"$WORK/agent/agent.conf" <<EOF
agent {
  data_dir = "/run/spire/agent-data"
  server_address = "spire-server"
  server_port = "8081"
  socket_path = "/run/spire/agent/api.sock"
  trust_domain = "example.org"
  insecure_bootstrap = true
}
plugins {
  NodeAttestor "join_token" { plugin_data {} }
  KeyManager "memory" { plugin_data {} }
  WorkloadAttestor "unix" { plugin_data {} }
}
EOF

docker network create $P >/dev/null
docker run -d --name $P-server --network $P --network-alias spire-server -v "$WORK/server:/conf:ro" \
	-v $P-sock:/run/spire/server ghcr.io/spiffe/spire-server:$SPIRE_VERSION -config /conf/server.conf >/dev/null
for _ in $(seq 30); do spire_server healthcheck >/dev/null 2>&1 && break; sleep 1; done
docker run -d --name $P-oidc --network $P --network-alias oidc.spire.test -v "$WORK/oidc:/conf:ro" \
	-v "$WORK/tls:/tls:ro" -v $P-sock:/run/spire/server \
	ghcr.io/spiffe/oidc-discovery-provider:$SPIRE_VERSION -config /conf/oidc.conf >/dev/null
TOKEN=$(spire_server token generate -spiffeID spiffe://example.org/node/spike | awk '{print $2}')
docker run -d --name $P-agent --network $P -v "$WORK/agent:/conf:ro" -v $P-agent:/run/spire/agent \
	ghcr.io/spiffe/spire-agent:$SPIRE_VERSION -config /conf/agent.conf -joinToken "$TOKEN" >/dev/null
# docker exec runs as root in the agent image, so the workload is uid 0.
spire_server entry create -parentID spiffe://example.org/node/spike -spiffeID $SPIFFE_ID -selector unix:uid:0 \
	-jwtSVIDTTL 300 >/dev/null
svid probe >/dev/null

echo "== issuer"
docker run --rm --network $P -v "$WORK/tls:/tls:ro" curlimages/curl -s --cacert /tls/ca.crt \
	$ISSUER/.well-known/openid-configuration | python3 -c 'import sys,json;d=json.load(sys.stdin)
print("      issuer", d["issuer"], "jwks_uri", d["jwks_uri"], "algs", d["id_token_signing_alg_values_supported"])'

echo "== creating the integration"
start_forgejo
forgejo admin user create --username bot --email bot@example.test --password "${BOT#*:}" \
	--must-change-password=false >/dev/null
api -d '{"name":"api"}' $URL/api/v1/user/repos >/dev/null
api -d '{"name":"other"}' $URL/api/v1/user/repos >/dev/null
api -d '{"name":"secret","private":true}' $URL/api/v1/user/repos >/dev/null

out=$(create_integration probe $SPIFFE_ID)
check "defaults: issuer on a private address" "refused (ALLOWED_DOMAINS)" \
	"$(grep -q ALLOWED_DOMAINS <<<"$out" && echo "refused (ALLOWED_DOMAINS)" || echo "$out")"
start_forgejo FORGEJO__authorized_integration__ALLOWED_DOMAINS=oidc.spire.test
out=$(create_integration probe $SPIFFE_ID)
check "ALLOWED_DOMAINS only: issuer's CA" "refused (unknown authority)" \
	"$(grep -q 'unknown authority' <<<"$out" && echo "refused (unknown authority)" || echo "$out")"
start_forgejo FORGEJO__authorized_integration__ALLOWED_DOMAINS=oidc.spire.test SSL_CERT_FILE=/tls/ca.crt
AUD=$(create_integration triage $SPIFFE_ID)
OTHER_AUD=$(create_integration someone-else spiffe://example.org/ns/agents/sa/other)
echo "      audience generated by Forgejo: $AUD"
[[ $AUD == u:* ]] || { echo "FAIL  creating the integration: $AUD"; exit 1; }

echo "== calls with a JWT-SVID"
T=$(svid "$AUD")
check "no token" 401 "$(code -H 'Content-Type: application/json' -d '{"title":"spire"}' $URL/api/v1/repos/bot/api/issues)"
# Forgejo fetches and caches the issuer's JWKS on the first JWT it verifies.
first_verify=$(date +%s)
check "issue on a listed repo" 201 "$(issue "$T")"
# Forgejo enforces the repository list on public repositories only for git, as for repo-limited tokens (#870).
check "issue on an unlisted public repo (not enforced)" 201 "$(issue "$T" other)"
check "issue on an unlisted private repo" 404 "$(issue "$T" secret)"
check "scope not granted (read:user)" 403 "$(code -H "Authorization: Bearer $T" $URL/api/v1/user)"
check "Authorization: token form" 201 \
	"$(code -H "Authorization: token $T" -H 'Content-Type: application/json' -d '{"title":"spire"}' $URL/api/v1/repos/bot/api/issues)"
check "SPIFFE ID doesn't match the rule" 401 "$(issue "$(svid "$OTHER_AUD")")"
check "two audiences" 401 "$(issue "$(svid "$AUD" extra)")"
check "the forge's URL as audience" 401 "$(issue "$(svid http://forgejo:3000/)")"
for repo in api other; do
	got=$(docker run --rm --network $P --entrypoint sh alpine/git -c "git init -q /w && cd /w &&
		git -c user.name=b -c user.email=b@x commit -q --allow-empty -m m &&
		git push -q http://x:$T@forgejo:3000/bot/$repo.git HEAD:main >/dev/null 2>&1 && echo pushed || echo refused")
	want=$([ $repo = api ] && echo pushed || echo refused)
	check "git push over HTTP, JWT as password, $repo" $want "$got"
done

if [ -n "${ROTATION:-}" ]; then
	echo "== JWT key rotation"
	# Forgejo caches the JWKS for [authorized_integration] CACHE_TTL (10m) and doesn't refetch on an unknown kid.
	id=$(spire_server localauthority jwt prepare | awk '/Authority ID/{print $NF; exit}')
	spire_server localauthority jwt activate -authorityID "$id" >/dev/null
	start=$(date +%s)
	for _ in $(seq 60); do T=$(svid "$AUD"); [ "$(kid "$T")" = "$id" ] && break; sleep 5; done
	[ "$(kid "$T")" = "$id" ] || { echo "FAIL  the agent never issued an SVID from the new key"; exit 1; }
	check "SVID from the new key, JWKS still cached" 401 "$(issue "$T")"
	got=
	for _ in $(seq 45); do
		T=$(svid "$AUD")
		got=$(issue "$T")
		[ "$got" = 201 ] && break
		sleep 20
	done
	check "SVID from the new key, after the cache expired" 201 "$got"
	now=$(date +%s)
	echo "      new key accepted $((now - start))s after it was activated, $((now - first_verify))s after the JWKS was cached"
fi

exit $FAILED
