# Bot protection

Public forges get crawled by AI and other scrapers that fetch every
commit, blame and diff page, and each of those pages costs the forge CPU
and database time. `spec.botProtection.anubis` puts
[Anubis](https://anubis.techaro.lol), a proof-of-work challenge proxy, in
front of the forge's web UI. A browser solves a small challenge once and
gets a cookie. Scrapers that won't run the challenge never reach the forge.

```yaml
apiVersion: hyperspike.io/v1
kind: Forge
metadata:
  name: git
spec:
  ingress:
    host: git.example.com
  botProtection:
    anubis:
      enabled: true
```

The operator runs Anubis as its own Deployment, Service and NetworkPolicy,
all named `<name>-anubis`, next to the forge:

```text
client ─▶ Ingress / HTTPRoute ─▶ <name>-anubis ─▶ <name> (the forge)
runners, Woodpecker, MCP server, operator ─────▶ <name>
```

Anubis forwards each request that passes to the forge's Service, keeping the
Host and the forwarding headers the ingress controller or Gateway set. Only
the Ingress or HTTPRoute goes through Anubis. Runners, Woodpecker, the
[MCP server](mcp.md) and the operator call the forge's Service directly, and
SSH doesn't go through Anubis either.

The Ingress or HTTPRoute moves to Anubis once one of its pods is available,
so turning it on doesn't take the forge offline. The Forge's `AnubisReady`
condition shows this: `Deploying` while traffic still goes straight to the
forge, `Available` once it goes through Anubis. Turning it off sends traffic
back to the forge before Anubis's objects are deleted.

## What gets challenged

The operator's policy starts with rules that let through, without a
challenge, the routes used by clients that can't run a challenge's
JavaScript:

| Rule | Paths |
|------|-------|
| `forge-git-smart-http` | `/<owner>/<repo>/info/refs`, `git-upload-pack`, `git-receive-pack`: clone, fetch and push over HTTP |
| `forge-git-lfs` | `/<owner>/<repo>/info/lfs/...` |
| `forge-api` | `/api/...`: the REST API, the package registries, Actions runners and Woodpecker |
| `forge-container-registry` | `/v2/...` |
| `forge-oauth2` | `/login/oauth/access_token`, `userinfo`, `keys`, `introspect` and `/.well-known/openid-configuration`, which OAuth2 and OpenID clients call |
| `forge-oauth2-callback` | `/user/oauth2/<source>/callback`, where an identity provider sends users back |
| Anubis's `go-get` and `gitea-rss-feeds` | `?go-get=1` from Go, and `.rss` and `.atom` feeds |

After those come [Anubis's default rules](https://github.com/TecharoHQ/anubis/blob/main/data/meta/default-config.yaml).
They deny known bad crawlers and AI scrapers, let well-behaved search
engines and `/.well-known`, `/favicon.ico` and `/robots.txt` through, and
challenge clients that look like a browser. A request matching no rule is
let through, so `curl` and other clients that don't claim to be a browser
reach the web UI without a challenge.

Webhooks go out from the forge, so Anubis doesn't affect them. `/metrics`
and the health checks are served on the forge's own pod, where Prometheus
and the kubelet reach it directly.

## Your own policy

`policyFrom` replaces the operator's policy with one from a ConfigMap in the
Forge's namespace. Its key defaults to `botPolicy.yaml`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: anubis-policy
data:
  botPolicy.yaml: |
    bots:
      # The forge's routes from the table above.
      - import: /etc/anubis/policy/forge.yaml
      - name: block-amazonbot
        user_agent_regex: Amazonbot
        action: DENY
      - import: (data)/meta/default-config.yaml
---
apiVersion: hyperspike.io/v1
kind: Forge
metadata:
  name: git
spec:
  botProtection:
    anubis:
      enabled: true
      policyFrom:
        name: anubis-policy
```

Anubis applies the first rule that allows, denies or challenges a request,
so keep the forge's rules first: without them git, the API and the
registries get challenged. The policy format is described in
[Anubis's docs](https://anubis.techaro.lol/docs/admin/policies), and
`(data)/...` imports name the snippets built into the Anubis image. How hard
the challenges are is set in the policy's `thresholds` and in each rule's
`challenge.difficulty`. Anubis no longer reads a difficulty from its
environment.

Editing the ConfigMap rolls Anubis's pods, since Anubis reads its policy
when it starts. If the ConfigMap or its key is missing, `AnubisReady` says
`PolicyNotFound`. Pods that are already running keep serving with the
policy they loaded.

## Replicas

Anubis keeps the challenges it hands out in its store. The default store is
the pod's memory, so a challenge answered on a different pod fails. More
than one replica therefore needs `policyFrom` with a store the pods share,
such as Valkey; the API server refuses `replicas` above 1 without
`policyFrom`:

```yaml
    bots:
      - import: /etc/anubis/policy/forge.yaml
      - import: (data)/meta/default-config.yaml
    store:
      backend: valkey
      parameters:
        url: redis://anubis-valkey:6379/0
```

The signing key, in the Secret `<name>-anubis-key`, is generated once and
shared by every replica. Its cookies stay valid when pods restart or roll.

## robots.txt

`/robots.txt` is the forge's own by default. To serve your own, mount one at
the forge's `custom/public/robots.txt` with
[`extraVolumes` and `extraVolumeMounts`](pods.md):

```yaml
spec:
  extraVolumes:
  - name: robots
    configMap:
      name: robots
  extraVolumeMounts:
  - name: robots
    mountPath: /data/gitea/custom/public/robots.txt
    subPath: robots.txt
```

`serveRobotsTxt: true` has Anubis answer `/robots.txt` with its own file
instead. That file disallows a long list of AI crawlers and then everything
for every user agent, search engines included.

## TLS

With [`spec.tls`](exposing.md#tls-inside-the-cluster), Anubis's Service
serves HTTPS on port 443, as the forge's does. Anubis can't serve TLS
itself, so anvil's TLS proxy terminates it in the same pod, using a
certificate from `spec.certIssuer` for `<name>-anubis.<namespace>.svc` in
the Secret `<name>-anubis-tls`. The proxy passes requests through unchanged.
Anubis calls the forge over HTTPS and verifies its certificate against the
issuer's CA. With `spec.gateway`, the BackendTLSPolicy moves to Anubis's
Service along with the HTTPRoute.

## NetworkPolicy

With [`spec.networkPolicy`](security.md#networkpolicies) enabled, the
policy `<name>-anubis` admits `ingressFrom` to Anubis, and the forge's HTTP
port admits Anubis. Once the Ingress or HTTPRoute sends traffic to Anubis,
the forge's HTTP port no longer admits `ingressFrom`, so nothing outside
the cluster gets around the challenge. While the Ingress or HTTPRoute
moves between the forge and Anubis, in either direction, `ingressFrom`
reaches both, so a reconcile that stops partway doesn't cut the forge off. Anubis's egress isn't
restricted, so a store or DNSBL lookup named in a `policyFrom` policy still
works.

With the [WAF](waf.md#deployment) in `Deployment` placement, the WAF sits
in front of Anubis: the Ingress or HTTPRoute targets the WAF, and Anubis
admits only the WAF's pods. Turning bot protection off keeps Anubis until
the WAF's pods forward to the forge instead.

Anubis works out the client's address from `X-Real-IP`, which ingress-nginx
sets, or else from `X-Forwarded-For`. It drops private addresses from the
right of `X-Forwarded-For`. Behind a CDN, see Anubis's notes on
[client IP headers](https://anubis.techaro.lol/docs/admin/caveats-xff).

## Options

| Field | Default | |
|-------|---------|-|
| `enabled` | | Runs Anubis; `false` deletes its objects |
| `image` | `ghcr.io/techarohq/anubis:v1.29.0` | |
| `replicas` | `1` | Above 1 needs `policyFrom` with a shared store |
| `resources` | | The Anubis container's requests and limits |
| `policyFrom` | the operator's policy | `name` and `key` (`botPolicy.yaml`) of a ConfigMap |
| `serveRobotsTxt` | `false` | Anubis answers `/robots.txt` with its own, disallowing every crawler |
