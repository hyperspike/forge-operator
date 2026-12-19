# Web application firewall

`spec.waf` puts [forge-waf](../../waf/README.md) in front of the forge's
HTTP port. forge-waf is a reverse proxy built on [Coraza](https://coraza.io)
and the [OWASP Core Rule Set](https://coreruleset.org) (CRS). It inspects
each request before the forge sees it, and it can block known attack
shapes, including rules you write for a forge CVE before you can upgrade.

```yaml
apiVersion: hyperspike.io/v1
kind: Forge
metadata:
  name: git
spec:
  ingress:
    host: git.example.com
  waf:
    enabled: true
    mode: Detect        # log what would be blocked; Block refuses it
    paranoiaLevel: 1
```

CRS on its own blocks normal use of a code forge. Code pasted into an issue
reads as SQL injection, and a clone of `.git/` reads as a leaked
repository. forge-waf ships an exclusion plugin tuned for Gitea and
Forgejo, and both forges are tested against it with real traffic in Block
mode:

- **Streamed without body inspection:** git over HTTP, LFS, the package
  registries and container registry, the Actions runner protocol and
  attachments. The request line and headers are still inspected.
- **Repository paths:** routes that show a repository's files can name
  `.git/`, `.gitignore` or `install.sh`.
- **Code and prose:** CRS's rules are taken off the text fields of issues,
  pull requests, comments, reviews, wiki pages, releases, commit messages,
  the web editor and Markdown previews. The rest of each request is still
  inspected.
- **Addresses the forge connects to:** migration, mirror and webhook URLs,
  and OAuth2 redirect URIs, aren't treated as remote file inclusion.

Each exclusion is commented in
[`forge-rule-exclusions-before.conf`](../../waf/rules/plugin/forge-rule-exclusions-before.conf).

## How it runs

`placement` chooses between two placements:

| | `Sidecar` (default) | `Deployment` |
|---|---|---|
| What goes through it | every HTTP client | external traffic only |
| Scales and rolls | with the forge's pod | on its own, 2 replicas by default |
| Changing image, resources or trustedProxies | rolls the forge | rolls only the WAF |
| Needs | nothing | `podCIDR` |

### Sidecar

`placement: Sidecar` runs the WAF as a container named `waf` in the
forge's pod:

```text
client ─▶ Ingress / HTTPRoute ─▶ <name> Service ─▶ forge-waf :3000 ─▶ forge 127.0.0.1:3001
runners, MCP server, Woodpecker, operator ──────▶ forge-waf :3000 ─▶ forge 127.0.0.1:3001
```

- The forge listens on `127.0.0.1:3001`, so nothing outside the pod reaches
  it except through the WAF. The WAF takes port 3000 and the `http` port
  name, so the Services, Ingress, HTTPRoute and NetworkPolicies don't
  change. `ROOT_URL` and clone URLs don't change either. The forge's git
  hooks call it on loopback directly, as does anvil's admin-password check.
- With `spec.tls`, the WAF terminates TLS with the forge's certificate,
  and the forge serves plain HTTP on loopback.
- Every HTTP client goes through the WAF: the ingress, runners, the MCP
  server, Woodpecker and the operator's own API calls.
- SSH isn't HTTP and doesn't go through it.
- The pod is ready once the WAF has loaded its rules and the forge answers
  `/api/healthz` through it. The forge container's liveness probe runs
  `curl` against the forge on loopback, so a WAF that's down makes the pod
  unready but doesn't restart the forge or cut SSH.

Turning the WAF on or off, or changing `image`, `resources` or
`trustedProxies`, rolls the forge's pod. `mode`, `paranoiaLevel`,
`inboundAnomalyThreshold` and `rulesFrom` don't: they're in the rules
ConfigMap, which the WAF reloads in place.

With [bot protection](bot-protection.md) on as well, Anubis is in front of
the forge's Service, and so in front of the sidecar:
`Ingress ─▶ <name>-anubis ─▶ <name> (forge-waf ─▶ forge)`.

### Deployment

`placement: Deployment` runs the WAF as its own Deployment, `<name>-waf`,
which the Ingress or HTTPRoute targets:

```yaml
  waf:
    enabled: true
    placement: Deployment
    replicas: 2
    podCIDR: 10.244.0.0/16
```

```text
client ─▶ Ingress / HTTPRoute ─▶ <name>-waf ─▶ <name>-anubis ─▶ <name> ─▶ forge :3000
runners, MCP server, Woodpecker, operator ──────────────────▶ <name> ─▶ forge :3000
```

- The WAF comes first, so a request it refuses never costs Anubis or the
  forge anything. Without bot protection it forwards to the forge's
  Service directly.
- While Anubis has no ready pod, as when it is starting or its node is
  drained, the WAF forwards to the forge's Service itself, and goes back
  to Anubis within two seconds of it answering. Nothing rolls, and
  `forge_waf_upstream_fallback` is 1 meanwhile.
- Only external traffic goes through it. In-cluster clients reach the
  forge's Service, as without a WAF. With
  [`spec.networkPolicy`](#networkpolicy), the ingress controller can reach
  only the WAF.
- The operator creates a Deployment, Service, PodDisruptionBudget
  (`maxUnavailable: 1`) and NetworkPolicy, all named `<name>-waf`. The pods
  spread across nodes. They run without a ServiceAccount token.
- With `spec.tls`, the WAF serves a certificate for `<name>-waf` from the
  forge's issuer, never the forge's own key, and verifies the next hop
  against the forge's CA. It reloads both when cert-manager renews them.
- The forge sees the WAF's address, not the client's, unless it trusts
  `X-Forwarded-For`. `podCIDR`, the cluster's pod CIDR, is what it trusts:
  the operator sets `REVERSE_PROXY_TRUSTED_PROXIES` to it and
  `REVERSE_PROXY_LIMIT` to 3, for the WAF, Anubis and the ingress
  controller. Kubernetes doesn't publish the pod CIDR portably, so you
  give it. A pod that reaches the forge directly can then choose the
  address the forge logs for it, but nothing more.
- The rules ConfigMap is the same as the sidecar's, mounted in each pod.
  `WAFReady` is `Loaded` once every ready pod runs the operator's rules.

### Changing placement

Changing `placement` brings the new placement up before taking the old one
down, so traffic stays inspected throughout:

- **Sidecar to Deployment:** the operator creates the Deployment. Once one
  of its pods is available, `status.waf.placement` becomes `Deployment`,
  the Ingress or HTTPRoute moves to `<name>-waf`, and the forge's pod rolls
  once, dropping the sidecar and trusting `podCIDR`.
- **Deployment to Sidecar:** the forge's pod rolls once to add the sidecar.
  Once it is ready, `status.waf.placement` becomes `Sidecar`, the route
  moves back to the forge or Anubis, and the operator deletes the
  Deployment.

The `Switched` event marks the moment the new placement takes over.
Turning bot protection off while the WAF runs as a Deployment keeps Anubis
until the WAF's pods have rolled to forward to the forge instead, and the
old pods have finished terminating.

## From Detect to Block

`mode: Detect`, the default, forwards everything and records what the rules
would have blocked. Turning the WAF on doesn't break a push. To roll it out:

1. Run `Detect` for a week of normal use.
2. Read the audit log (below) and `forge_waf_requests_total{action="detect"}`.
   Each `detect` is a request that Block mode would refuse.
3. For each false positive, add an exclusion (below), or tell us about it so
   the plugin gets it.
4. Switch to `mode: Block`. Blocked requests get a 403.

## The audit log

The WAF writes one JSON line to its stdout for each request a rule matched:

```sh
kubectl logs git-0 -c waf | jq 'select(.msg == "waf")'           # Sidecar
kubectl logs deploy/git-waf --all-pods | jq 'select(.msg == "waf")'  # Deployment
```

```json
{"msg":"waf","id":"…","action":"detect","client":"203.0.113.7","method":"POST",
 "path":"/api/v1/repos/alice/demo/topics","rules":[
  {"id":942100,"msg":"SQL Injection Attack Detected via libinjection","severity":"critical","matched":["ARGS:json.topics.0"]},
  {"id":949110,"msg":"Inbound Anomaly Score Exceeded (Total Score: 5)","severity":"unknown","matched":["TX:blocking_inbound_anomaly_score"]}]}
```

`action` is `detect` (would have been blocked), `block`, or `pass` (a rule
logged but the score stayed under the threshold). `matched` names the
variables that matched, never their values. The line has no query string
and no headers, because tokens can travel in either.

`client` is the connection's peer, normally the ingress controller. To log
and match on the real client, list the ingress controller's pods in
`trustedProxies`, and the WAF reads `X-Forwarded-For` from them:

```yaml
  waf:
    trustedProxies: ["10.244.0.0/16"]
```

The WAF sets `X-Real-IP`, which the forge and Anubis read before
`X-Forwarded-For`, to the client it found, replacing any it received, so a
client can't name its own even through an ingress controller that only
appends to `X-Forwarded-For`, as Envoy-based ones do. In Sidecar
placement, list the ingress controller (and Anubis's pods, with bot
protection) in `trustedProxies` for the forge to log the client.
Deployment placement trusts `podCIDR` already, where the ingress
controller's pods connect from. A controller on the host network connects
from a node's address; add the node CIDR to `trustedProxies` then.

## Writing an exclusion

Rules come from ConfigMap keys listed in `rulesFrom`. A `BeforeCRS` entry
loads before CRS, which is where exclusions go. An `AfterCRS` entry loads
after it, for rules of your own:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: waf-rules
data:
  exclusions.conf: |
    # Repository topics hold free text here.
    SecRule REQUEST_FILENAME "@rx ^/api/v1/repos/[^/]+/[^/]+/topics$" \
      "id:10001,phase:1,pass,nolog,\
      ctl:ruleRemoveTargetByTag=attack-sqli;ARGS:/^json\.topics\.\d+$/"
  cve.conf: |
    # A virtual patch: refuse a vulnerable route until the upgrade lands.
    SecRule REQUEST_FILENAME "@rx ^/[^/]+/[^/]+/vulnerable-route" \
      "id:10100,phase:1,deny,status:403,log,msg:'virtual patch for CVE-2026-0000'"
---
apiVersion: hyperspike.io/v1
kind: Forge
metadata:
  name: git
spec:
  waf:
    enabled: true
    rulesFrom:
    - {name: waf-rules, key: exclusions.conf, stage: BeforeCRS}
    - {name: waf-rules, key: cve.conf, stage: AfterCRS}
```

- Narrow an exclusion to a route and a field, as above. A `ctl:ruleRemoveById`
  without a route condition turns the rule off everywhere.
- Use rule IDs from 10000 to 99999, which CRS reserves for local rules.
  The plugin uses 9526000-9526999.
- To turn the forge plugin off entirely, add a `BeforeCRS` rule with
  `setvar:'tx.forge-rule-exclusions-plugin_enabled=0'`.

The operator compiles the whole rule set before writing it to the
ConfigMap `<name>-waf-rules`. A rule that doesn't compile, or a `rulesFrom`
ConfigMap or key that doesn't exist, leaves the ConfigMap as it was. The
WAF keeps running the rules it has, and `WAFReady` is False with reason
`InvalidRules` or `RulesSourceMissing`, quoting the error and the source
that caused it. A Forge whose first rule set is invalid runs CRS with the
forge plugin in Detect mode until the rules are fixed.

An edit reaches the WAF within about a minute: the kubelet updates the
mounted ConfigMap and the WAF reloads it without restarting.
`status.waf.rulesHash` is the rule set the operator wrote, and
`status.waf.loadedRulesHash` the one the WAF reports it runs. While they
differ, `WAFReady` is True with reason `Reloading`. The old rules still
protect the forge until the new ones arrive.

## Status

```sh
kubectl get forge git -o jsonpath='{.status.waf}{"\n"}{.status.conditions[?(@.type=="WAFReady")]}'
```

| `WAFReady` reason | Status | |
|---|---|---|
| `Loaded` | True | The WAF runs the rules the operator wrote |
| `Reloading` | True | A change is on its way to the WAF |
| `InvalidRules` | False | A rule doesn't compile; the message names its ConfigMap and key |
| `RulesSourceMissing` | False | A `rulesFrom` ConfigMap or key doesn't exist |
| `RulesTooLarge` | False | The rule set is over the 1000 KiB a ConfigMap holds |
| `Unavailable` | False | No WAF container is ready, or one's admin port doesn't answer |

`status.waf.placement` is where the WAF serves now; while `placement`
changes, it stays the old one until the new one is available.

## Metrics

With `spec.prometheus`, the WAF's admin port is scraped through a
`waf-metrics` port: the Forge's ServiceMonitor scrapes the sidecar through
the metrics Service, and a ServiceMonitor `<name>-waf` scrapes the
Deployment's pods through the `<name>-waf` Service. Both carry the Forge's
labels:

| Metric | |
|---|---|
| `forge_waf_requests_total{action}` | `pass`, `detect`, `block` |
| `forge_waf_rule_matches_total{rule_id}` | logged matches per rule: which rules to look at first |
| `forge_waf_inspection_duration_seconds` | time spent inspecting a request |
| `forge_waf_rules_loaded{hash,crs_version}` | the rule set in use |
| `forge_waf_rules_reload_errors_total` | rule sets the WAF couldn't load |
| `forge_waf_upstream_fallback` | 1 while the Deployment forwards to the forge because Anubis has no ready pod |

## NetworkPolicy

With [`spec.networkPolicy`](security.md#networkpolicies), the WAF's admin
port admits the operator's namespace, which reads the loaded rule set from
it, and with `spec.prometheus` also `metricsFrom`.

- **Sidecar:** nothing changes on the HTTP port, which the WAF now serves.
- **Deployment:** the `<name>-waf` policy admits `ingressFrom` to the WAF,
  and lets the WAF reach only cluster DNS, Anubis and the forge. Anubis
  admits only the WAF, and the forge's HTTP port admits the WAF and Anubis
  but no longer `ingressFrom`, so nothing from outside goes around the WAF.
  While the route moves between placements, both are admitted.

## What it doesn't cover

- **SSH.** Use `prohibit_login`, keys and NetworkPolicies.
- **Rate limiting and crawlers.** The WAF has no memory across requests.
  [Bot protection](bot-protection.md) handles crawlers.
- **Responses.** CRS's response rules aren't loaded.
- **Bodies of streamed routes.** Git packs, LFS objects, packages and
  runner traffic are inspected by their request line and headers only.

## Options

| Field | Default | |
|-------|---------|-|
| `enabled` | | Runs the WAF; `false` removes it and rolls the pod |
| `placement` | `Sidecar` | `Sidecar`, a container in the forge's pod, or `Deployment`, its own pods in front of the forge for external traffic |
| `replicas` | `2` | Deployment only: the WAF's pods, 1 to 20 |
| `podCIDR` | | Deployment only, and required there: the cluster's pod CIDR, which the forge trusts for `X-Forwarded-For` |
| `mode` | `Detect` | `Detect` logs and counts, `Block` refuses with 403 |
| `paranoiaLevel` | `1` | CRS's paranoia level, 1 to 4. The plugin is tested at 1 and 2 |
| `inboundAnomalyThreshold` | `5` | The score that blocks; one critical match scores 5 |
| `rulesFrom` | | Up to 16 `{name, key, stage}`; `stage` is `BeforeCRS` or `AfterCRS` |
| `trustedProxies` | none; `podCIDR` in Deployment placement | Addresses or CIDRs whose `X-Forwarded-For` names the client |
| `image` | `ghcr.io/hyperspike/forge-waf:<operator version>` | |
| `resources` | | Each WAF container's requests and limits. Bodies up to 128 KiB are buffered in memory, larger ones up to 13 MiB in `/tmp`, which holds up to 1 GiB |
