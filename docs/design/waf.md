# Design: a Coraza web application firewall for the forge

Status: proposed ([#912](https://github.com/hyperspike/forge-operator/issues/912), [#913](https://github.com/hyperspike/forge-operator/issues/913), [#914](https://github.com/hyperspike/forge-operator/issues/914))

## Summary

`Forge.spec.waf` puts a web application firewall in front of the forge's HTTP port. It's a small Go reverse proxy built on [Coraza](https://coraza.io) with the OWASP Core Rule Set (CRS) embedded, published as its own image, `ghcr.io/hyperspike/forge-waf`. It runs in one of two placements:

- **`Sidecar`:** a container in the forge pod. Every HTTP request to the forge goes through it, whether from the ingress, a runner, the MCP server or the operator.
- **`Deployment`:** its own Deployment and Service, `<forge>-waf`, which the Ingress or HTTPRoute targets. External traffic goes through it and in-cluster clients go straight to the forge. It scales and rolls on its own, apart from the forge pod.

The operator ships exclusions tuned for a forge. Git, LFS, packages and the Actions runner protocol aren't inspected, and code in issues, comments and the web editor doesn't trip the SQL injection and XSS rules. That tuning is most of the work, and most of the value.

```yaml
apiVersion: hyperspike.io/v1
kind: Forge
spec:
  waf:
    placement: Sidecar        # or Deployment
    mode: Detect              # or Block
    paranoiaLevel: 1
```

## Background

- **Coraza** v3 is a pure-Go, ModSecurity-compatible (SecLang) engine, and an OWASP project. `github.com/corazawaf/coraza-coreruleset/v4` embeds CRS 4 with `go:embed`. A proxy built from both is a single `CGO_ENABLED=0` binary, which fits the image rules in `CLAUDE.md`: Go cross-compiles amd64 and arm64, and the Dockerfile only `COPY`s the binary.
- **No gateway-level alternative fits.** ingress-nginx, the usual ModSecurity host, was retired in March 2026. Coraza's proxy-wasm build for Envoy and Istio is barely maintained and slow. Cilium's Envoy has no WAF, and Gateway API has no WAF policy. A proxy the operator deploys works with any Ingress or Gateway.
- **Anvil already proxies.** `anvil/internal/tlsproxy` terminates TLS in front of a loopback-only server in the same pod (gitea-mcp), reloading the certificate when cert-manager renews it. The WAF reuses the pattern, though not the package: the WAF is its own module and image, so anvil's attack surface and release cadence stay separate.
- **CRS false positives are severe on a code forge** if it isn't tuned. Code pasted in an issue or comment reads as SQL injection, XSS or shell injection to CRS. Git smart HTTP and LFS bodies are binary and can be gigabytes. The runner protocol is connect-rpc over protobuf. CRS has application exclusion plugins for WordPress, Nextcloud and others, and none for Gitea or Forgejo.
- **Gitea trusts `X-Forwarded-For` only from `REVERSE_PROXY_TRUSTED_PROXIES`**, which defaults to loopback. A sidecar on loopback is trusted with no configuration.

## Goals

1. Virtual patching: block known-bad request shapes, including the CRS rule families and rules written for a specific Gitea or Forgejo CVE, before an upgrade lands.
2. No false positives on normal forge use at paranoia level 1 in `Block` mode. That means push, pull, clone, LFS, packages, Actions, the web editor, issues and comments with code, migrations and OAuth2 sign-in.
3. Both placements behind one spec, switchable on a running forge.
4. Rule changes, including the user's own exclusions, don't restart the forge.
5. Operators can see what matched and why, without reading pod logs.

## Non-goals

- SSH. It isn't HTTP. `prohibit_login`, keys and NetworkPolicy remain its controls.
- Rate limiting and bot or crawler defence. Coraza v3 has no persistent collections, so it can't count requests per client across requests. AI crawlers are the real load problem for public forges, and a proof-of-work challenge is the right tool for them. That's [Anubis](https://github.com/hyperspike/forge-operator/issues/799) (`spec.botProtection.anubis`), its own Deployment in front of the forge.
- Response inspection. CRS's response rules (data leakage) cost a body buffer on every page and add little for a forge, so they're off.
- Fronting the MCP server, anvil's metrics or other Services. Only the forge's HTTP port is covered. The forge's own `/metrics` is on that port, so in Sidecar placement Prometheus's scrapes pass through the WAF, and the plugin skips rules for it as for health checks.
- A WAF that isn't tied to a `Forge`. Placement `Deployment` is still one per forge.

## Design

### The image: `forge-waf`

A separate Go module at `waf/` with its own Makefile, `go.mod`, Dockerfile and `anvil-image.yaml`-style workflow. It depends on the root module through `replace`, as anvil does, only if it needs shared types. It should need none.

- **Proxy:** `net/http/httputil.ReverseProxy` to one upstream (`--upstream`). It listens on `--listen`, with TLS from `--tls-cert`/`--tls-key` (watched and reloaded), and on `--admin-listen` for `/healthz`, `/readyz` and `/metrics`.
- **Engine:** one Coraza WAF per rule set, held in an `atomic.Pointer`. Rules are files in `--rules-dir`, a mounted ConfigMap. When the directory changes, the proxy compiles a new WAF. If it compiles, it's swapped in. If not, the old one stays, the error is logged, and `forge_waf_rules_reload_errors_total` goes up. A bad edit never leaves the proxy without rules or down.
- **Streaming bypass.** Before Coraza sees a request, the proxy matches the path against the forge's streaming routes (below). Those requests get Coraza's phase 1 (headers and URI only): request-body access is off and the body streams through unbuffered. Other bodies are buffered up to `SecRequestBodyLimit` (default 13 MiB, CRS's default) and refused with 413 beyond it. The forge's own limits for attachments are set lower, or are the ones that apply to the excluded routes.
- **Audit log:** one JSON line per matched transaction on stdout, with the rule IDs, messages, matched variable names (not values, which can hold secrets), client IP, method and path. Tokens in `Authorization` and `?token=` are redacted before Coraza logs anything.
- **Metrics:** `forge_waf_requests_total{action="pass|detect|block"}`, `forge_waf_rule_matches_total{rule_id}` (bounded by the rule set), `forge_waf_inspection_duration_seconds`, `forge_waf_rules_loaded_timestamp`.
- **Image size:** distroless static, the binary, nothing else. CRS is inside the binary, so a CRS update is a `forge-waf` release. Dependabot watches `coraza-coreruleset`, so CRS security releases go out promptly.

### Rule layers

Loaded in order, following CRS's plugin layout:

1. `crs-setup.conf`, generated from the spec: paranoia level, inbound anomaly threshold, allowed methods (CRS's defaults plus `PUT`, `PATCH` and `DELETE`, which the API and LFS use), allowed content types (adding `application/x-git-upload-pack-request`, `application/x-git-receive-pack-request`, `application/vnd.git-lfs+json`, `application/proto`, `application/connect+proto`), and `SecRuleEngine` from `mode`.
2. **The forge exclusion plugin** (`forge-rule-exclusions-before.conf`), shipped in the image. It's written as a CRS plugin so that it could be contributed upstream to the CRS plugin registry.
3. The user's `rulesFrom` with `stage: BeforeCRS`, for exclusions by rule ID or tag.
4. CRS.
5. The user's `rulesFrom` with `stage: AfterCRS`, for extra rules such as CVE patches.

**Exclusions the plugin makes:**

| Traffic | Paths | Exclusion |
|---|---|---|
| Git smart HTTP | `/{owner}/{repo}(.git)?/(info/refs\|git-upload-pack\|git-receive-pack)` | body not read (streaming bypass) |
| LFS | `/{owner}/{repo}(.git)?/info/lfs/**` | batch JSON inspected, object `PUT`/`GET` bypassed |
| Packages and container registry | `/api/packages/**`, `/v2/**` | uploads bypassed, the rest inspected |
| Actions runners | `/api/actions/**` (connect-rpc), `/api/actions_pipeline/**`, artifact upload and download routes, `/twirp/**` | body not read |
| Code and prose | issue, PR, comment, review, wiki, release and commit-message fields (`content`, `body`, `message`, `title`, `content_text`) in the web forms and `/api/v1/repos/**` | `ruleRemoveTargetByTag` for `attack-sqli`, `attack-xss`, `attack-rce`, `attack-php`, `attack-injection-generic` on those fields only |
| File contents | `/api/v1/repos/*/*/contents/**`, web editor `/_edit/`, `/_new/`, `/_upload/`, diff patch apply | the same tags, on the content field |
| Markdown preview | `/markup`, `/api/v1/markdown`, `/api/v1/markup` | the same tags on `text` |
| Forge sign-in | `/user/login`, `/user/oauth2/*/callback` | none; inspected in full |
| Anubis challenge | `/.within.website/**`, only reaching the WAF in Deployment placement with Anubis on (see With Anubis) | none; inspected in full, and the false-positive corpus solves a challenge through the WAF |
| Health and metrics | `/api/healthz`, `/metrics` | rules skipped (probes, Prometheus; `/metrics` still needs the forge's bearer token) |

The exclusion is by field and rule tag, not by path, wherever the request also has fields that should still be checked. A `POST` to create an issue still has its `title` checked for protocol attacks and its query string checked by every rule.

The plugin has tests of its own (see Testing). Gitea and Forgejo routes differ in a few places (Forgejo's `/api/forgejo/v1`, quota routes), so the plugin covers both, and a route table test runs against both forges' route listings.

### Spec

```go
type WAFSpec struct {
    // placement is Sidecar or Deployment. Default Sidecar.
    Placement WAFPlacement
    // mode is Detect (log, don't block) or Block. Default Detect.
    Mode WAFMode
    // paranoiaLevel is CRS's paranoia level, 1 to 4. Default 1.
    ParanoiaLevel int32
    // inboundAnomalyThreshold is the score at which a request is blocked.
    // Default 5, CRS's default.
    InboundAnomalyThreshold int32
    // rulesFrom adds SecLang rules from ConfigMaps, before or after CRS.
    RulesFrom []WAFRulesSource // {configMapKeyRef, stage: BeforeCRS|AfterCRS}
    // trustedProxies are CIDRs whose X-Forwarded-For the WAF believes,
    // for the real client IP. Default: none in Deployment placement,
    // loopback in Sidecar.
    TrustedProxies []string
    // image, resources: as for anvil.
    Image     string
    Resources *corev1.ResourceRequirements
    // replicas applies to Deployment placement. Default 2.
    Replicas *int32
    // podCIDR is the cluster's pod CIDR, which the forge trusts for
    // X-Forwarded-For. Required with Deployment placement (see Client IP);
    // without it WAFReady is False with PodCIDRRequired.
    PodCIDR string
}
```

CEL: `replicas` only with `Deployment`, `paranoiaLevel` in 1..4, at most 16 `rulesFrom`.

**Detect is the default.** Turning on `waf` shouldn't break anyone's push. The guide says to run `Detect`, read `forge_waf_rule_matches_total` and the audit log for a week, add exclusions, then switch to `Block`. Changing `mode` is a rules reload, with no restart.

### Rules ConfigMap and validation

The operator builds one ConfigMap, `<forge>-waf-rules`, holding `crs-setup.conf` and each `rulesFrom` entry as a numbered file. The proxy reads it from a mounted volume, so changes reach it in the kubelet's sync period (about a minute) without any pod restarting. That ConfigMap **isn't** part of the forge pod's config hash.

The operator validates before it writes: it compiles the whole rule set with Coraza in-process, and on an error leaves the ConfigMap as it was. It reports `WAFReady=False, reason=InvalidRules` with the parser's message and the source ConfigMap. This makes the operator module depend on Coraza and CRS (pure Go, about 3 MB of embedded rules). The alternative is to rely on the proxy's keep-the-old-rules behaviour and report errors only in metrics. That would leave a user with a rule they believe is active and isn't, so validation in the operator is worth the dependency.

`rulesFrom` ConfigMaps are watched through `secret_refs.go`'s pattern, a predicate on a data hash, since the cache keeps ConfigMaps without data.

### Placement: Sidecar

- The forge's `[server] HTTP_ADDR` becomes `127.0.0.1`, so nothing outside the pod can reach the forge except through the WAF.
- The forge moves to `127.0.0.1:3001`. The `forge-waf` container takes port 3000 and the `http` port name, so the Services, Ingress, HTTPRoute and NetworkPolicy need no change, and its upstream is `http://127.0.0.1:3001`. `ROOT_URL` and clone URLs don't contain `HTTP_PORT`, so they stay the same. Anvil's sign-in check moves to `localhost:3001` with it, over plain HTTP even with `spec.tls` (`GITEA_TLS` off), or every check fails and anvil resets the admin on each pass.
- **With `spec.tls`**, the WAF terminates TLS with the forge's certificate, mounted as it is for the forge today, and the forge serves plain HTTP on loopback. That's the gitea-mcp arrangement.
- Probes move to the WAF's admin port: `/readyz` is ready when rules are loaded and the upstream's `/api/healthz` answers. The forge's own probe logic doesn't change.
- Turning the sidecar on or off, or changing its image or resources, rolls the forge pod (config hash). Rules and `mode` don't.
- Everything in the cluster goes through it: runners, the MCP server, the operator's API client, Woodpecker. The exclusion table covers their traffic. The operator's API client is one more reason to get the API exclusions right.

### Placement: Deployment

- A Deployment `<forge>-waf` (`replicas`, default 2, a PodDisruptionBudget with `maxUnavailable: 1`, spread across nodes) and a Service `<forge>-waf`, owned by the Forge. Pods are labelled with `roleLabel: waf` and the forge labels (`forgeLabels`).
- The Ingress backend or HTTPRoute `backendRefs` point at `<forge>-waf` instead of `<forge>`. The SSH TCPRoute is unchanged.
- The upstream is the next hop: Anubis's Service when `spec.botProtection.anubis` is on (see With Anubis), otherwise the forge Service, over HTTPS when `spec.tls` is set. The WAF verifies the upstream's certificate with the CA from `trustCertIssuer`, or the cert-manager Secret's `ca.crt`, as the Gateway's BackendTLSPolicy does.
- The WAF serves TLS itself only if `spec.tls` is set, with a certificate for the `<forge>-waf` Service from the same issuer, so the ingress-to-WAF hop is encrypted as the ingress-to-forge hop is today.
- **NetworkPolicy:**
  - The WAF pods' ingress comes from `ingressFrom` (the ingress controller or Gateway).
  - Their egress goes only to the next hop's pods: Anubis's, or the forge's.
  - In the next hop's policy, the WAF pods replace `ingressFrom` on the HTTP port. If they didn't, the ingress could still go around the WAF.
  - In-cluster clients (runners, MCP, Woodpecker, the operator) keep their existing rules and reach the forge directly. The guide says so plainly: Deployment covers external traffic only.
- **Client IP.** The forge sees the WAF pods' IPs. It reads `REVERSE_PROXY_TRUSTED_PROXIES` only at start, and pod IPs change, so listing the WAF pods isn't possible. Instead, with `placement: Deployment` the forge trusts the cluster's pod CIDR, from `spec.waf.podCIDR`. That field is required for this placement, because the operator can't discover the CIDR portably. The cost: in-cluster clients that reach the forge directly, such as a runner's job pods, could set `X-Forwarded-For` and spoof the IP the forge logs for them. They can't bypass anything with it, and the guide says so. Today an ingress controller is in the same position, and the forge trusts its `X-Forwarded-For` only if the user configures that.
- **Why choose it:** the WAF's memory for body buffering doesn't share the forge pod's limits, it scales with traffic, a WAF image upgrade doesn't restart the forge, and a forge with `replicas > 1` gets one shared WAF tier instead of one per pod.

**Switching placement** on a running forge: the operator creates the new placement, then repoints the Ingress or HTTPRoute, then removes the old. Moving from Sidecar to Deployment rolls the forge pod once, to drop the sidecar and restore `HTTP_ADDR`. Expect a short window where requests take either path.

### With Anubis

With `spec.botProtection.anubis` on as well ([#799](https://github.com/hyperspike/forge-operator/issues/799)), the WAF comes first wherever the operator has the choice:

```text
Deployment:  Ingress / HTTPRoute ─▶ <forge>-waf ─▶ <forge>-anubis ─▶ <forge>
Sidecar:     Ingress / HTTPRoute ─▶ <forge>-anubis ─▶ <forge> (forge-waf ─▶ forge)
```

- **Why the WAF first.** Cloudflare runs its custom and managed WAF rules before Super Bot Fight Mode ([interoperability](https://developers.cloudflare.com/waf/feature-interoperability/)), and AWS's [recommended web ACL order](https://aws.github.io/aws-security-services-best-practices/guides/waf/recommended-waf-rule-order/docs/) puts Bot Control last. A request the WAF blocks is never served a challenge, and Anubis, which parses cookies, tokens and challenge answers, sits behind the virtual patches as the forge does.
- **What it doesn't change.** Anubis isn't an attack filter. It lets through, unchallenged, anything matching no rule, plus the API, git, LFS and the registries. A targeted attack reaches the WAF in either order, so the order decides cost, logs and Anubis's own exposure, not what is blocked.
- **The cost.** In `Detect`, the WAF's metrics and audit log include crawler traffic that Anubis then denies. CRS on a crawler's bodiless `GET` matches only the URI and headers, which should be small next to the forge rendering the page. Phase 1 measures `forge_waf_inspection_duration_seconds` under a crawl to confirm it.
- **Anubis's upstream never changes.** It stays the forge Service, so turning the WAF on or off, or switching its placement, never rolls Anubis. Only the WAF's `--upstream` follows Anubis being turned on or off, which rolls the WAF Deployment under its PodDisruptionBudget.
- **The outermost component owns the route.** The Ingress or HTTPRoute (and a BackendTLSPolicy) points at the first enabled hop, and only that hop admits `ingressFrom`. Each later hop admits only the one before it. While a hop is added or removed, the hops on both sides admit the old and the new predecessor, as Anubis's switch-over does, so a reconcile that stops partway doesn't cut the forge off.
- **Sidecar placement puts Anubis first.** The sidecar is in the forge pod, behind the forge Service that Anubis forwards to. That fits the sidecar's purpose, which is to cover in-cluster clients (runners, the MCP server, Woodpecker, the operator) that never pass through Anubis. The guide says it plainly: choose Deployment to have the WAF in front of Anubis.
- **Client IP.** Anubis reads `X-Real-IP` or else `X-Forwarded-For`, and drops private addresses from the right of `X-Forwarded-For`, so the WAF hop is skipped as the ingress controller's is. The WAF keeps the ingress controller's `X-Real-IP` and appends to `X-Forwarded-For`. The forge already trusts the pod CIDR in Deployment placement, so it reads the same client IP through either chain.

### Status

`Forge` condition `WAFReady`:

- True when the rules compile, the ConfigMap is current, and the sidecar container or Deployment is available.
- Reasons for False: `InvalidRules`, `RulesSourceMissing`, `Unavailable`, and `PodCIDRRequired` for the Deployment placement.

`status.waf` reports the placement, mode, CRS version and the rule-set hash the proxies report as loaded (the operator reads `forge_waf_rules_loaded` from one pod's admin endpoint). This shows whether a rule change has reached them yet.

There are no per-request events. The audit log and metrics carry those. The ServiceMonitor gains the WAF's admin port when `prometheus` is on, and the docs ship a small Grafana panel set and two alerts: a rising block rate, and failing rule reloads.

### Docs

- `docs/gitea/waf.md`: the placements and when to pick each, the Detect→Block rollout, reading the audit log, writing an exclusion, and what isn't covered (SSH, in-cluster traffic in Deployment placement, rate limiting).
- `docs/gitea/security.md` links to it, and `docs/gitea/exposing.md` notes the Ingress backend change in Deployment placement.

## Testing

- **The image:** unit tests for the proxy (streaming bypass, reload swap, redaction), and CRS's own regression suite through [go-ftw](https://github.com/coreruleset/go-ftw), which Coraza itself uses, so the embedded CRS isn't broken by the plugin.
- **False-positive corpus:** a test drives real forge traffic through the proxy in `Block` mode, at paranoia levels 1 and 2, against Gitea and Forgejo containers (`test/integration`). The traffic:
  - clone, push (including a 500 MB pack) and fetch over HTTP;
  - LFS push and pull;
  - pushing a container image and an npm package;
  - a runner job end to end;
  - creating issues, comments and PR reviews whose bodies are SQL, shell, JavaScript and PHP snippets;
  - editing a file in the web editor;
  - a migration;
  - an OAuth2 sign-in.

  Any 403 fails the test. The corpus lives in `waf/testdata/` and grows with every false-positive report.
- **Attack corpus:** the CRS test payloads for each excluded field's *other* fields, plus a handful of Gitea CVE request shapes, must still be blocked, so that the exclusions can't widen silently.
- **Controller:** envtest specs for both placements: the objects, Ingress and HTTPRoute repointing, the NetworkPolicy, invalid rules keeping the old ConfigMap, and a placement switch. With Anubis on: the chain in each placement, the WAF's upstream following Anubis, and the NetworkPolicies while a hop is added or removed.
- **e2e:** both placements on minikube with Cilium, a push and a blocked request through the ingress. One run with Anubis on in Deployment placement solves a challenge through both.

## Phases

1. The `forge-waf` image: proxy, embedded CRS, exclusion plugin, go-ftw and the false-positive corpus. This phase has no operator changes, so it can be tried by hand.
2. `spec.waf` with Sidecar placement, the rules ConfigMap, validation and docs.
3. Deployment placement, placement switching, and the chain with Anubis.
4. Later: curated CVE rule packs shipped in the image and turned on by name (`spec.waf.ruleSets: [gitea-cves]`).

## Open questions

- **Project name.** `forge-waf` is plain. Anvil set a precedent for a name with character, if wanted.
- **Moving the forge's port in Sidecar placement.** Moving the forge to 3001 is invisible to URLs, but `[server] HTTP_PORT` appears in some users' `config`, which the operator already reserves. Confirm no Forgejo or Gitea feature derives a URL from it when `ROOT_URL` is set.
- **Exclusions upstream.** Offering the forge plugin to the CRS plugin registry gets it reviewed by people who tune CRS for a living, and gets it used beyond this operator. It also adds a second place to release it. Worth doing once it has survived a few months in `Detect` on real instances.
- **The Coraza dependency in the operator.** If its size or CVE surface proves a burden, validation could move to a short-lived Job running the `forge-waf` image with `--check`, at the cost of slower feedback.
