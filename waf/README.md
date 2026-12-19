# forge-waf

A web application firewall for Gitea and Forgejo: a reverse proxy that
inspects every request with [Coraza](https://coraza.io) and the
[OWASP Core Rule Set](https://coreruleset.org) (CRS), with exclusions tuned
for a forge, before it reaches the forge. It is published as
`ghcr.io/hyperspike/forge-waf` for `linux/amd64` and `linux/arm64`, and the
operator deploys it from `Forge.spec.waf`. The design is in
[`docs/design/waf.md`](../docs/design/waf.md).

It's its own Go module, apart from the operator and anvil, so the operator
can compile the same rule set to validate it (`rules`), and the image holds
one static binary with CRS compiled in.

## Running it by hand

```sh
make run UPSTREAM=http://127.0.0.1:3000   # Detect mode, on :8080, admin on :9090
# or
docker run --rm -p 8080:8080 -p 9090:9090 ghcr.io/hyperspike/forge-waf:latest \
  --upstream http://forge.example.internal:3000 --mode Block
```

| Flag | Default | |
|---|---|---|
| `--upstream` | (required) | the forge, `http://` or `https://` |
| `--listen` | `:8080` | where requests are served |
| `--admin-listen` | `:9090` | `/healthz`, `/readyz`, `/upstream/healthz`, `/rules`, `/metrics` |
| `--tls-cert`, `--tls-key` | | serve TLS; reloaded when cert-manager renews them |
| `--fallback-upstream` | | where requests go while `--upstream` refuses connections, such as the forge behind Anubis; checked every 2s |
| `--upstream-ca`, `--upstream-server-name` | | verify an `https` upstream, and an `https` fallback |
| `--upstream-health-path` | `/api/healthz` | what `/readyz` asks the upstream; empty skips it |
| `--rules-dir` | | the rule set directory (below), checked every `--reload-interval` (10s) |
| `--mode`, `--paranoia-level`, `--anomaly-threshold` | `Detect`, `1`, `5` | used when the rule set has no `crs-setup.conf` |
| `--trusted-proxies` | none | CIDRs whose `X-Forwarded-For`, `X-Forwarded-Host` and `X-Forwarded-Proto` the WAF believes; `X-Real-IP` is always set to the client the WAF found |
| `--check` | | compile `--rules-dir` and exit 0 or 1 |

`/readyz` answers 200 with the loaded rule set's hash once rules are loaded
and the health check passes on the upstream requests go to now: the
fallback while it is in use. `/upstream/healthz` checks that upstream
alone, for a probe of the forge that a broken rule set shouldn't fail.
(The operator doesn't probe a sidecar's forge through it, so a WAF that's
down can't restart the forge.) `/rules` answers the
loaded rule set's hash whatever the upstream's state, for the operator's
`status.waf.loadedRulesHash`.

With `--fallback-upstream`, the WAF dials `--upstream` every two seconds,
and on any request that can't connect to it. While it refuses connections,
as a Service with no ready pods does, requests go to the fallback, and
`forge_waf_upstream_fallback` is 1. The next successful dial moves them
back. A next hop that is down is skipped without reconfiguring the WAF, so
nothing restarts.

## Rules

The rule set is loaded in CRS's plugin order:

1. Coraza's recommended base configuration, without response inspection or
   Coraza's own audit log.
2. `crs-setup.conf` from the rules directory, or one generated from the
   flags: `SecRuleEngine` from the mode, the paranoia level and threshold,
   `PUT`, `PATCH` and `DELETE` allowed, and git, LFS and protobuf content
   types allowed.
3. The plugin's configuration.
4. `before-*.conf` from the rules directory, in name order: your exclusions,
   by rule ID or tag (`ctl:ruleRemoveTargetByTag`, `ctl:ruleRemoveById`).
5. The forge exclusion plugin, [`rules/plugin`](rules/plugin).
6. CRS's request rules.
7. `after-*.conf`: extra rules, such as a virtual patch for a forge CVE.

The directory is a ConfigMap volume when the operator runs it. A change is
compiled in the background and swapped in atomically; a change that doesn't
compile is logged, counted in `forge_waf_rules_reload_errors_total`, and
the rules in use stay. Nothing restarts.

### The forge exclusion plugin

[`forge-rule-exclusions-before.conf`](rules/plugin/forge-rule-exclusions-before.conf)
is a CRS plugin (rule IDs 9526000-9526999), so it could be offered to
CRS's plugin registry. What it excludes, and why, is commented rule by
rule:

- **Streaming routes.** Git smart HTTP, LFS objects, packages and the
  container registry, the Actions runner protocol and artifacts, and
  attachment uploads aren't read: their bodies stream to the forge
  unbuffered, past the 13 MiB limit that applies to every other body. The
  request line and headers are still inspected.
- **Repository files.** A repository's paths are its files (`install.sh`,
  `.gitignore`, `/owner/repo.git/`), which CRS keeps from a web server's
  document root; those rules are off on routes that name files in a
  repository.
- **Code and prose.** Issues, pull requests, comments, reviews, wiki pages,
  releases, commit messages, file contents and Markdown previews hold code.
  CRS's rules are removed from those fields only, on those routes only:
  the request's other fields, query string and headers are inspected as
  usual, and your own rules still see the fields.
- **URLs the forge connects to.** Migration, mirror and webhook addresses,
  and OAuth2 redirect URIs, are excluded from the RFI and SSRF rules.
- **Health checks and metrics.** `GET /api/healthz` and `GET /metrics` skip
  the rules.

Turn the plugin off from a `before-` file with
`setvar:'tx.forge-rule-exclusions-plugin_enabled=0'`.

forge-waf refuses `CONNECT` (405) and paths with `.` or `..` segments
(400) before Coraza sees them: no forge client sends either, and a dot
segment could make the plugin and the forge read a path differently.

## Logs and metrics

One JSON line on stdout per request a rule matched, with the rule IDs,
messages, severities and the names of the variables that matched
(`ARGS:json.body`, `REQUEST_HEADERS:User-Agent`), the client, method and
path, and the status when it blocked. It never holds values, the query
string or headers, which can carry secrets.

On the admin port's `/metrics`:

| Metric | |
|---|---|
| `forge_waf_requests_total{action}` | `pass`, `detect` (would have blocked in Block mode), `block` |
| `forge_waf_rule_matches_total{rule_id}` | logged matches per rule |
| `forge_waf_inspection_duration_seconds` | time to inspect headers and body |
| `forge_waf_rules_loaded{hash,crs_version}` | the rule set in use |
| `forge_waf_rules_loaded_timestamp` | when it was loaded |
| `forge_waf_rules_reload_errors_total` | rule sets that failed to compile |
| `forge_waf_upstream_fallback` | 1 while requests go to `--fallback-upstream` |

## Tests

```sh
make test              # unit tests, the corpus, and CRS's regression suite
make test-integration  # real traffic against Gitea and Forgejo (Docker)
make bench             # inspection cost
```

- **The corpus**, [`testdata/`](testdata): one raw HTTP request per `.http`
  file. Every request in `pass/` must reach the forge in Block mode at
  paranoia levels 1 and 2; none in `block/` may. A false positive someone
  reports, copied from a browser's network tab, becomes a file in `pass/`;
  see [`internal/corpus`](internal/corpus/corpus.go) for the two
  `X-Corpus-*` conveniences.
- **CRS's own regression tests** run through forge-waf with the plugin
  loaded, by [go-ftw](https://github.com/coreruleset/go-ftw), with
  Coraza's overrides for the Go middleware and the few tests forge-waf
  can't pass on purpose listed in
  [`internal/crstest/testdata/ftw.yml`](internal/crstest/testdata/ftw.yml).
- **The integration test** puts forge-waf in Block mode in front of a Gitea
  and a Forgejo container, at paranoia levels 1 and 2, and drives clone,
  push (32 MiB; `WAF_PUSH_MIB` for more) and fetch, LFS, an OCI image push,
  an npm publish, a runner working a job over the runner protocol, issues,
  comments, pull requests, reviews, releases, wiki pages and file edits
  through the API and the web UI with SQL, shell, JavaScript, PHP and Java
  in them, a migration from a private address and an OAuth2 sign-in. The
  WAF must block none of it.

A crawler's GET costs about 0.45 ms through the proxy on an M-series
laptop, upstream round trip included (`BenchmarkCrawlerGET`).

## Releases

Every operator tag publishes `ghcr.io/hyperspike/forge-waf:<tag>`
(`.github/workflows/waf-image.yaml`). CRS is in the binary, so a CRS
update is a forge-waf release; Dependabot watches
`coraza-coreruleset`.
