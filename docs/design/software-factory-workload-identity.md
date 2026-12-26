# Design: secretless workload identity on Forgejo

Status: SPIRE and local ServiceAccount passes of the Phase 0 spike done; the cloud pass (EKS or GKE) is open · Phase 3 of the [software factory plan](software-factory.md)

## Summary

Forgejo v16's **Authorized Integrations** let a JWT from a trusted OIDC issuer act as a user, with set scopes and repositories, if its claims match rules. Registering the cluster's ServiceAccount issuer for a [bot](software-factory-bot-users.md) would let pods call Forgejo with a projected ServiceAccount token, with no token Secret at all. This mirrors how the operator already binds IRSA and GKE or Azure workload identity to the forge's own ServiceAccount.

```yaml
apiVersion: hyperspike.io/v1
kind: User
spec:
  bot: true
  workloadIdentity:
  - name: triage
    serviceAccount: {namespace: agents, name: triage}
    scopes: [write:repository, write:issue]
    repositories: [platform/api]
```

## Background

- Authorized Integrations arrived in Forgejo v16: [forgejo#12261](https://codeberg.org/forgejo/forgejo/pulls/12261), [#12299](https://codeberg.org/forgejo/forgejo/pulls/12299), [#12310](https://codeberg.org/forgejo/forgejo/pulls/12310) and [#12715](https://codeberg.org/forgejo/forgejo/pulls/12715) ([docs](https://forgejo.org/docs/latest/user/api/authorized-integrations/)). They work over the API, git over HTTP, LFS and the package registries.
- **There is no REST API for them**, only `forgejo admin user create-authorized-integration` (#824). anvil would write them through the database, as it does for `Auth` login sources.
- **The issuer must be `https`, with its `jwks_uri` on the same host.** Clusters differ here:
  - EKS and GKE publish public `https` issuers.
  - Many self-managed clusters use `https://kubernetes.default.svc`. The forge pod can reach that host only with the cluster CA, and Forgejo must trust that CA.
  - kubeadm clusters, including minikube and kind, need anonymous discovery and `--service-account-jwks-uri` (see the [ServiceAccount result](#result-serviceaccount-pass-kind)).
- **Other issuers fit the same mechanism.** An Authorized Integration trusts any OIDC issuer, not just the cluster's. Two other issuers now serve agents (see [§5a of the research notes](../research_notes/Code%20factories%20for%20forge%20operator/k8s_agent_sandboxing.md#5a-spiffespire-across-the-projects-we-track-added-11-dec-2026)):
  - **SPIRE's OIDC discovery provider** issues JWT-SVIDs (`sub` is the SPIFFE ID). It serves discovery and JWKS from one `https` host.
  - **Agent Substrate's actor-JWT issuer** (`https://idp.<ns>.svc`) issues tokens with `sub=actor/<atespace>/<name>` and caller-chosen audiences.

  The Claude and OpenAI APIs accept JWT-SVIDs as well. One SPIFFE identity per agent could therefore reach both the forge and the model with no stored secret.
- **Gitea** has nothing equivalent. Gitea 29's Actions OIDC ([#39052](https://github.com/go-gitea/gitea/pull/39052)) covers jobs, not arbitrary pods.

## Phase 0 spike

On minikube and on EKS or GKE: register the cluster issuer with the CLI, create an integration for a test user pinned to `sub=system:serviceaccount:<ns>:<sa>`, and call the API from a pod with a projected token whose audience is the integration's (see [the SPIRE result](#result-spire-pass): it isn't the forge's URL). Record what the issuer checks need: CA trust, the JWKS path and the audience. If it works only on public issuers, the feature can still ship, documented as such. Repeat the call with a JWT-SVID from SPIRE's OIDC discovery provider pinned to a SPIFFE ID. If that works, the API should name an issuer and a subject rather than only a ServiceAccount.

### Result: SPIRE pass

Done on 19 Dec 2026 with Forgejo 17.0.4 and SPIRE 1.16.1, in Docker (`hack/spikes/spire-workload-identity.sh`; `ROTATION=1` adds the key rotation check). **It works.** A JWT-SVID from the SPIRE agent's Workload API, with an integration pinned by `--claim-eq sub=<SPIFFE ID>`, acts as the bot over the API and for git over HTTP (the JWT as the basic-auth password). The API therefore names an issuer and a subject.

What the issuer needs:

- **Discovery.** SPIRE's OIDC discovery provider passes Forgejo's checks unchanged. The `issuer` matches `jwt_issuer`, `jwks_uri` (`/keys`) is on the same host, and `id_token_signing_alg_values_supported` includes ES256, SPIRE's default JWT key. SPIRE also lists ML-DSA, which Forgejo doesn't accept. A server configured for ML-DSA JWT keys would therefore fail (from the code; not tried).
- **Network.** Forgejo refuses an issuer on a private address by default. `[authorized_integration] ALLOWED_DOMAINS=<issuer host>` is enough; `ALLOW_LOCALNETWORKS` isn't needed. Once `ALLOWED_DOMAINS` is set, it replaces the default of "any external host", so public issuers must be listed as well.
- **TLS.** The issuer must be `https`, and Forgejo checks it against the pod's system trust store. A private CA has to be added to it (the spike used `SSL_CERT_FILE`).

What the token needs:

- **The audience is Forgejo's, not the forge's URL.** Forgejo generates it when the integration is created (`u:<user id>:<uuid>`), and finds the integration by issuer and audience, which are unique together. A token must carry that one audience. Two audiences, or the forge's URL, get 401. A fixed audience such as `ROOT_URL` would also allow only one integration per issuer. The same applies to projected ServiceAccount tokens.
- **The subject** must match the rule. A JWT-SVID for another SPIFFE ID, sent with the right audience, gets 401.

What the integration grants:

- **Scopes** apply as with a token: without `read:user`, `GET /user` gets 403.
- **The repository list** holds for git and for private repositories: a push to an unlisted public repository gets 403, and an unlisted private one gets 404. An API write to an unlisted public repository is not blocked: opening an issue gets 201. This is the same gap repo-limited tokens have ([#870](https://github.com/hyperspike/forge-operator/pull/870)).

Operations:

- **Key rotation.** Forgejo caches discovery and the JWKS for `CACHE_TTL` (10 minutes by default). A `kid` it doesn't know doesn't trigger a refetch. When the spike activated a new SPIRE JWT key straight after preparing it, tokens signed with that key got 401 until the cache expired: the first was accepted 616 seconds after the JWKS was cached. Normal rotation publishes a prepared key long before it signs, so only a forced rotation hits this. During the switch the SPIRE agent also answered a fetch with `no identity issued`, so a client should retry.
- **Errors are unhelpful.** A rejected JWT gets a 401 whose message comes from another auth method (`ES256 key with kid ... not found`). Forgejo doesn't log the integration's own reason, even at Debug. The user guide should list the checks above.

### Result: ServiceAccount pass (kind)

Done on 26 Dec 2026 with Forgejo 17.0.5 (rootless) on kind with Kubernetes 1.37.0, Forgejo running in the cluster (`hack/spikes/sa-workload-identity.sh`; `EXPIRY=1` adds the expiry check). **It works**, after three changes to a kubeadm cluster's defaults. A token from the TokenRequest API, or from a projected `serviceAccountToken` volume, with an integration pinned by `--claim-eq sub=system:serviceaccount:agents:triage`, acts as the bot over the API and for git over HTTP. The cloud pass (EKS or GKE) is still to do.

What the issuer needs, in the order Forgejo refused it:

- **`ALLOWED_DOMAINS`.** kubeadm's issuer is `https://kubernetes.default.svc.cluster.local`, which resolves to the `kubernetes` Service's ClusterIP. Forgejo refuses that private address until `[authorized_integration] ALLOWED_DOMAINS=kubernetes.default.svc.cluster.local`, as with SPIRE. The name resolves only inside the cluster, so this works only for a Forge in the same cluster as the pods.
- **The cluster CA.** The API server's certificate is signed by the cluster CA, which every namespace has in the `kube-root-ca.crt` ConfigMap. Mounting it and setting `SSL_CERT_DIR=/etc/ssl/certs:/kube-ca` is enough. `SSL_CERT_DIR` adds it to the system roots, where `SSL_CERT_FILE`, which the SPIRE pass used, would replace them and break public issuers and every other `https` connection Forgejo makes.
- **Anonymous discovery.** Forgejo fetches discovery and the JWKS without credentials. kubeadm binds `system:service-account-issuer-discovery` only to `system:serviceaccounts`, so the API server answers 403. Binding the same ClusterRole to `system:unauthenticated` fixes it. That is a cluster-wide change the operator shouldn't make by itself, but it exposes only the public keys, and it is what the Kubernetes docs suggest for this case.
- **`jwks_uri` on the issuer's host.** kubeadm advertises `jwks_uri: https://<API server address>:6443/openid/v1/jwks`, and Forgejo requires the issuer's host. The kube-apiserver flag `--service-account-jwks-uri=https://kubernetes.default.svc.cluster.local/openid/v1/jwks` fixes it: it only changes what discovery advertises, since the API server serves the keys on every name. minikube and kind take it through their kubeadm config; managed clusters don't need it (see below).
- **Algorithm.** RS256, which Forgejo accepts.
- **Forgejo caches the issuer's discovery** for `CACHE_TTL` (10 minutes), including from a probe that failed a later check. After the `jwks_uri` fix, creating the integration failed with the old `jwks_uri` until Forgejo restarted. A cluster change therefore reaches Forgejo only after the cache expires.

What the token needs, as with SPIRE:

- **The integration's audience** (`u:<user id>:<uuid>`), and only it. The API server's default audience, two audiences, and another integration's audience all get 401.
- **The subject** must match. A token for another ServiceAccount in the same namespace, with the right audience, gets 401. The subject names a namespace and a ServiceAccount, so the boundary is who can create pods with that ServiceAccount.

Repositories and scopes hold as in the SPIRE pass: a push to an unlisted public repository is refused.

Lifetime and revocation:

- **Projected tokens are short-lived and rotate.** A `serviceAccountToken` volume with `expirationSeconds: 600` gives a 600-second token, which the kubelet replaces at 80% of its life. Forgejo checks `exp`: a 600-second token is accepted fresh and refused after it expires. Forgejo doesn't require `exp`, so a legacy ServiceAccount Secret's token, which has none, would work forever; the docs should say to use projected tokens only.
- **The year-long token doesn't apply.** The API server extends a pod-bound token requested for 3607 seconds to a year (`--service-account-extend-token-expiration`), but only for its own audience. A 3607-second token for the integration's audience lasted 3607 seconds.
- **Revocation doesn't reach Forgejo.** Forgejo verifies the JWT offline against the cached JWKS. After the pod a token was bound to was deleted, the API server's TokenReview rejected the token, but Forgejo still accepted it until it expired. The token's lifetime is therefore the revocation delay, so the docs should keep `expirationSeconds` short (the minimum is 600).
- **Key rotation** isn't tested here: kubeadm's signing key doesn't rotate on its own. When an administrator adds a key, the API server publishes it in the JWKS at once, but Forgejo takes up to `CACHE_TTL` to fetch it, as the SPIRE pass measured, so a new key should be published at least 10 minutes before it signs.

What this implies for EKS and GKE (not run):

- **EKS** publishes a public issuer, `https://oidc.eks.<region>.amazonaws.com/id/<id>`, with the JWKS on the same host and a public CA. It should work with Forgejo's defaults: no `ALLOWED_DOMAINS` (unless it is set for other issuers, which then requires listing this one), no CA, no RBAC change, provided the forge has egress to it. Kubernetes' issuer inside EKS pods is the same public URL, so `iss` matches.
- **GKE** publishes `https://container.googleapis.com/v1/projects/<project>/locations/<location>/clusters/<cluster>`, whose `jwks_uri` is on the same host, with a public CA. Workload Identity Federation changes pods' default tokens, but a projected token with a custom audience still comes from the cluster issuer. The cloud pass should check both, and the path in the issuer, since Forgejo builds the discovery URL by joining paths.
- **AKS**, for later: its OIDC issuer has a trailing slash, and Forgejo compares the issuer exactly.
- **Two clusters with kubeadm's default issuer** share the name `https://kubernetes.default.svc.cluster.local`. Forgejo fetches the JWKS from its own cluster, so another cluster's tokens fail the signature, but it can't trust two such clusters at once. A Forge used from other clusters needs those clusters to have distinct, reachable issuers.

## Design outline

- **API.** `User.spec.workloadIdentity[]`, each with a `name`, a `serviceAccount`, `scopes` and `repositories` (the same rules as repo-limited tokens). Both passes worked, so a mutually exclusive `oidc: {issuer, subject}` sits beside `serviceAccount`, and `serviceAccount` is shorthand for it: the cluster's issuer and `sub=system:serviceaccount:<namespace>:<name>`. SPIRE and Agent Substrate identities can then be used without the operator depending on either. `status.workloadIdentity[]` reports each entry's audience, which a pod must request. It is allowed on bots only, and on Forgejo ≥ v16 only. On Gitea it reports `WorkloadIdentityUnsupported`.
- **Writing it.** anvil reconciles the integration rows through the database, as it does for `Auth`. That way it works without a REST API, and anvil sets back any edit made in the web UI. anvil generates the audience in Forgejo's format once and keeps it. The operator puts the cluster issuer, read from the API server's discovery document, into the anvil-visible config. It also sets `[authorized_integration] ALLOWED_DOMAINS` to every issuer host the Forge's users name, including the cluster's when it is private, and adds the issuers' CAs to the forge's trust store with `SSL_CERT_DIR` (for the cluster's own issuer, the `kube-root-ca.crt` ConfigMap). The operator doesn't change the cluster: before writing an entry for the cluster's issuer, it fetches discovery and the JWKS anonymously, as Forgejo does, and reports `WorkloadIdentityIssuerUnusable` with the reason (403 on anonymous discovery, `jwks_uri` on another host). The docs give the fixes from the [ServiceAccount result](#result-serviceaccount-pass-kind).
- **Pods.** The docs show a projected `serviceAccountToken` volume whose `audience` is the one the entry reports in `status.workloadIdentity[]`, not the forge's `ROOT_URL` (see the SPIRE result), and a short `expirationSeconds`, since Forgejo doesn't see the token revoked when its pod goes away. Agent runners could mount one per job through the pod template. That would replace the Actions secret for runners on Forgejo, but job pods all share the Runner's ServiceAccount. A token per repository would need a ServiceAccount per Runner and a Runner per repository. Decide after the spike.
- **The operator's own admin access** could use the same mechanism (#776).
