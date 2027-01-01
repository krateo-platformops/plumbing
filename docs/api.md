---
type: API
title: plumbing exported API
description: The exported package map — one line per package, grouped by theme, derived from the package docs and code; full godoc lives on pkg.go.dev.
resource: https://pkg.go.dev/github.com/krateo-platformops/plumbing
tags: [go-api, packages]
timestamp: 2026-11-18T00:00:00Z
---

# Exported API

The contract is the exported surface of every Go package below. This page is the
**map**, not the reference — full signatures and doc comments live at
[pkg.go.dev/github.com/krateo-platformops/plumbing](https://pkg.go.dev/github.com/krateo-platformops/plumbing)
(or `go doc github.com/krateo-platformops/plumbing/<pkg>`). One line per package,
derived from the actual package docs and code.

## Helm engine

| Package | What it exports |
|---|---|
| `helm` | The provider-agnostic `Client` interface (Install/Upgrade/**Reconcile**/Uninstall/Rollback/GetRelease/History/ListReleases) plus config, `Release`/`ReconcileResult` and `PostRenderer` types. |
| `usernames` | The static rules for the usernames authn issues: `Reserved`, `ReservedNames`/`ReservedPrefixes`, `Normalize`, `MaxLength`, and `Check` (empty, too long, not in the form authn issues, reserved). No cluster state, so a public form can use it; claimed and bound checks stay in-cluster. |
| `helm/v3` | The Helm-v3-SDK implementation: cached action configs, CRD-informer discovery invalidation (`NewCRDInformer`), duplicate-resource post-render validation, and the fork-free apply-if-changed `Reconcile` (see [overview](./overview.md)), which with `UpgradeConfig.WriteNothing` sends only dry runs and reports what it would write (`ReconcileResult.Would*`). |
| `helm/v3/tracer` | An `http.RoundTripper` that logs each Kubernetes request a Helm operation makes and collects the touched `Resource`s. |
| `helm/getter` | Chart fetching (`Get`, `NewOCIGetter`) with credentials, TLS, timeout, repo and disk-cache options. |
| `helm/getter/cache` | `DiskCache` — content-addressed on-disk cache for fetched charts. |
| `helm/getter/repo` | Classic HTTP chart-repository index types (`IndexFile`, `ChartVersions`) and URL helpers. |
| `helm/utils` | Post-render helpers: composition `LabelsPostRender`, the `krateo.io/traceparent` stamp (scoped to `*.krateo.io`), the `krateo.io/gracefully-paused` annotation key. |

## Kubernetes utilities

| Package | What it exports |
|---|---|
| `kubeutil` | Misc helpers: DNS-1123 name mangling, `DetectClusterName`, `ServiceAccountNamespace`, `ConfigMapData`, in-cluster CA cert. |
| `kubeutil/content` | `Differs` / `Canonical`: an object's content in the form the AUDIT-4 ruling compares (every top-level field but apiVersion, kind, metadata and status; RBAC rules and subjects as sets; Secrets by effective data and type; listed annotations). One implementation for every writer that records content changes; the helm verdicts use it. |
| `kubeutil/objectclient` | Retrying, `dynamic.Interface`-based create-or-update (`Apply` — writes the server response back into the object, and reports `created` / `updated` / `unchanged` with the replaced and persisted versions), `Get`, delete-if-present (`Uninstall`, reporting `deleted` / `absent`). |
| `kubeutil/hasher` | Cumulative, order-dependent hash over JSON-marshalable values — desired-vs-deployed drift detection. |
| `kubeutil/rbacgen` | Builds least-privilege Role/RoleBinding sets granting one ServiceAccount access to an exact named resource set. |
| `kubeutil/rbac` | Batched `UserCan` permission checks (SelfSubjectAccessReview) with a TTL cache. |
| `kubeutil/observedclient` | `New`: a `dynamic.Interface` that reports each write to the resources you name, with the object before and after it, so a controller records its writes in one place. |
| `kubeutil/rbacdiff` | `Of` / `OfObjects`: which permissions a write to a Role or a ClusterRole gave and took, in the audit library's format; object names are never in the result. |
| `kubeutil/dynamicwatch` | Registers a controller-runtime watch on a GVK not known until runtime, deduping repeat registrations. `Unwatch` ends it when the Kind goes away; it removes the informer from the shared cache. |
| `kubeutil/secretref` | Reads one key out of a Secret via `dynamic.Interface` (for schema-unknown-at-compile-time reconcilers). |
| `kubeutil/plurals` | GVK → plural/singular resource-name resolution (`Get`, `ResolveAPINames`). |
| `kubeutil/event` | `APIRecorder` + `Normal`/`Warning` event constructors for controller runtimes. |
| `kubeutil/eventrecorder` | `record.EventRecorder` factories, including a state-aware throttled recorder. |
| `kubeutil/errortext` | `PublicText` / `Wrap` / `PublicStatus` / `With` / `New` / `Withf` / `Newf`: a short, uniform text for an error, built from allowed parts only (step, object, HTTP code, reason, cause types and field paths), plus an `Error` type whose `Error()`, fmt, JSON and slog output are the public text. |
| `kubeutil/discoveryevents` | Publishes API-discovery resource added/changed/removed events onto an `eventbus.Bus`. |
| `labels` | THE shared composition label keys coupling core-provider and composition-dynamic-controller (compile-time cross-repo contract). |
| `managementpolicy` | THE definition of `krateo.io/management-policy` and `krateo.io/deletion-policy` for both runtimes (unstructured-runtime#110): `Parse` (a verb set, the four presets as aliases, observe implied, invalid → observe-only with `Invalid`), `For(annotations, declared)` → `Decision.Why(verb)` (`NotDeclared` / `ByPolicy` / `ByDeletionPolicy`; orphan always wins), and the shared reason literals. Management verbs only; RBAC verbs are `compositionrbac`'s. |

## CRD generation

| Package | What it exports |
|---|---|
| `crdgen` | `Generate(Options)` — direct JSON-Schema → structural-OpenAPI-v3 CRD transpiler, gated on the apiextensions validation library; `NormalizeVersionName` (delegates to `versionname.Normalize`; a binary that only derives a version name should import `versionname` instead, to avoid linking crdgen's dependencies). |
| `versionname` | Leaf package (standard library only) deriving Kubernetes CRD version names: `Normalize` (crdgen's rule: lowercase, runs of non-alphanumerics → `-`, trimmed, `v` prefixed when it starts with a digit) and `ForChart(chartVersion)` = `Normalize("v" + chartVersion)`, the name core-provider serves for a chart version (`v1.0.0` → `vv1-0-0`; core-provider#591). |
| `crdgen/schemas` | JSON-Schema resolution primitives and type-name constants used by the transpiler. |
| `valuesschema` | `Infer(fs.FS, dir)` — a JSON Schema for a chart that ships no values.schema.json, from its values.yaml files (`RulesVersion`, typed `Report` of `Finding`s); `cmd/values-schema` is its CLI. |
| `valuesschema/refused` | `Fields(values, schema, prefix...)` — the fields that a JSON schema refuses, as JSON pointers with a kind of fault; only names that the schema declares, never a value. `helm/v3` and `helm4/engine` fill `helm.ValuesSchemaError` with it. |

## Identity, endpoints, auth

| Package | What it exports |
|---|---|
| `jwtutil` | RS256 Krateo JWT create/verify, against a static key or authn's JWKS, with `UserInfo` claims. An optional `auth_time` (`CreateTokenOptions.AuthTime`, `KrateoClaims.AuthTime`; omitted when zero) states when the person last authenticated at the identity provider; creation and validation both refuse one more than 5s (the clock-skew leeway) after `iat`, and validation one with no `iat`. An optional `authentication_methods` (`CreateTokenOptions.AuthenticationMethods`, `KrateoClaims.AuthenticationMethods`; omitted when empty) states how the person signed in. It never refuses a token: a missing claim means the token doesn't say, and `Unreadable()` reports one that isn't a list of non-empty strings. A delegated token also carries RFC 8693's `act` (`Actor`), read through `UserInfo.Actor()` and `DelegationChain()`. An optional `principal` claim (`Principal`: `human`, `agent`, `controller`, `service`) names the kind of identity, on the token and on each `act` link; `UserInfo.ActorPrincipal()` is the acting identity's, and an absent or unknown kind reads as `""`. An optional `account_hash` (`CreateTokenOptions.AccountHash`, `UserInfo.AccountHash`; omitted when empty) says which account signed in, as a hash of the issuer and the account's id, made by `NewAccountHash(issuer, id)`; creation refuses anything but 64 lowercase hex characters, and validation reads it as `""`. `ValidateClaimsWithKeySource` returns all the verified claims, `exp` included. Validation errors name the fault: `ErrTokenInvalid` and `ErrTokenExpired` are the token's (401), `ErrKeyUnavailable` is ours (503). A token whose `kid` is missing from a key set fetched successfully after it was issued is `ErrTokenInvalid` and `ErrKeyNotPublished`: its key was retired. |
| `endpoints` | The Krateo `Endpoint` (user API-server credential record) stored/loaded as a Secret. `SecretName(username)` is the one definition of that Secret's name: `<DNS-1123 username>-clientconfig`. `DelegatedSecretName(username, actor)` names the Secret holding a delegated token's credential (authn#167), and `CheckDelegatedCredential` says whether a Secret holds that token's credential (`held`, `not-owned`, `expired`, `mismatch`). `ValidAfterAnnotation` (`authn.krateo.io/valid-after`) is the moment before which none of a person's tokens counts any more (authn#260); `CheckValidAfter(secret, iat)` is the one comparison for every component (`current`, `ended`, `unreadable`, `no-secret`; a token counts when its `iat` is not before the annotation), `FormatValidAfter` rounds a time up to the next whole second and formats it (RFC 3339, UTC), and `LaterValidAfter` keeps a stored value from ever moving back. |
| `kubeconfig` | `Endpoint` → kubeconfig YAML (`Marshal`) and → `*rest.Config` (`NewClientConfig`). |
| `signup` | Creates a certificate-based cluster user (CSR flow) and stores its `Endpoint`. |
| `certs` | CertificateSigningRequest helpers: create, approve, wait, fetch the issued cert. |

## HTTP client & server

| Package | What it exports |
|---|---|
| `http/request` | Outbound request building incl. AWS Signature v4 header computation. `RequestOptions.ErrorDetails` (off by default) returns the name, group and kind that an error answer is about. |
| `http/response` | The `Status` response envelope (`Success`/`Failure`) + typed error writers (`BadRequest`, `Forbidden`, …). `Status.Details` (`StatusDetails`, `StatusCause`) is optional extended data that mirrors `metav1.StatusDetails`, so a body carrying it decodes as a `metav1.Status`; it is omitted when nil, and no constructor sets it. |
| `http/util` | `RetryClient` — retrying, rate-limited `http.Client` wrapper. |
| `server/probes` | `/livez` + `/readyz` handlers and a `HealthServer`. |
| `server/use` | Middleware: access logging, CORS, trace-id propagation. |
| `server/use/cors` | The CORS handler implementation used by `server/use`. |

## General utilities

| Package | What it exports |
|---|---|
| `bufferpool` | Sized `sync.Pool`-backed byte-buffer pool. |
| `cache` | Generic `TTLCache[K,V]` with cleanup interval and max-entries options. |
| `codegen` | Fluent Go source-code generation builders (`Package`, `Function`, `If`, …). |
| `context` | Krateo request context: trace-id (`X-Krateo-TraceId`), per-request logger, access token, user config/info. |
| `deps` | Small dependency `Graph` with topological resolution. |
| `env` | Typed env readers (`String`, `Bool`, `Int`, `Duration`, `ServicePort`, …) with defaults. |
| `eventbus` | In-process publish/subscribe `Bus`. |
| `jqutil` | gojq evaluation helpers: `Eval`, `Extract`, `ForEach`, module loading, type inference. |
| `logger` | JSON `slog.Logger` factory with a service-name attribute. |
| `maps` | Nested-map access/copy (`NestedString`, `DeepCopyJSON`, `LeafPaths`, …). |
| `pgutil` | PostgreSQL connection-URL building and wait-for-ready pool creation (pgx). |
| `ptr` | Generic pointer helpers (`To`, `Deref`, `Equal`). |
| `shortid` | Short, unique, non-sequential URL-friendly id generation. |
| `wait` | Generic backoff retry `Until` / `UntilWithOptions`. |
| `e2e` | e2e-framework helpers for consumer test suites: namespaces, coverage, sign-up step. |

Compatibility note: within the v1 line, exported APIs may still move between minors
(e.g. the slogs→slog removal, the crdgen transpiler replacement) — this is an
internal platform library, and consumers pin exact tags precisely for this reason
(see [usage](./usage.md)).
