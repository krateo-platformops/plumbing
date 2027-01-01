---
type: Log
title: plumbing history
description: Curated chronological history of the plumbing library — notable changes, decisions and incidents, newest first. Release notes stay in git tags.
resource: github.com/krateo-platformops/plumbing
tags: [history]
timestamp: 2026-08-07T00:00:00Z
---

# History (curated, newest first)

- **2027-01-01 — helm4/engine: refused fields of objects and hooks are named together again, and nothing is written before (fix)**:
  Since `ownRender` (the entry below) the objects are checked when Helm builds them and the hooks when the revision is created, so a render with faults in both was refused with the objects only. A refusal of fields is now kept until the hooks are checked. One error names every object, in the order of the templates as in `helm4/v0.8.1`; inside one template the objects come in Helm's install order, before its hooks. Duplicates and a retry's changed Job template are still refused at once. What Helm does between the render and the revision waits for the checks: creating the release namespace, deleting the oldest revisions of a full history, marking a replaced one. Before, a refusal because of a hook left the namespace behind, or one old revision less. An object whose CRD a hook brings is left to the write again. `PostRenderer` says now that it runs several times: on the objects, and on each hook alone.

- **2027-01-01 — helm4/engine: what a chart's templates rendered arrives unchanged (fix)**:
  As soon as an action has a post-renderer, Helm 4 parses every document and writes it again through its YAML library, whatever the `PostRenderStrategy`. That added empty lines to a folded block (`>-`) with more-indented lines, so jq filters and CEL rules reached the cluster changed, and a release of Helm 3 got a new revision although nobody had touched it. The engine no longer gives Helm a post-renderer. `ownRender` completes Helm's text (the caller's post-renderer, then the checks) where Helm hands it to the Kubernetes client and to the storage, hooks included. It cuts the end of each document as Helm 3 did, so the stored text is the same with both majors. A render is known by its content, and creating the revision refuses a text that was not checked. The error of a refused render no longer begins with `error while running post render on files`; the typed errors are unchanged. A hook's fields are checked right before the revision is stored: on a direct first install a namespace of `CreateNamespace` can exist by then, as the files of `crds/` did before.

- **2027-01-01 — conditions: FieldsRefused is terminal (behaviour change)**:
  the composition-dynamic-controller will write it as Ready=False once it runs on Helm 4. `ready-reasons-tables.json` regenerated (`sha256:6e3396c7a5ab` to `sha256:be73abd25092`). Its table is not published yet, so the registry's cdc writer file does not declare the reason and the coverage check exempts it, until that file is re-pinned.

- **2027-01-01 — jwtutil: an optional `account_hash` claim (additive)**:
  The token can say which account signed in, as a hash of the issuer and the account's id. `NewAccountHash(issuer, id)` returns the lowercase hex SHA-256 of the issuer, a line feed and the id, both exactly as given, or `""` when either is empty or contains a line feed. `CreateTokenOptions.AccountHash` signs it and refuses anything but 64 lowercase hex characters; empty leaves the claim out, and the token is what it was. `UserInfo.AccountHash` carries it back, `""` when the claim is missing or malformed: neither makes a token invalid. Anyone who knows an issuer and an id can compute the value. Tests in `jwtutil/accounthash_test.go`. Minor release.

- **2027-01-01 — conditions: SecretReferenceRefused is terminal (behaviour change)**:
  core-provider writes it since 2.13.201 as Ready=False on CompositionDefinitions and KubernetesTargets, with verdict "failed". Under Ready=False every `IsTerminalReadyReason` caller, and helm4's wait, now stops on it. `ready-reasons-tables.json` regenerated (`sha256:bab6ecc7a648` to `sha256:6e3396c7a5ab`). The registry's core-provider CD writer file moves from 2.13.178 to 2.13.206.

- **2027-01-01 — helm4: a hook is waited for by its name (fix)**:
  Under `WaitHookOnly`, Helm 4 listed and watched the hook's whole kind in the namespace. A caller whose role allows only names could not install such a chart. Now the wait asks for one object by name, as Helm 3 did. The wait for deleted objects (a hook before its next run, an uninstall's objects) reads each object by name, once a second: only NotFound counts as gone, and at the time limit every object left is named. `Client.EnforceKube` takes the operation's context.

- **2026-12-29 — crdgen: what a then/else branch asks of the inside of an object is enforced (#325, stricter)**:
  `then: {properties: {caRef: {required: [name], properties: {name: {minLength: 1}}}}}` was dropped with a warning; now it is a rule of the CRD, at any depth. It reads the values as helm sees them (`Options.ValuesDefaults`), so the CRD is not stricter than helm. Each such property is a rule of its own: one that the apiserver refuses (cost, length, or the CRD's own default) is dropped alone, with a warning, and the rules from before stay as they were. A CRD generated again can get NEW RULES at the node that carries the `if`. A stored object that breaks one can then be refused at its next write, where so far only helm's rendering failed. A part that can't be expressed is still dropped and reported, now with its whole path (`property "caRef.name"`).

- **2026-12-29 — helm4/engine: a verdict says which permissions a role gained and lost, as in helm/v3 (additive)**:
  `helm.ObjectVerdict.Rules` is filled as `helm/v3` does since v1.158.0, and also for the roles that a chart's hooks write.

- **2026-12-29 — http/request: which object an error answer is about (additive, plumbing#371)**:
  `RequestOptions.ErrorDetails` makes `Do` return the `name`, `group` and `kind` of an error answer's `details` in `Status.Details`, so that a caller can tell a missing object from a missing address or kind. Nothing else of the details is returned, and without the option nothing changes.

- **2026-12-29 — kubeutil/observedclient: every write to chosen resources is reported (additive)**:
  `observedclient.New(dyn, observe, resources…)` returns a client that behaves as `dyn` and calls `observe` after each write to one of the resources, with the object before and after it. `Before` is filled only when the request was bound to the version that this client read, so it is never a guess. Dry runs and subresources are not reported.

- **2026-12-29 — kubeutil/rbacdiff, helm/v3: a verdict says which permissions a role gained and lost (additive)**:
  `rbacdiff.Of` and `rbacdiff.OfObjects` compare the rules of a Role or a ClusterRole before and after a write, in the audit library's format `access_permission`. `helm.ObjectVerdict.Rules` holds the result for the roles that `helm/v3` writes. It is nil when the change isn't known: a failed write, an uninstall (helm holds the object as rendered), a role above `MaxPermissions` (10,000 single permissions) or `MaxNames` (100,000 object names, counted once for each permission limited to them). `helm4/engine` follows with its next version.

- **2026-12-26 — helm4/engine: a refused chart schema names its fields, as in helm/v3 (additive)**:
  `*helm.ValuesSchemaError` with the same fields and the same text. In both, a `global` that is refused by `propertyNames` counts as `GlobalNotAllowed` too.

- **2026-12-26 — helm/v3: a strict Build decodes an OpenAPI document once, not on every pass**:
  Before each Build, Helm asks for every kind whether the API server checks unknown fields itself. The documents were kept, but every pass decoded them again under a lock of the whole process, so concurrent passes waited for each other. The answer "yes" is now kept with the hash of its document (`fieldsupport.go`). The root document is still read for every Build, so a changed document is asked again at once.

- **2026-12-26 — helm/v3: a refused chart schema names its fields (additive)**:
  A failure of `values.schema.json` is now a `*helm.ValuesSchemaError`: `Fields` has a JSON pointer and a kind of fault (`wrongType`, `missing`, `notAllowed`, …) for each, `Total` how many there are (core-provider#1085). `errors.Is(err, ErrValuesSchema)` and the text are unchanged. Helm's check still decides; after a refusal the new package `valuesschema/refused` evaluates the same schema once more to learn where, and opens no address for it. A path holds only names that the schema declares and ends at the parent of a key that somebody chose. When the schema can't be evaluated, the list is empty. `GlobalNotAllowed` says apart that the chart refuses the key `global`, which Helm adds itself for a subchart. The check stops at the first chart that refuses, so the list is about that chart. `helm4/engine` follows once its `go.mod` can require this version.

- **2026-12-26 — helm4/engine: objects of another release are named, and a release forgets an object that is gone (additive)**:
  The engine now does what `helm/v3` does since v1.152.0: `Foreign` and `ForeignUnread` (core-provider#1075), `GoneDeletions` (core-provider#1083). One difference: the engine doesn't write over an object that it couldn't read, so such a pass fails, and its result counts the object.

- **2026-12-26 — helm4: `Client.Takeover` is gone (breaking, nobody calls it)**:
  `Takeover`, `TakeoverConfig`, `ConvertManagedFields`, `ErrSourceManagersRequired`, `ErrTargetManagerRequired` and `ReasonThirdPartyHelmManager` are
  removed. They moved every field of an old manager's entry, also what another program wrote under the same name. `helm4/engine` does the takeover as
  part of its upgrade, and only for what the chart drops.

- **2026-12-26 — kubeutil/errortext: fixed words that name objects (additive)**:
  `Newf` and `Withf` are `New` and `With` with a place, `{}`, for each argument: `Withf(err, "reading {} on the target", Of(obj))`. `Of` accepts a closed set of types: `Object`, `NamespacedName` or a list of them (at most ten, then "and N more"), `GroupKind`, `GroupVersionKind`, `GroupResource`, `GroupVersionResource`, a chart `File`, an integer, a duration. A string does not build. A sentinel made with `New` has a `Withf` method: `errors.Is` finds the sentinel and the cause. A place without an argument is shown as "?".

- **2026-12-26 — helm/v3: a release forgets an object that is gone and no longer rendered (additive)**:
  `Reconcile` counted what it deletes and what stays because of `helm.sh/resource-policy: keep` as a change, but not an object that something else had already deleted. No revision was written, and the stored manifest listed the object until the next change (core-provider#1083). It counts now, and `ReconcileResult.GoneDeletions` names it. A 404 for a path that nobody serves doesn't count, and an object that can't be read stays in the release.

- **2026-12-25 — helm/v3: objects that another release owns are named (additive)**:
  With `TakeOwnership`, Helm takes over an object that carries another release's ownership marks and says nothing (core-provider#1075). `OperationResult.Foreign` (install, upgrade, rollback) and `ReconcileResult.Foreign` now list such objects with the release the marks named before the write. Two releases that render the same object are both told: the one that takes it by its operation, the one that lost it by its next `Reconcile`. No extra request, and nothing is refused. The marks do not say whether the other release still exists; the caller asks. An object without both marks is nobody's and is not listed. `ReconcileResult.ForeignUnread` counts the objects whose owner the pass could not read, so an empty list is not taken for "nothing shared".

- **2026-12-25 — kubeutil/dynamicwatch: a watch can be ended (additive)**:
  `Registry.Unwatch(ctx, gvk)`. A watch on a Kind whose CRD was deleted retried for the life of the process and logged an error each time (plumbing#240). `Unwatch` removes the informer from the cache; `EnsureWatch` registers the Kind anew when it comes back. The cache is shared: call it only when the Kind is gone or nobody else watches it. Nothing changes for a caller that doesn't use it.

- **2026-12-25 — kubeutil/errortext: one short, uniform text for an error (additive)**:
  New package. `Wrap(err, Object{…}, "create")` gives an error whose text names the step, the object, the HTTP code, the reason and the fields the API server objected to; errors that aren't API errors are named by class (timeout, DNS, TLS, a chart template with its line, …). The text is at most 1024 bytes and the same for the same fault. `errors.Is`, `errors.As` and the `apierrors` predicates answer as for the original error. `With` adds fixed words, `New` makes an error of fixed words, `PublicStatus` does the same for a `metav1.Status`. Options: `WithPolicyTexts`, `WithPolicyHint`. `FullText` and `Diagnosis` return more only where a program calls them. `compositionrbac` uses the package for a refused Namespace patch.

- **2026-12-25 — helm/v3/tracer: the request log has the same fields as the other request loggers**:
  With `ActionConfig.Verbose`: method, host, path, content type, status and duration. `GetResources` is unchanged.

- **2026-12-24 — helm/v3: a release forgets an object only when the API server says its kind is gone**:
  Before a pass, before an upgrade from a failed revision, and when a failed install is retried or a failed release is healed, documents whose kind the cluster doesn't serve are dropped from the stored manifest. Any error of the REST mapper counted as "not served", and a mapper says "no match" also when the discovery of that one group failed, as for an aggregated API whose server is down for a moment. The release then forgot an object that was there, and a later upgrade that no longer renders it didn't delete it (#352). Now the API server is asked for the group version, uncached: only its 404 or a list without the kind drops a document. BEHAVIOUR: while such an API can't answer, the operation fails with "asking whether … is served" and changes nothing. One more request, and only for a kind the mapper doesn't know. Tests in `helm/v3/sanitize_test.go` and `TestEnvtest_ReconcileForgetsNothingWhileAnAPIIsDown`.

- **2026-12-24 — helm/v3: what Reconcile creates carries Helm's ownership marks**:
  An object that the merge of `Reconcile` or the heal of a failed release creates now has `app.kubernetes.io/managed-by: Helm` and the `meta.helm.sh/release-*` annotations from the start. Until now it had none. When the stored release did not name the object yet (its kind is served only now, or a `lookup` has an answer only now), the upgrade that follows failed with `invalid ownership metadata`; with `TakeOwnership` it passed, but a custom resource stayed unmarked until the revision after that one. `helm4` already sets them.

- **2026-12-24 — helm4/engine: plumbing/helm's client on Helm 4, first part**:
  The new package `helm4/engine` implements `helm.Client` with Helm 4: install, upgrade, rollback, uninstall, template, get, list and history, with the same configs, results and typed errors as `helm/v3`. `Reconcile`, `InstallConfig.RetryFailed` and `SettleInterruptedInstall` are not in it yet and are refused with `ReasonNotYet`; no consumer can move before they are there, so no `helm4` tag follows from this change.

  What differs from `helm/v3` is listed in the package comment. Three things a port would otherwise change without a word: `ListReleases` without a state mask still returns deployed and failed releases (Helm 4's own default is every state); a `null` in a rendered object is stored as a create would store it (a server-side apply refuses some of them); an undeclared field is found before the first write, with the cluster's published schemas (`helm4.Schemas`), so an upgrade fails whole and not halfway. Every field of every config is honoured or refused, and a test walks the structs to keep it so. CI runs the engine's tests in three jobs: unit, API server (34, counted) and kind.

- **2026-12-24 — helm/v3: a rollback can leave out what the cluster no longer serves (additive)**:
  Helm's rollback builds every object of the latest revision and of the one it rolls back to before it writes, and a single kind that is not served fails it. An upgrade that was interrupted after it had removed a CRD could therefore never be rolled back, and every attempt left another `pending-rollback` revision. With the new `RollbackConfig.LeaveOutUnserved` such objects are left out: not written and not deleted, also where the other revision names them at a version that is served, since Helm matches objects without the version. `OperationResult.NotServed` lists them, and the new revision's manifest still names them. Only the API server's own answer for the group version counts as "not served"; one that can't be had, as for an aggregated API whose server is down, fails the rollback before a revision is created. A rollback hook of a kind that isn't served still fails it too. Off by default: a caller that doesn't set it sees no change. Tests in `helm/v3/rollbackunserved_test.go` and `rollbackunserved_envtest_test.go`.

- **2026-12-24 — crdgen: an `allOf` keeps `required`, and no lost constraint goes unreported**:
  `required` in an `allOf` member that declares no fields of its own, e.g. `allOf: [{required: [a]}]`, was lost without a warning: the API server accepted an object the chart's schema refuses, and the error came only when Helm rendered the chart. It is now carried whenever the merged node is an object (plumbing#347). Everything else a merge can't carry (the type and limits of a string or list, `minProperties`, `additionalProperties`, …) is reported as `ConstraintDropped`, naming the part and its keywords, and so are value constraints and `required` on a node without a type or fields (plumbing#344). A chart can show such a warning for the first time: the constraint wasn't enforced before either. A node that itself declares both a map (`additionalProperties` with a schema) and an `allOf` part with fields no longer has its other keys pruned; without the map on the node itself they were kept before too.

- **2026-12-24 — helm4: requires plumbing v1.149.2**:
  `helm4/go.mod` moves from root v1.141.0 to v1.149.2, and with it to `golang.org/x/net` v0.64.0. Of the root packages `helm4` uses, `conditions` is unchanged in between except for test data, and `valuesschema` reads the subchart archives of a chart within Helm's limits (v1.149.0).

- **2026-12-24 — dependencies: golang.org/x/net v0.64.0, toolchain go1.26.12**:
  Security updates: GO-2026-7051 and GO-2026-7052 are fixed in `golang.org/x/net` v0.64.0 and in the standard library of Go 1.26.12 and 1.27.5. The `toolchain` line only decides what this repository is built and scanned with; a consumer gets the standard library of its own toolchain, so it checks its own `go.mod` and builder image. No code change. The provenance test signs with `github.com/ProtonMail/go-crypto`, as Helm does since 3.22, since `golang.org/x/crypto` v0.60 no longer carries `openpgp`.

- **2026-12-24 — crdgen: an authored CEL rule on a node without a type is never lost silently**:
  A CRD can't hold an `x-kubernetes-validations` rule on a node without a `type`: the apiserver builds no CEL type for it and refuses the rule. crdgen left such a rule out without a warning, and beside an `allOf` or a union of divergent shapes it kept the rule and the generation failed with an internal error (plumbing#316). Now the rule is dropped with one `ConstraintDropped` warning naming the node and the rule (so `Options.Strict` refuses the schema), in all three cases, for spec and status. BEHAVIOUR: the root of the spec or status always becomes an object, so a rule on a root without a `type` is now carried; if it doesn't compile there, the generation fails, as it does for a root with `type: object`. Giving the node a type is what makes the rule enforced. Tests in `crdgen/untyped_cel_test.go`.

- **2026-12-24 — helm/getter: every source has the size limit, with the same error**:
  An OCI chart or provenance layer above `MaxResponseSize` (100 MiB), read whole for a pinned digest, an archive digest or its provenance, and an archive whose digest is verified, failed with an error of its own text. They now wrap `ErrResponseTooLarge`, as HTTP(S) does since v1.149.0, so a caller can stop asking again. A cached signed chart above the limit counts as not cached; before, it was read cut off. An OCI chart asked for by tag alone had no limit at all: a layer whose manifest states more is now refused before it is requested, and the stream ends with the same error when more arrives than the limit, never with an end of file. The stream can no longer be cast to an `io.Seeker`, which it was with some registries only.

- **2026-12-23 — Helm 3.22.2 and Helm 4.3.3 (dependencies)**:
  `helm.sh/helm/v3` goes from v3.20.2 to v3.22.2 and, in the nested module `helm4`, `helm.sh/helm/v4` from v4.3.2 to v4.3.3, the current releases of both lines. Helm 3.22 brings the Kubernetes libraries from v0.35 to v0.37.1 in the root module, and with them `sigs.k8s.io/controller-runtime` from v0.22.3 to v0.25.2 (older ones don't compile against client-go v0.37), so a consumer moves with both. No change to this library's API. **What a consumer can notice:** Helm no longer follows a `$ref` in a chart's `values.schema.json` that leaves the document (`http`, `https` or `file`), so such a chart now fails its values validation and has to carry the schema itself (`$ref: "#/..."` works as before); a chart with its dependencies may have at most 50,000 archive entries, 300 MiB unpacked in all and 30 levels of dependencies. Helm's `Update` also stopped failing on a live object the stored release doesn't list; `helm/v3` still adopts it first, with the rendered object as the original, so the outcome is the same. `valuesschema` reads the subchart archives of a chart within the same limits as Helm (300 MiB in all, 5 MiB for one file, 50,000 entries, 30 levels), one budget for the whole tree, and takes no entry name longer than 4,096 bytes; tests in `valuesschema/limits_test.go`. Comments that say "measured against helm v3.20.2" keep that version: they name what was measured, and the tests that pin those behaviours (`TestObjectVerdicts`, `TestReconcilePartialApplyVerdicts`, the values-schema and rendering tests) run against the new one.

- **2026-12-23 — jwtutil: an optional `authentication_methods` claim (additive)**:
  `CreateTokenOptions.AuthenticationMethods` (`[]string`) is signed as `authentication_methods`: how the person signed in, as the issuer verified it. `KrateoClaims.AuthenticationMethods` carries it back through `ValidateClaimsWithKeySource`. The names are the issuer's own, so the claim isn't called `amr`, whose values RFC 8176 defines. A reader can tell three cases apart: methods stated, no claim (the token doesn't say, never "no second factor"), and `Unreadable()` for anything but a list of one or more non-empty strings. None of them makes a token invalid: with a plain `[]string` a value of the wrong type would fail the decoding of the whole token, and everybody would get a 401. Empty leaves the claim out, and the token is what it was. Tests in `jwtutil/methods_test.go`. Minor release.

- **2026-12-24 — helm/getter: a response above the size limit is an error**:
  A chart or repository index over HTTP(S) larger than `MaxResponseSize` (100 MiB) was cut off at the limit without an error, and failed later as a damaged archive. `Get` now fails with the new `ErrResponseTooLarge`, at once when the server states such a length. The buffer starts at 1 MiB at most and grows with what arrives. The test that sent 100 MiB through a local server and sometimes ended in `unexpected EOF` is gone; the limit is tested on the reading itself (#221, #253).

- **2026-12-22 — endpoints: valid-after, the one comparison for "end this sign-in now" (additive)**:
  `ValidAfterAnnotation` (`authn.krateo.io/valid-after`, RFC 3339, whole seconds, UTC) on a person's Secret is the moment before which none of the person's tokens counts (authn#260). `CheckValidAfter(sec, iat)` returns `ValidAfterCurrent`, `ValidAfterEnded`, `ValidAfterUnreadable` or `ValidAfterNoSecret`, so a caller can answer and log each differently: a token counts when its `iat` is NOT BEFORE the annotation (the same second counts); no annotation is no limit; an annotation that does not parse is refused (`Unreadable`); an annotation and no `iat` is `Ended`; a nil Secret is its own case and the caller decides. `iat` is a `time.Time` (the zero time for none): jwtutil's `KrateoClaims.IssuedAt` is a `*jwt.NumericDate` that keeps a fraction of a second, and the comparison uses the full instants, never a truncation. It reads any Secret of the person: the session Secret under both of its names and the step-up Secret. `FormatValidAfter(t)` rounds up to the next whole second (a time on a second stays) and formats it in UTC; `LaterValidAfter(existing, candidate)` returns the later of two stored values in that form so a valid-after never moves back, and an error (keep what you have) when either does not parse. Tests in `endpoints/validafter_test.go`: the same second, one second before and after, time zones, fractions, garbage, empty, no `iat`, never moving back; they fail with `Before` changed to `!After` (which would void the same second). Minor release.

- **2026-12-18 — jwtutil: an optional `auth_time` claim (additive, one validation refusal)**:
  `CreateTokenOptions.AuthTime` (a `time.Time`) is signed as the OIDC `auth_time` claim, a NumericDate in whole seconds, when it is non-zero; `KrateoClaims.AuthTime` (`*jwt.NumericDate`, `json:"auth_time,omitempty"`) carries it back through `ValidateClaimsWithKeySource`. With the zero time the claims are byte-identical to v1.144.0 (golden test `TestCreateTokenWithoutAuthTimeIsUnchanged`). It is for a token that must state when the person last authenticated at the identity provider, taken from the identity provider's verified ID token, never from `iat`, and it is never clamped or rewritten. ONE rule, on both sides: `auth_time` may be at most the 5s validation leeway after the token's `iat` (the leeway absorbs clock skew between the identity provider and authn). `CreateToken` refuses a later `AuthTime`; the validator returns `ErrTokenInvalid` for a token whose `auth_time` is more than 5s after its `iat`, or that has an `auth_time` and no `iat`. No token authn issues today carries `auth_time`, so none changes. Tests in `jwtutil/authtime_test.go`: absent when zero, present when set, round trip, and on both paths (`CreateToken`; `ValidateClaimsWithKeySource` with a hand-signed token whose signature and `exp` verify) 3s of skew accepted, exactly +5s accepted (exact on the validator side, where `iat` is signed), 6s refused (7s on the `CreateToken` side, whose `iat` is read inside the call); each case's time is taken inside its subtest. The tests fail with either check removed, and the validator ones with the leeway at zero. Minor release.

- **2026-12-17 — jwtutil: validation accepts RS256 only (behaviour change)**:
  `ValidateClaimsWithKeySource`, and so `Validate` and `ValidateWithKeySource`, parse with `jwt.WithValidMethods([]string{"RS256"})`, and the keyfunc checks the method is RS256 itself. The doc comments said only RS256 was accepted, but the keyfunc tested for the RSA family, so RS384 and RS512 tokens signed with the published key validated (measured by a downstream owner). BEHAVIOUR: a token signed RS384, RS512, PS256, HS256 or `none` is now `ErrTokenInvalid` (401), never `ErrKeyUnavailable`; previously RS384 and RS512 signed with the published key were accepted. authn signs RS256 only (`CreateToken`), so no legitimate token changes. Test `TestValidateAcceptsRS256Only` in `jwtutil/validate_test.go`; the RS384 and RS512 cases fail with the option and the stricter check removed. Minor release.

- **2026-12-17 — jwtutil: validation requires exp (behaviour change)**:
  `ValidateClaimsWithKeySource`, and so `Validate` and `ValidateWithKeySource`, parse with `jwt.WithExpirationRequired()`: golang-jwt v5 accepts a correctly signed token with no `exp` unless asked, so a never-expiring token would have validated at every hop. BEHAVIOUR: a token without `exp` is now `ErrTokenInvalid` (401), not `ErrKeyUnavailable` or `ErrTokenExpired`; any consumer that validates through jwtutil (every hop) refuses it from the version that carries this. authn always sets `exp` (`CreateToken` sets ExpiresAt = now + Duration), so no token it issues is refused. `CreateToken` also refuses `Duration <= 0` (it minted an already-expired token before). Tests in `jwtutil/validate_test.go` (`TestValidateRequiresExp`, `TestCreateTokenDuration`); the no-exp case fails with the option removed. Minor release.

- **2026-12-17 — conditions/registry: the core-provider writer is re-pinned from commit a912b023 to tag 2.13.178 (test data only)**:
  `conditions/registry/sources.json` replaces the temporary `commit` pin (`a912b02366255ba26f5171dba304801ed0361eac`, #319) with `tag: 2.13.178`, the first core-provider release carrying core-provider#938 (`CompositionCRDTooLarge`, sinceVersion 2.13.178). The bytes are unchanged: sha256 `8dd8eb9c084c153ef38ee611b116e32cfde0786e03662741cc9670ddca47fcc3` at both refs, so `go generate` rewrote no writer file. No commit pin remains. The conditions tables do not move; no tag.

- **2026-12-16 — helm/v3: the merge leaves a manifest's `status` out when the kind has a status subresource (behaviour change)**:
  A manifest that carries a top-level `status` for a kind with a status subresource (the Gateway API CRDs render `status: {acceptedNames: {kind: "", plural: ""}, conditions: null, storedVersions: null}`) made the three-way patch non-empty on every pass: the apiserver ignores `status` on an update or a patch of the main resource, so live never matched it. Reconcile PATCHed the object on every pass, and every admission webhook ran for nothing (plumbing#322). BEHAVIOUR: `withoutStatusSubresource` (`helm/v3/statussubresource.go`) takes `status` out of the stored manifest's object and the render's object, never out of live, when discovery lists `<resource>/status` for the target's kind at the version being patched; the merge then neither sets nor deletes the status the controller writes. It runs on every merge path, after `withoutAggregatedRules` and before anything reads the lists, so the drift check (`undriftedTargets`), the owned-field masks, the verdicts and the patch helm sends read one status-less view: Reconcile (reconcile.go 4.75), the heal of a failed release (healfailed.go), the retry of a failed install (retryfailed.go) and the upgrade of a release whose latest revision failed (appliedrecord.go). The Objects are replaced by stripped deep copies, so the stored release manifest keeps the status block the chart renders. An object the merge CREATES is sent exactly as rendered, on every path, because create is not update: some kinds with a status subresource keep `status` on create (Node: nodeStrategy's PrepareForCreate allows all fields, status included). Each path knows what is live from a read it already makes (Reconcile step 4 and the heal's `readLive`, the failed-install retry's `readLive`); the upgrade-from-failed path reads live only for a target it would strip, and a read that is not a success leaves the object as rendered. A kind without the subresource keeps its `status` (an ordinary field the chart owns). When discovery cannot answer (it fails, or the GroupVersion or the kind is not listed) nothing is stripped, as before. No list of kinds. Discovery comes from the client's discovery cache (the shared one with `WithCachedClients`); it is asked only when an object carries a `status`, once per GroupVersion, and a settled pass against a CachedClients adds no request (the same GETs, counted at the transport, before and after). Tests: `helm/v3/statussubresource_test.go` (unit) and `helm/v3/statussubresource_envtest_test.go` (real apiserver, request bodies counted at the transport); against the previous code a settled pass sends 1 PATCH to such a CRD and every merge path sends the `status` in its patch body. A Node with a `status` that the merge re-creates keeps it on all four paths (one test per path).

- **2026-12-16 — helm4: requires plumbing v1.141.0, the wait fails fast on CompositionCRDTooLarge**:
  `helm4/go.mod` moves from root v1.136.0 to v1.141.0 (#319). Root v1.141.0 adds `CompositionCRDTooLarge` to the terminal table (37 rows, 26 needing False; tablesDigest `sha256:8280556a23f6632d919f36f4aea79ea087484700c1ef5adc6a48a15157be964c`). helm4's Krateo status reader calls `conditions.IsTerminalReadyReason`, so BEHAVIOUR: a child at Ready=False/CompositionCRDTooLarge now reads as Failed and the wait fails fast instead of running to the timeout; at Ready=Unknown it still waits. The root versions in between (v1.137.0 to v1.140.0) reach helm4 consumers through this require too. Test `TestKrateoStatusCompositionCRDTooLargeFailsFast` in `helm4/wait_test.go`; it fails against v1.136.0.

- **2026-12-16 — conditions: CompositionCRDTooLarge is terminal when False (behaviour change)**:
  `CompositionCRDTooLarge` joins `terminalReadyReasons` with NeedsFalse true (37 rows, 26 needing False, 11 any non-True status).
  core-provider (unreleased, core-provider#880, PR #938) writes it on CompositionDefinitions as Ready=False when the CRD generated from the chart's `values.schema.json` exceeds the write budget; its table has verdict "failed", clearance "indefinite", so it clears only by shrinking the schema or deleting the definition. BEHAVIOUR: helm4's wait and every `IsTerminalReadyReason` caller fail fast on it under Ready=False; under Unknown it stays non-terminal. `conditions/ready-reasons-tables.json` regenerated; tablesDigest `sha256:3786d1c297ab71e4080fce5a4044df13665db6c71ff9215d9959dd6b4e08ebba` becomes `sha256:8280556a23f6632d919f36f4aea79ea087484700c1ef5adc6a48a15157be964c`. No release carries the row yet, so `conditions/registry/sources.json` pins the core-provider CD writer file at core-provider commit `a912b02366255ba26f5171dba304801ed0361eac` (sha256 `8dd8eb9c084c153ef38ee611b116e32cfde0786e03662741cc9670ddca47fcc3`) through the new `commit` field (exclusive with `tag`, 40 lowercase hex; the shape check refuses both, neither and a malformed SHA). Temporary: re-pin to the first core-provider tag carrying that commit with the same sha256. Only one row moved against the vendored 2.13.164 copy: the new `Ready/False/CompositionCRDTooLarge` (undetermined `[outside, spec]`).

- **2026-12-08 — conditions/registry: rest-dynamic-controller writer file refreshed to oasgen-provider 1.12.0 (test data only)**:
  `conditions/registry/writers/rest-dynamic-controller.json` moves from oasgen-provider 1.9.0 to 1.12.0 via `go generate` (sha256 `b6920b587e7d3b6e012a8d12f896f54c565bcd1d7b30852f366a92d55d7fe490`). Ready rows unchanged (16); `_undetermined` unchanged (11). Two new non-Ready rows: `RequestBodyAddressable/False/SpecFieldNotSendable` and `UpdateBodyComplete/False/UpdateBodyFieldsUnsendable` (both clearsBy spec). The conditions tables do not move.

- **2026-12-08 — crdgen: a non-integer status.observedGeneration is refused, an untyped one replaced (#298, behaviour change)**:
  BEHAVIOUR CHANGE for crdgen callers, for a managed resource. A concrete non-integer `status.observedGeneration` now fails generation with `*ConventionConflictError` (fields `Path`, `Type`); it was kept, with a `KindConventionConflict` warning, and the CRD then installed but rejected every status write of an int64 generation. An untyped declaration is replaced by `{type: integer, format: int64}` with the new warning kind `KindConventionReplaced` (does not lose enforcement). An integer declaration is kept and an absent one injected, as before. Matching is case-sensitive: only the exact key `observedGeneration` under status. `KindConventionConflict` stays exported but is deprecated and no longer emitted. oasgen-provider and core-provider reviewed it and filter the reserved name before composing, so neither can reach the refusal. Tests in `crdgen/observedgeneration_test.go`; the refusal and replacement tests fail against the old logic.

- **2026-12-08 — crdgen: condition items declare observedGeneration, as metav1.Condition (#297)**:
  Every crdgen-generated CRD gains optional `status.conditions[].observedGeneration` (int64, minimum 0), as in `metav1.Condition`. Before, the items did not declare it and the apiserver pruned it on every write, though writers set it. NEW CONSTRAINT path `status.conditions[].observedGeneration` minimum 0. Additive: stored objects cannot carry the field, because it was pruned. `status.observedGeneration` remains the freshness signal, and helm4's wait is unchanged. Test `TestConditionItems_DeclareObservedGeneration` in `crdgen/observedgeneration_test.go`; it fails without the change.

- **2026-12-08 — conditions/registry: the shape check refuses non-Ready rows in `reasons` (test-only)**:
  `checkShape` now reports a violation for any row in a writer file's top-level `reasons` whose `type` is not `Ready`; schema v1 keeps `reasons` to Ready rows and puts other condition types in `_nonReadyRows`. Before, such a row was silently skipped by the consistency and coverage checks (those skips stay as defence in depth). All six vendored writer files already comply. Bite test in `checks_fixtures_test.go`.

- **2026-12-08 — helm4: requires plumbing v1.136.0, the wait fails fast on ChartDigestNotEnforceable**:
  `helm4/go.mod` moves from root v1.135.0 to v1.136.0 (#294). Root v1.136.0 adds `ChartDigestNotEnforceable` to the terminal table (36 rows, 25 needing False; tablesDigest `sha256:3786d1c297ab71e4080fce5a4044df13665db6c71ff9215d9959dd6b4e08ebba`). helm4's Krateo status reader calls `conditions.IsTerminalReadyReason`, so BEHAVIOUR: a child at Ready=False/ChartDigestNotEnforceable now reads as Failed and the wait fails fast instead of running to the timeout; at Ready=Unknown it still waits. Test `TestKrateoStatusChartDigestNotEnforceableFailsFast` in `helm4/wait_test.go`; it fails against v1.135.0.

- **2026-12-08 — conditions/registry: core-provider 2.13.164 (test-only)**:
  `conditions/registry/writers/composition-dynamic-controller.json` and `core-provider.json` are refreshed from 2.13.163 to 2.13.164
  (sha256 `671dd702d321b0427a2849cb3d765ee2cc24fae35f2b06a44b3276ac05a611e8` and `744ad6f77ca817019f795814de4cf3da160265e1383587ed75a6a6b26ba12a9c`, recorded in `sources.json`).
  composition-dynamic-controller: `CreateWithheldByPolicy` becomes undetermined `[metadata, outside]`. core-provider: new row `ChartDigestNotEnforceable`
  (undetermined `[outside, spec]`), `SchemaDefaultContradiction` becomes undetermined `[outside, spec]`, `ValuesSchemaMissing` routes gain `spec`, two `why` texts are edited.
  Landed with the terminal row of the same name because the registry's two-way check needs both. Closes plumbing#291.

- **2026-12-08 — conditions: ChartDigestNotEnforceable is terminal when False (behaviour change)**:
  `ChartDigestNotEnforceable` joins `terminalReadyReasons` with NeedsFalse true (36 rows, 25 needing False, 11 any non-True status).
  core-provider 2.13.164 (core-provider#846, which enforces `spec.chart.digest`) writes it on CompositionDefinitions as Ready=False
  when the definition pins a digest the controller image cannot enforce, or a follower's digest disagrees with its owner's; its
  table has verdict "failed", clearance "indefinite", routes [outside, spec] and no controller route, so it clears only by outside
  action. BEHAVIOUR: helm4's wait and every `IsTerminalReadyReason` caller now fail fast on it under Ready=False instead of running
  to the timeout; under Unknown it stays non-terminal. The registry vendors the 2.13.164 writer files in the same PR (see the entry above). `conditions/ready-reasons-tables.json` regenerated; tablesDigest
  `sha256:051c4ccba18f30b7e14c17f20c10ea7c8f1e76ab36463459cbd168f81045926e` becomes
  `sha256:3786d1c297ab71e4080fce5a4044df13665db6c71ff9215d9959dd6b4e08ebba`. Closes plumbing#291.

- **2026-12-07 — conditions/registry: unstructured-runtime v1.50.0 (test-only)**:
  `conditions/registry/writers/unstructured-runtime.json` is refreshed from v1.49.0 to v1.50.0 (sha256 `0b91aa7ee80882204f1726553ae47be0c719f0ea1c7da89249e816307e8b99ed`, recorded in `sources.json`). One row changes: `CreateWithheldByPolicy` becomes undetermined `[metadata, outside]`. It ships together with the runtime fix krateo-platformops/unstructured-runtime#183 (under observe-only, the refusal now retracts once the resource is observed). The registry tests pass unchanged; no behaviour change. Refs plumbing#291.

- **2026-12-07 — conditions/registry: provider-runtime v1.34.0 (test-only)**:
  `conditions/registry/writers/provider-runtime.json` is refreshed from v1.33.0 to v1.34.0 (sha256 `d48119e4bd2d262a1a1887a1b49c841c7465089921289d1883b197f070e3486e`, recorded in `sources.json`). One row changes: `CreateWithheldByPolicy` becomes undetermined `[metadata, outside]` (outside: under an observe-only policy the resource is created outside Krateo and then observed; metadata: the management-policy annotation is edited). The registry tests pass unchanged; no behaviour change. Refs plumbing#291.

- **2026-12-07 — conditions/registry: the Ready-reason registry and its tests (test-only, no behaviour change)**:
  `conditions/registry/` holds one schema-v1 file per writer, each a byte-identical copy of the table the writer released:
  composition-dynamic-controller and core-provider (core-provider 2.13.163), rest-dynamic-controller (oasgen-provider 1.9.0),
  unstructured-runtime (v1.49.0), provider-runtime (v1.33.0) and alert-provider (0.2.93); 77 rows. `sources.json` records repo, tag, path and
  sha256 of each; `go generate ./conditions/registry` (network, maintainers only) refreshes them. Hermetic tests check provenance, schema v1 and the
  `_undetermined` amendments, agreement with `IsTerminalReadyReason` and `IsDeliberateReadyReason`, no row repeated across writers, and that every
  reason of the terminal and deliberate tables is declared by a writer (exempt: `TerminalByDesign`, a convention any child declares). Nothing is exported. plumbing#278.

- **2026-12-06 — conditions: DispatchedButNotObserved is not terminal (behaviour change)**:
  the row is removed from `terminalReadyReasons` (35 rows, 24 needing False, 11 any non-True status). rest-dynamic-controller keeps observing after the escalation and a later pass that finds the correlation token sets Available with no edit (oasgen-provider `dispatch.go`, observeDispatch, at main cf01a0ef), so it is converging by the table's own criterion. BEHAVIOUR: helm4's wait and every `IsTerminalReadyReason` caller no longer fail fast on it. `conditions/ready-reasons-tables.json` regenerated; new tablesDigest `sha256:051c4ccba18f30b7e14c17f20c10ea7c8f1e76ab36463459cbd168f81045926e` (previous `sha256:307177fb925bfddc768e4d90274fcd0c4447de8c0b80fe718875be27b1346d6a`). plumbing#287.

- **2026-12-06 — helm4: requires plumbing v1.135.0, the wait no longer fails fast on DispatchedButNotObserved**:
  `helm4/go.mod` moves from root v1.134.0 to v1.135.0 (#287, #288). helm4's Krateo status reader calls `conditions.IsTerminalReadyReason`, so a child at Ready=False/DispatchedButNotObserved now reads as InProgress and the wait keeps waiting, instead of failing fast: rest-dynamic-controller keeps observing after it escalates and clears the reason with no edit when the correlation token appears. Test `TestKrateoStatusDispatchedButNotObservedStillWaits` in `helm4/wait_test.go`; it fails against v1.134.0.

- **2026-12-06 — helm4: requires plumbing v1.134.0, the wait fails fast on six more reasons**:
  `helm4/go.mod` moves from root v1.132.0 to v1.134.0 (#285, #278). helm4's Krateo status reader calls `conditions.IsTerminalReadyReason`, so its wait now reads `ChartUnreadable`, `ScaledToZeroUndeclared`, `ControllerRolloutFailed`, `ControllerNotRunning` and `ServedVersionRefused` at Ready=False as Failed, and `ChildrenForbidden` under any non-True status (Unknown included), instead of running to the timeout. Those five under Ready=Unknown, and Ready=False/Unavailable, still wait. Tests added in `helm4/wait_test.go`.

- **2026-12-06 — conditions: six permanent core-provider causes are terminal (behaviour change)**:
  `ChartUnreadable`, `ScaledToZeroUndeclared`, `ControllerRolloutFailed`, `ControllerNotRunning` and `ServedVersionRefused`
  join `terminalReadyReasons` (36 rows with ChildrenForbidden, 25 needing False, 11 any non-True status), the five each with NeedsFalse true. core-provider#834
  split them out of the CompositionDefinition's Ready=False/Unavailable; core-provider's table has each as verdict "failed",
  clearance "indefinite". `ChildrenForbidden` (NeedsFalse false, so terminal under any non-True status; the
  composition-dynamic-controller writes it as Ready=Unknown when its own ServiceAccount was refused a child read, a defect in
  the RBAC Krateo generates; core-provider#851) joins them. BEHAVIOUR: helm4's wait and every `IsTerminalReadyReason` caller now fail fast on these five under
  Ready=False (ChildrenForbidden under Unknown too), instead of running to the timeout; under Unknown they stay non-terminal. Reader before writer: this lands before the
  core-provider release that writes them. `conditions/ready-reasons-tables.json` regenerated; new tablesDigest
  `sha256:307177fb925bfddc768e4d90274fcd0c4447de8c0b80fe718875be27b1346d6a`. plumbing#278.
- **2026-12-06 — conditions: the terminal and deliberate tables are published as `conditions/ready-reasons-tables.json`**:
  generated by `go generate ./conditions/...` (`conditions/internal/gentables`, from `TablesJSON`), so a non-Go reader reads the
  authoritative sets at a pinned tag. Shape: `{"schemaVersion":1,"source":{"module","package"},"tablesDigest","terminal":[{"reason","needsFalse"}],"deliberate":[{"reason","status"}]}`,
  rows sorted by reason (byte order), `needsFalse` and `status` always explicit, 2-space indent, trailing newline. `tablesDigest` is
  "sha256:" + lowercase hex of the SHA-256 of the compact JSON of `{"terminal":[...],"deliberate":[...]}` (those two keys, in that
  order, rows sorted). No version or commit field: the file is committed before its tag exists. Tests pin that the file equals the
  generated bytes (drift fails with the go generate command), the digest, the counts (30 terminal: 20 needing False, 10 any; 4
  deliberate), disjointness and the five top-level keys. plumbing#283.
- **2026-12-06 — helm4 requires plumbing v1.132.0 (behaviour change: False/Unavailable waits)**:
  helm4's require moves v1.129.0 to v1.132.0. BEHAVIOUR: a Krateo CR at Ready False/Unavailable (or Unknown/Unavailable)
  now reads InProgress, so the wait runs to the timeout instead of failing fast. It also picks up the
  ManagementPolicyInvalid and DeletionPolicyInvalid terminal rows (Failed when False, v1.130.0) and
  `conditions.ReasonNotObserved` (Unknown/NotObserved stays InProgress, v1.131.0). Tests pin each.
- **2026-12-06 — conditions: False/Unavailable is no longer terminal (behaviour change)**:
  `{"Unavailable", false}` leaves `terminalReadyReasons` (30 rows, 20 needing False, 10 any non-True status). It made
  False/Unavailable, and Unknown/Unavailable, terminal, but every writer defines Unavailable as transient:
  unstructured-runtime, provider-runtime and rest-dynamic-controller ship `ready-reasons.json` rows with clearsBy
  "controller", core-provider's CD controller moved its permanent causes to their own reasons (core-provider#834), and
  the composition controller documents it as "until the failing child, or the observation, recovers". "Failed" in
  the rollup sense (red) is not "terminal" (clears only with outside action). BEHAVIOUR: helm4's wait and any
  `IsTerminalReadyReason` caller now WAIT on False/Unavailable instead of failing fast, up to their timeout (the safe
  direction). helm4 untouched (own module; it picks this up on its next require bump). plumbing#278.
- **2026-12-06 — conditions: `ReasonNotObserved`, the shared "no current verdict" Ready reason**:
  one exported constant, `"NotObserved"`, no table row. It is the Ready condition, status Unknown, a runtime writes when
  it has no current verdict: Connect or Observe failed, or a runtime-owned Ready reason (`ReconcilePaused`,
  `ReconcileGracefullyPaused`, `ManagementPolicyInvalid`, `DeletionPolicyInvalid`, `CreateWithheldByPolicy`) was
  retracted because its cause is gone, so the next successful Observe must set Ready. provider-runtime already writes
  it (`apis/common/v1` `NotObserved()`); unstructured-runtime adopts the same literal. Readers treat Unknown/NotObserved
  as converging (helm4 reads it InProgress), so it is in neither the terminal nor the deliberate table, on purpose; the
  test pins the bytes and both table answers. No behaviour change.
- **2026-12-05 — conditions: judged-annotations rule 2d, the stamp always describes the latest Ready decision (docs only)**:
  doc comment of `conditions/judged.go` gains the agreed writer rule 2d. A pass that reaches a verdict stamps the
  digest of its judged annotations; a pass that changes Ready without a verdict (a Connect or Observe error) removes
  `status.observedAnnotationsDigest` in the same write (explicit null in a merge patch; in a full status update, set
  or delete it only in the function that sets Ready); a pass that re-sends a byte-identical Ready with nothing judged
  leaves the stored stamp, since clearing it would turn a guarded verdict into an unguarded one. A stamp older than
  the verdict fails safe, a newer one never is allowed. Why: writers with mixed paths would leave an old stamp that
  never matches and the helm4 wait would hang on a healthy object. No code change, no behaviour change.
- **2026-12-05 — conditions: `ManagementPolicyInvalid` and `DeletionPolicyInvalid` are terminal when Ready=False**:
  two rows added to the terminal Ready-reason table (29 to 31 rows; Ready=False-only rows 18 to 20). provider-runtime
  writes them as Ready=False when the `krateo.io/management-policy` or `krateo.io/deletion-policy` annotation does not
  parse; the controller refuses to act until a person fixes it, so a wait is waiting for nothing. They clear by a
  metadata edit (no generation bump), so readers pair them with `status.observedAnnotationsDigest`
  (`JudgedAnnotationsDigest`). The bytes already existed as `managementpolicy.ReasonInvalid` and
  `ReasonDeletionPolicyInvalid`, so no constants were added; the test pins them. Reader before writer: provider-runtime
  pins this release before writing the reasons.
- **2026-12-05 — helm4: the wait reads InProgress while `status.observedAnnotationsDigest` differs from the live judged annotations (intended tag: helm4/v0.4.0)**:
  the reader half of the judged-annotations stamp. A new rule 2 in `krateoStatus`, right after the observedGeneration
  rule and before any Ready evaluation: a present stamp that differs from `conditions.JudgedAnnotationsDigest` of the
  live annotations is InProgress whatever Ready says (Ready=True, deliberate, terminal), so the wait no longer fails
  fast on a verdict that predates an annotation fix. Absent stamp: unchanged. Needs root v1.129.0. New behaviour, so
  a minor bump; not tagged yet.
- **2026-12-05 — conditions: `JudgedAnnotations`, `JudgedAnnotationsDigest` and `StatusFieldObservedAnnotationsDigest` (core-provider#836)**:
  the shared vocabulary for the "judged-annotations stamp". A Ready verdict can be refuted by an annotation edit, which
  does not bump `metadata.generation`, so `observedGeneration` cannot prove a verdict postdates it. Controllers will
  stamp `status.observedAnnotationsDigest` with the digest of the 13 listed verdict-relevant annotations they judged,
  and the helm4 wait will keep waiting while the stamp differs from the live digest. Canonical form: listed keys present,
  sorted, `<len(key)>:<key><len(value)>:<value>`, `sha256:` + hex. Vocabulary only: no reader or writer changed yet.
- **2026-12-05 — helm/getter: `ErrChartNotFound` and `ErrUnauthorized`, matched by `errors.Is` across http, index and oci**:
  a consumer classifies a chart-fetch failure without string matching or a default arm. `ErrChartNotFound` covers http
  404 (.tgz or index.yaml), OCI 404 and MANIFEST_UNKNOWN / NAME_UNKNOWN / BLOB_UNKNOWN (and oras-go's bodiless
  `errdef.ErrNotFound`), and an index.yaml that loads but has no entry for the chart name or version;
  `ErrUnauthorized` covers http 401/403 and OCI 401/403/UNAUTHORIZED/DENIED. 5xx, 429, timeouts, DNS and connection
  errors match neither. `*HTTPStatusError` gains `Is`; OCI errors and index misses are wrapped in unexported types whose
  `Error()` is the original text and whose `Unwrap()` returns it, so `errors.As` to `*HTTPStatusError` and
  `*errcode.ErrorResponse` and every message are unchanged. `ErrFetchFailed` (never returned) is marked Deprecated.
- **2026-12-05 — helm4: requires conditions v1.127.0; paused objects with a pending spec change are Current**:
  `helm4/go.mod` now requires root v1.127.0, so every helm4 consumer gets the Unknown/ReconcilePaused and
  Unknown/ReconcileGracefullyPaused deliberate rows (core-provider#836). No reader code changed: the wait reader
  already calls `IsDeliberateReadyReason`. Tests added; Ready=True/ReconcilePaused stays Current through the True
  rule. Intended tag: helm4/v0.3.1.
- **2026-12-05 — conditions: `Unknown/ReconcilePaused` and `Unknown/ReconcileGracefullyPaused` are deliberate Ready reasons (core-provider#836)**:
  new `ReasonReconcilePaused` and `ReasonReconcileGracefullyPaused`, and two more rows in the deliberate table
  (four in all). unstructured-runtime writes Ready=True/ReconcilePaused on every `krateo.io/paused` pass and
  composition-dynamic-controller writes Ready=True/ReconcileGracefullyPaused for `krateo.io/gracefully-paused`;
  both will write status Unknown instead, with `status.observedGeneration` in the same write, when a spec change is
  pending (generation > observedGeneration). Such an object rests deliberately instead of timing out a Helm wait.
  The True forms stay excluded by `IsDeliberateReadyReason`, as every True is. helm4 picks it up through
  `IsDeliberateReadyReason` with no code change.
- **2026-12-05 — helm4: deliberate Ready reasons are Current (`ZeroEvidence`), via conditions v1.126.0**:
  `helm4/wait.go` replaces the `TerminalByDesign` special case with `conditions.IsDeliberateReadyReason`, so
  `Ready=Unknown/ZeroEvidence` (written by the cdc when none of a composition's children can be assessed, already
  accepted by installer's readiness gate) is Current instead of sitting out the timeout, and
  `TerminalByDesign`/False stays Current. `CreateOutcomeUnknown` left the terminal table in v1.126.0, so
  `Ready=False/CreateOutcomeUnknown` is now InProgress where it was Failed. helm4 requires root plumbing v1.126.0
  (no `replace`). Intended tag: `helm4/v0.3.0`.
- **2026-12-05 — conditions: the deliberate Ready reasons (`TerminalByDesign`, `ZeroEvidence`); `CreateOutcomeUnknown` is not terminal**:
  new `conditions/deliberate.go`, the counterpart of the terminal table: `DeliberateReadyReasons()` and
  `IsDeliberateReadyReason(status, reason)` over exactly two (reason, status) rows, `TerminalByDesign`/False and the
  new `ReasonZeroEvidence`/Unknown (written by the cdc when none of a composition's children can be assessed);
  readers treat them as done. The two tables never share a reason (tested). `CreateOutcomeUnknown` leaves
  `terminalReadyReasons` (decided 2026-12-05 with core-provider): unstructured-runtime v1.37.0 bounds it, after
  `CreateOutcomeUnresolvedAfter` (15m) it becomes `CreateOutcomeUnresolved`, which stays terminal, so it is
  converging. Terminal table now 29 rows (18 needing False, 11 any non-True status). helm4 untouched.
- **2026-12-05 — conditions: `ReasonBlockedUntilSpecChange`, one Ready reason for "only a spec change clears this"**:
  new exported constant `"BlockedUntilSpecChange"`: Ready=False, the object is refused and only a change to its own
  spec clears it (the message says what to change). One spelling for three writers with this generic meaning
  (oasgen-provider's RestDefinition "cannot render", alert-provider's "not evaluating until its spec is fixed",
  git-provider's unreachable target commit with enableUpdate false, git-provider#38), decided with core-provider
  while settling the Unavailable meaning. Added to `terminalReadyReasons` as a Ready=False-only row (30 rows, 18
  needing False). Additive; writers with a more specific permanent reason keep it.
- **2026-12-05 — helm4 P2.2: every action waits explicitly, with the status watcher and a Krateo CR reader
  (core-provider#734, D4)**: `Install` and `Upgrade` take `WaitStatusWatcher` (they return once every child is
  ready, or fail within `Timeout`); `Rollback`, `Recover` and the new `Uninstall` take `WaitHookOnly`. `Timeout` is
  now mandatory on every config (`ErrTimeoutRequired`; Helm turns 0 into an unchosen 30 s, `DefaultOperationTimeout`
  is the cdc's 15m). The actions pass `WaitOptions`: the operation's context (cancelling it stops the wait) and
  `WithKStatusReaders` with a reader that judges a `*.krateo.io` CR (plus `WithKrateoGroups`) by its Ready
  condition, copying the cdc's `krateoEval`: first a `status.observedGeneration` older than `metadata.generation` is in
  progress; then True and `TerminalByDesign` are ready, the reasons of root `conditions.IsTerminalReadyReason` (v1.123.0)
  are Failed (Helm stops waiting and reports it), any other Ready is in progress; a child with neither
  observedGeneration nor Ready is in progress only when its CRD (read, never inferred from the object) carries the
  label `krateo.io/reports-readiness: "true"` (root plumbing v1.124.0, `conditions.ReportsReadiness`) and ready (kstatus)
  otherwise: a status subresource is not a promise that a controller reports (84 of 263 *.krateo.io CRDs on a test installation
  declare one), so authn's ServiceAccount and the widgets' Card read ready. Helm 4's
  `hookOnly` waiter returns nil from `WaitForDelete` (kube/statuswait.go), so an uninstall under it, and a
  `before-hook-creation` delete, did not wait; the enforcing kube client now hands out a waiter whose
  `WaitForDelete` is the status watcher's. A wait that ends badly is a typed `*WaitError` (`ErrWaitTimedOut`,
  phase ready or delete). New source guard `TestEveryActionSetsAWaitStrategy` (five builders, each assigns
  `WaitStrategy`, `WaitOptions`, `Timeout`), shown failing on the P2.1 tree first. Measured in envtest: a release
  is `pending-install` for as long as its child takes to become ready (6s child: 6.04s) and for the `Timeout`
  when it never does (5s: 5.01s, then `failed`), which is what the cdc's `pendingOperationGrace` has to cover.
  `Uninstall` is the minimum needed to prove the delete wait; its ownership verdicts are P2.6.
- **2026-12-05 — `conditions.LabelReportsReadiness` (`krateo.io/reports-readiness: "true"`) and `ReportsReadiness`:
  the CRD label by which a kind's owner declares that its controller writes observedGeneration and/or Ready
  (core-provider#734, plumbing#264 review)**: the Helm 4 wait reads an object with neither as in progress only when its
  CRD carries the label, never from "the CRD has a status subresource" (84 of 263 `*.krateo.io` CRDs on a test installation
  declare one and have live objects without either field). core-provider stamps composition CRDs, oasgen-provider the
  kinds its rest-dynamic-controller reconciles; configuration, widget and RESTAction kinds do not carry it.

- **2026-12-05 — `conditions.TerminalReadyReasons` / `IsTerminalReadyReason`: one table of the Ready reasons
  that mean a Krateo child will not progress (core-provider#734, P2.2 review)**: the 29 reasons the
  composition-dynamic-controller's child rollup (`krateoEval`, core-provider main c1e32e00) maps to failed, each
  with whether it needs Ready=False (17) or holds under any non-True status (12). `ReasonTerminalByDesign` is
  not in it (the opposite verdict). The cdc rollup and the Helm 4 wait in `plumbing/helm4` are to read this one
  table instead of two copies; the cdc moves onto it in core-provider P2.3, helm4 once a root release carries it.

- **2026-12-05 — `helm/getter`: `GetOptions.Digest` pins an OCI chart to a verified manifest digest, and
  `GetResolved` reports the digest (core-provider `spec.chart.digest`)**: a caller could request a digest only
  by concatenating `@sha256:...` into the URI, and nothing reported which manifest a tag resolved to. What
  oras-go already did for a digest URI (v2.6.2): `Resolve` of a digest reference sends a HEAD and, when the
  server's `Docker-Content-Digest` differs from the requested digest, fails
  (`registry/remote/repository.go` generateDescriptor, `refDigest != contentDigest`); with no header it
  trusts the client's digest. `content.FetchAll` then checks the bytes against the descriptor
  (`content/storage.go:65` -> `content/reader.go` ReadAll, `VerifyReader`), so the manifest was already
  verified for a digest URI. The chart layer on `Get`'s streaming path was NOT: `blobStore.Fetch` checks only
  the response header (`repository.go` verifyContentDigest), and the reader is returned unread. New:
  `GetOptions.Digest` / `WithDigest` (sha256, 64 lowercase hex). When set, the getter fetches `name@digest`
  whatever `Version` or a `:tag` in the URI say, verifies the manifest bytes and (reading the layer whole,
  bounded by `MaxResponseSize`) the chart layer bytes against their digests with its own sha256 as well as
  oras's, and fails with `ErrDigestMismatch`; a malformed digest is `ErrInvalidDigest` and a URI that pins
  another digest is `ErrDigestConflict`, both before any request; a non-OCI URI is `ErrDigestUnsupported`
  (http, tgz and the dispatcher), never ignored. `GetResolved(ctx, uri, opts...)` returns `Result{Reader,
  ResolvedURI, ManifestDigest}`; `Get` keeps its signature and is a wrapper. The cache key gains the digest
  (`cacheKeyDigest`; with no digest it is byte-identical to `cacheKey`) and a digest request's entry is
  independent of `Version`, so a tag-cached chart can never answer a digest request nor the reverse; the
  manifest digest of a tag fetch is stored beside the entry. `helm.ActionConfig.Digest` carries the pin
  through the helm client's Install and Upgrade (`buildGetterOpts`). With `Digest` unset behaviour is
  unchanged. A digest-pinned cache hit is re-verified every time, rooted in the requested digest: the
  manifest bytes are cached beside the chart, and a hit is served only if they hash to the pin and the
  cached chart is the layer they describe (size and sha256); an altered chart, an altered sidecar or a
  missing sidecar (an old entry) is a miss that refetches and heals, on the Verify path too.
  `ErrDigestMismatch` is produced only for a pinned request, and a truncated read
  (`io.ErrUnexpectedEOF`) is a plain retryable error, never a mismatch. A tag request's cache hit still
  trusts the cache directory (as before).
- **2026-12-05 — new nested module `github.com/krateo-platformops/plumbing/helm4`, P2.1 of the Helm 4
  epic (core-provider#734)**: the Helm 4 layer is its own module in `helm4/` (helm.sh/helm/v4 v4.3.2,
  k8s.io/* 0.37.2, controller-runtime 0.25.2), tagged `helm4/v0.x.y`, because the root's other consumers
  must not be forced onto k8s 0.37 at their next bump; the root stays on k8s 0.35 and its dependency
  list is unchanged (`go list -m all` identical before and after). It requires the root at a released
  version (v1.121.0) and carries no `replace`. A path `plumbing/helm/v4` was rejected by measurement:
  Go resolves tags prefixed `helm/` for it, refuses v0, and `go get`/`go mod tidy` exit 0 recording a
  pseudo-version. P2.1 is the skeleton and types; nothing in `helm/v3` changed. The library enforces,
  rather than documents: server-side apply set explicitly on install, upgrade, rollback and stuck-state
  recovery (Helm 4's default is `auto`, which keeps a Helm-3-installed release client-side), required
  `WithFieldManager`, `WithForceConflicts` default false, `WithFieldValidation` default Strict with an
  exported failed reason, a mandatory `WaitStrategy` per operation, drift repair that accepts only the
  full rendered manifest (`RenderedManifest`) with Helm's ownership metadata stamped, exported
  `ConvertManagedFields(obj, sourceManagers, target)` invoked by `Takeover` before its first apply, and
  exported refusal reasons for the cases P0 did not prove (hooks, `uninstalling`, a third-party `helm`
  field manager, an unsupported chart API). The applied-record label and digest are byte-identical to
  `helm/v3`'s (golden file generated by running `helm/v3`). Measured on kube-apiserver 1.36.0: an
  undeclared field is refused under Strict, Warn and Ignore alike (500, `field not declared in schema`),
  so the three directives do not differ for that case. CI: the root's `./...` skips nested modules, so
  a `helm4` job runs `make helm4-check` and `make helm4-envtest`; `helm4-tag.yaml` makes a consumer
  resolve the pushed tag with `GOPROXY=direct` and fails on a pseudo-version. Consumers adopt only
  after the first `helm4/v0.x.y` tag.

- **2026-12-02 — `kubeutil/eventrecorder`: `Create` and `CreateWithThrottle` return recorders that cap the
  note at 1024 bytes (core-provider#793)**: the apiserver refuses an events.k8s.io/v1 Event whose note is
  over 1024 BYTES (`pkg/apis/core/validation/events.go:184`, in the branch for an Event with `EventTime`
  set, which is every Event `k8s.io/client-go/tools/events` writes). The Event never reached the cluster;
  only the producer's log recorded it, as client-go's `Server rejected event (will not retry!)`
  (`tools/events/event_broadcaster.go:270`). Measured on a real apiserver (envtest v1.36.0): a 1024-byte
  note is stored, a 1025-byte note is refused, and so is a 1025-byte note of 513 runes (the cap counts
  bytes); a legacy core/v1 recorder (`tools/record`) stores 1025 bytes untouched, so it gets no cap. Every
  consumer that formats an error into a note (`kubeutil/event.APIRecorder`, core-provider's
  CompositionDefinitions controller, the composition-dynamic-controller) was exposed. New:
  `EventsAPINoteLimit`, `TruncateNote` (byte-counted, cut on a UTF-8 boundary, ends in
  `… (truncated, N bytes in total)` inside the cap) and `CapNotes` (caps the FINAL formatted note; a note
  that fits is passed with its format and arguments untouched). `ThrottledRecorder` built by
  `CreateWithThrottle` caps before it hashes, so it dedupes on what is stored: two long notes that differ
  only after the cap dedupe together when their total length is equal (same marker) and not otherwise.
  `NewStateAwareRecorder` and `NewThrottledRecorder` take any inner recorder and are unchanged. Consumers
  adopt with a version bump, no code change.
- **2026-12-02 — `helm/getter`: a non-2xx response is a typed `HTTPStatusError` (plumbing#256)**: the
  http getter's `fetch` (chart, `.tgz` and `index.yaml` requests) reported a bad status only as text, so
  core-provider (#773/#774), which classifies retryable errors with `errors.As` and no string matching,
  could not tell a 503 or 429 from a 404. `fetch` now returns `*HTTPStatusError{URL, StatusCode, Status}`
  (status of the final response, after redirects); every wrapper in the getter uses `%w`, including the
  `.prov` fetch, which used `%v`. `Error()` is byte-identical to the old message for any URL without userinfo; the message and `URL` no longer carry
  userinfo.
  Consumers adopt with a version bump.
- **2026-12-01 — `helm/getter`: chart downloads send repo credentials only to the repo's own origin
  (plumbing#254)**: for an `https://` chart repo with credentials, `resolve` read `index.yaml` and then
  fetched the chart at the URL the index lists, which may be absolute on another host, port or scheme, with
  the same Username/Password. One function, `mayPassCredentials` (over `sameOrigin`: scheme, host and port,
  default ports normalised, host case-insensitive), now decides in `resolve`, and the chart and `.prov`
  requests are built from its result: a different origin (including https to http on the same host) is
  fetched without credentials unless `PassCredentialsAll` is set, mirroring Helm's `--pass-credentials`. A
  relative chart URL resolves against the repo and keeps them. `CheckRedirect` now compares origins rather
  than hosts. Tests: other-origin chart receives no `Authorization`, `PassCredentialsAll` sends it, relative
  URL keeps it, and `sameOrigin` table.
- **2026-11-30 — `crdgen`: generated CRDs no longer carry the apiserver-owned top-level `status`
  block (plumbing#251)**: `Generate`, `GenerateWithWarnings` and `GenerateWithDiagnostics` serialised the
  whole `apiextensionsv1.CustomResourceDefinition` with `yaml.Marshal`, and `Status` is a struct, so
  `omitempty` could not drop it: every output ended in `status: {acceptedNames: {kind: "", plural: ""},
  conditions: null, storedVersions: null}`. It was inert on apply (the apiserver resets status on every
  write), but a manifest should not depend on that, and it put three nulls into every consumer's rendered
  output. The encoded document now has its top-level `status` key deleted before it is written; nothing
  under `metadata` or `spec` is touched (14 of 14 corpus schemas: old and new output differ by exactly
  those six lines, and decode to the same object apart from `Status`). **Churn**: every CRD a consumer
  generates changes once, by those six lines: oasgen-provider (every RestDefinition's CRDs, generated at
  runtime in `render.go`), core-provider (every CompositionDefinition's CRD, generated at runtime in
  `internal/tools/crd/generation`), and frontend's `crdgen` (52 of 52 checked-in widget CRDs). Root
  module, so a minor version; the number is the maintainer's.

- **2026-11-30 — `helm/utils`: `LabelsPostRender.Run` no longer round-trips the manifest through kyaml,
  so folded and block scalars reach the cluster as the chart wrote them**: `Run` parsed every rendered
  document with `kio.FromBytes` and re-serialised it with `kio.StringAll` to add the krateo labels; that
  round trip is not idempotent for folded and block scalars and inserts blank lines into them (blank
  lines after 1-4 trips on raw Helm 3 output: 1,1,2,2 for incident-provider-crd, 23,23,44,44 for portal;
  kyaml 0.20.1 and 0.21.2 alike), so the cdc applied objects whose jq filters, CEL rules and embedded
  templates differed from the chart (core-provider#734). `Run` now parses with yaml.v3 only to locate
  `metadata.labels` / `metadata.annotations` and edits those lines in the original bytes: a label already
  present is overwritten in place, the others are appended, a missing `labels`/`annotations`/`metadata`
  is added, and every other byte, the `---` separators and the `# Source:` lines included, is the byte
  Helm rendered. Only a node written in flow style (`labels: {a: b}`) is re-encoded, and a flow node
  cannot hold a block scalar. Every edited document is parsed again and must equal the original plus
  exactly the intended entries, otherwise `Run` returns an error and the input, never a manifest it is
  not sure of. Which objects get which labels is unchanged (all eight labels on every document; the
  traceparent/tracestate annotations only on `*.krateo.io` apiVersions); differences: the label keys are
  written in a fixed order, not sorted; empty and comment-only documents are kept, not dropped; a `null`
  `annotations:` the chart rendered is kept, not dropped. **Churn on the first reconcile after a cdc
  bump**: every object whose block scalars carried the inserted blank lines changes (a ConfigMap's
  checksum moves, so pods may restart); 125 of 2172 documents in 22 of the 87 pinned charts at default
  values (PR body has the per-chart table); when to roll it is core-provider's and Diego's call.
  Consumer: core-provider only (census of 70 repos, 2026-11-30). Root module, so a minor version.

- **2026-11-30 — `helm/v3`: `WithCRDInformer` resets further caches, and fires when a CRD's served state
  changes, not only its spec**: chart-inspector (core-provider monorepo, PR #731) adds a process-level
  HTTP discovery cache that must be invalidated on CRD changes; the only way to do that was a second,
  duplicate CRD informer next to the one `WithCRDInformer` already runs for the RESTMapper. Now
  `WithCRDInformer(cfg, d, also ...interface{ Reset() })` resets the mapper and then each `also` entry
  on the same events (variadic, so existing calls compile; a nil entry is refused at construction; a
  separate option was rejected because the informer starts while options are still being applied).
  `NewCRDInformer`'s signature is unchanged. A CRD is usually Added before it is Established, so a reset
  on Add can run before discovery serves the group and a cache that refills in between stays stale: an
  Update now also resets when the status of the `Established` or `NamesAccepted` condition,
  `status.acceptedNames` or `status.storedVersions` changed (not `lastTransitionTime`/`message`, and a
  resync Update with identical objects still resets nothing). A `cache.DeletedFinalStateUnknown` delete
  still resets and now logs the tombstone key. Consumers: chart-inspector (core-provider) is the only
  caller of `WithCRDInformer` in the krateo-platformops repos checked; it adopts the variadic with a bump.

- **2026-11-29 — `kubeutil/event`: `APIRecorder.Event` passes the message as an argument, not as
  Eventf's format string**: `r.kube.Eventf(..., e.Message)` handed the message to client-go's
  `tools/events` recorder as the `note` FORMAT, and client-go runs `fmt.Sprintf(note, args...)` with no
  args, so any `%` in a message was mangled (`%!s(MISSING)`, `%!(NOVERB)`) and the expansion is longer
  than the source: a message already clamped to the apiserver's 1024-byte limit could exceed it and be
  refused. Now `Eventf(..., "%s", e.Message)`. No other `Eventf`/`AnnotatedEventf` call site passes a
  variable as the note (`ThrottledRecorder` already forwarded `"%s", message` and dedupes on the
  formatted message, unchanged). Tests pin `%s`, `%d`, `%%`, `100%`, a lone `%` and `%!` byte-identical
  through a fake that applies `fmt.Sprintf(note, args...)` as client-go does, a 1024-byte message
  holding `%` staying 1024, and identical `%` messages still deduping through the throttled recorder.
  Consumers adopt it with a bump: unstructured-runtime (pins v1.101.0), core-provider's
  composition-dynamic-controller (through unstructured-runtime), rest-dynamic-controller
  (oasgen-provider, pins v1.13.0).

- **2026-11-29 — `managementpolicy`: reason constants for a verb the API does not declare**
  (unstructured-runtime#110 D8, Diego's decision): `Decision.Why` already returned `NotDeclared`, and
  before `ByPolicy`, so a runtime could tell the two apart per verb, but the literals to report it were
  missing. New `ReasonCreateNotDeclared = "CreateNotDeclared"` (Ready=False, failed),
  `ReasonUpdateNotDeclared = "UpdateNotDeclared"` (Ready=True) and
  `EventDeleteNotDeclared = "DeleteNotDeclared"` (Warning event; the external resource is kept, as
  under orphan), mirroring D4. The API's author owns the outcome, not the object's annotation. Tests
  pin every reason literal and that `NotDeclared` wins over a policy that also forbids the verb.

- **2026-11-29 — `helm`: an opt-in `ReconcileResult.Reads` hands back each child this pass confirmed
  from the server** (core-provider#697, step (c)): the cdc's health rollup wants the objects Reconcile
  already read instead of its own GET per child, and `ReconcileResult` returned no bodies. New
  `UpgradeConfig.CollectReads` (default false, `json:"-"`) makes Reconcile return `Reads []ChildRead`
  (`GVR` from `info.Mapping.Resource`, `Namespace` `""` for a cluster-scoped kind, `Name`, and the
  `*unstructured.Unstructured`). Membership is step 6's one predicate, `writeConfirmed` (a set
  resourceVersion): a child step 4 read and left out of the merge, one helm found unchanged, one it
  patched or replaced and one it created are in; a child whose patch failed, one never attempted or
  forbidden, a live Job kept out in 5a, and an Info whose Object is not unstructured are absent, and a
  partial apply keeps the Reads of the children it confirmed. Empty under `WriteNothing`, whose dry-run
  responses were never persisted, and on the passes that go through helm upgrade (a changed desired
  state, a retry of a failed revision) or an install, which run no step 6. The objects pass to the
  caller with no copy; they hold Secret data, so the field is excluded from JSON and must not be
  logged. The consumer reads any absent child itself and never treats absent as healthy.

- **2026-11-28 — `helm`: Reconcile hands helm's three-way update only the objects whose own patch is
  non-empty** (core-provider#697, step (b)): at steady state Reconcile read each child four times per
  pass (step 4's read, then three inside helm's `UpdateThreeWayMerge`, which reads every object it is
  given whether or not anything drifted) and wrote nothing. Now step 5 computes helm's own three-way
  patch (`CreateThreeWayJSONMergePatch` for CRs and unstructured, strategic merge for built-in kinds,
  the pieces helm's unexported `createPatch` is made of) from step 4's live object, on the target as
  the merge receives it (after the trace-stamp copy, the `stringData` fold and the adoption), and
  leaves out of the merge exactly the objects that exist live, are in both lists, were not adopted
  and whose patch is empty. Creations, adoptions, drifted objects and every deletion still go through
  the merge, which is not called when none exists; an object leaves both lists or neither, so a left-out
  object is never read as deleted. A left-out object counts as unchanged, as before. Measured on
  envtest (Deployment, ConfigMap, CR, ConfigMap): 16 reads of the four objects per steady pass, now 4,
  and no write. `ReconcileResult` is unchanged and no field is added. Not applied under `Force`.
- **2026-11-28 — `apiref`: one builder for a composition's apiRef extras** (#241, v1.112.0,
  core-provider#691): new package `apiref` with `CompositionExtras` and the key constants
  `ExtraCompositionName`, `ExtraCompositionNamespace`, `ExtraCompositionID`. It exists so the extras the
  composition-dynamic-controller's snowplow `/call` sends and the extras core-provider's snowplow
  `GET /rbac` sends are built by one function and stay equal. Consumers: composition-dynamic-controller
  and core-provider.
- **2026-11-25 — `helm`: a superseded failed revision is reported as such** (found by core-provider
  testing v1.110.0): when another writer adds a revision between Reconcile's read of the release and
  the heal's, `FailedReleaseHeal.Err` now says so; it read as `Recorded` false with no error, the same
  as a revision without a record.
- **2026-11-25 — `helm`: a failed release is healed against what was applied** (core-provider#640,
  the follow-up Diego accepted with plumbing#232). Since #232 the retry of a failed release is a plain
  helm upgrade, so drift on its objects stayed until its pre-upgrade hooks passed. Now:
  - Every `Upgrade` stores what it **applied**, not its render, as `RetryFailed` does for first
    installs: the last applied objects when it fails in a pre-upgrade hook, the render after a
    successful objects step, each object's last confirmed document after a partial one. Such a
    revision carries the label `plumbing.krateo.io/applied-manifest` (on the release Secret), a digest
    of the release name, the revision and the manifest, so a label helm copies forward or one on a
    rewritten manifest marks nothing. A `helm get manifest` of a failed revision shows that record.
  - An upgrade whose latest revision is failed and recorded merges from that record, so an object only
    a failed attempt applied is deleted when the render drops it (#232's second half).
  - `Reconcile`, retrying a failed release with an unchanged desired state, first heals it against
    the record (`ReconcileResult.FailedReleaseHeal`): one merge from the record to the record, no hook,
    nothing of the render, live Jobs left alone, nothing deleted. Then the retry, as before.
  - A failed revision with no record (written by helm alone, or before this release) is not healed:
    `FailedReleaseHeal.Recorded` is false. One that keeps failing in its pre-upgrade hook can't gain a
    record either, since its baseline is unknown; it becomes healable once an attempt gets past its
    objects step.
- **2026-11-24 — `jwtutil`: a recipient can refuse a token meant for someone else** (Diego's
  decision): `WithAudience` and `WithRequiredAudience`, with `ErrAudienceMismatch`, the one error
  returned with the token's identity, so a refusal can be recorded. Opt-in: without an option "aud"
  isn't looked at, as before, and a token with no "aud" (every sign-in token) is accepted by
  `WithAudience`. An empty "aud" list names no one and is refused, though the parsed claims can't tell
  it from no claim.
- **2026-11-24 — `endpoints`: one delegated credential per person, actor and set of groups** (Diego's
  decision, changing 2026-11-21's one per person and actor): `DelegatedSecretName` takes the groups. A
  client that caches a token while another of the person's sign-ins exchanges with other groups found
  that Secret replaced, and was refused until its token expired (measured with agentgateway's token
  exchange: 5 of 6 calls). The signature changed on purpose, so a caller with the old name doesn't
  compile. Nothing was migrated: no delegated credential was in use.
- **2026-11-23 — `helm`: `Reconcile` retries a failed release through helm upgrade alone**
  (plumbing#232): with an unchanged desired state it ran the self-heal merge first, so a failed
  revision's objects were applied before its pre hooks, the ordering core-provider#518 had removed
  for a changed one. Measured: after a first install that failed in its pre-install hook, the next
  reconcile created the objects although the hook failed again. Consequence: while a pre-upgrade hook
  keeps failing, the release's objects are not healed either.
- **2026-11-23 — `helm`: a failed first install can be retried as an install** (core-provider#636,
  Diego's decision): `InstallConfig.RetryFailed`, and `InstallConfig.MaxHistory` to bound the
  revisions it leaves. Retrying with Upgrade runs the upgrade hooks and never the install ones; a
  bare Install with `Replace` ignores what the failed attempt applied, so a dropped field or object
  stays, the object even through an uninstall (measured, envtest 1.36). The retry keeps helm's
  install order and merges the objects against what the failed attempts APPLIED: a retry's revision
  stores that, not its render, so an attempt that fails in a pre-install hook does not hide the one
  before it. A dropped object is deleted as an upgrade deletes it, but only when it is annotated as
  this release's and not `helm.sh/resource-policy: keep`. Merging in `Reconcile` first was rejected:
  it applies the objects before the pre-install hooks (plumbing#232).
  `Client.SettleInterruptedInstall` records a `pending-install` whose process died as failed, so it
  can be retried too, with a write conditional on the record it read (helm's own is last-write-wins).
- **2026-11-22 — `crdgen`: `const: null` is enforced or reported, never silently dropped**
  (plumbing#227): `schemas.Type.Const` is `any`, and JSON `null` left it nil, the same as no const,
  so "only null" became "any value" with no warning. `Type.ConstNull` now records it. Measured on
  apiserver 1.36 for every type: on a typed, non-nullable field `enum: [null]` admits absent and
  null (not stored) and refuses every value, so it is enforced there, exactly (Diego's choice:
  enforce where exact, else warn). On a nullable field the apiserver refuses null itself against
  `enum: [null]`, and on an untyped one a CEL rule can't reference the field: both are dropped with
  a `ConstraintDropped` warning (and `Options.Strict` refuses them). Inside a `not`, or in an
  if/then clause, dropping it would widen the subschema, so the `not`, the `if` or the clause is
  dropped and reported as other inexpressible parts are. **A tightening** on typed fields: an object
  that set a value where its schema said `const: null` is refused at its next write.

- **2026-11-22 — `valuesschema`: an empty list's items are reported untyped** (core-provider#568):
  `[]` emits `{type: array, default: []}` with no `items`, so crdgen makes its items preserve-unknown
  and they accept any value, yet the Report said nothing, while a mixed list, a list of lists and every
  other any-value path are `KindUntyped`. core-provider's "N path(s) accept any value" message
  undercounted by every empty list (core-provider measured it on envtest). The Report now carries `path[]`
  `Untyped` "empty list"; the schema is unchanged byte for byte (the golden schema files didn't
  move; only the reports gained 72 entries across the fixtures). `MarkerKey`'s doc now names its
  cross-team contract (frontend #494, core-provider #617).

- **2026-11-22 — `crdgen`: an untyped node keeps its default** (core-provider#613): a node with no
  usable type became a bare `x-kubernetes-preserve-unknown-fields: true` and lost its `default`,
  description, title and example with no warning. `valuesschema` infers a decimal leaf untyped on
  purpose (`{default: 0.5}`, since a `type: number` is rewritten to string by core-provider), so a
  chart's `ratio: 0.5` was never defaulted by the apiserver, and an optional parent whose only
  defaulted leaf was untyped got no `default: {}`. The untyped node now keeps all four, and the
  parent materializes. Measured on envtest against the CRD v1.104.0 actually generated for the same
  schema (`crdgen/testdata/613-untyped-default-v1.104.0.yaml`): v1.104.0 leaves `spec.ratio` and
  `spec.tuning.ratio` unset, this sets both to 0.5. An enum on an untyped node (only reachable with a
  null first value) is dropped with a `ConstraintDropped` warning instead of silently.

- **2026-11-22 — `versionname`: CRD version names without crdgen** (core-provider#591): core-provider
  wrote a definition's `status.apiVersion` from `"v" + strings.ReplaceAll(chartVersion, ".", "-")`
  while crdgen served the normalized name, so a chart versioned `1.0.0-RC1` recorded `v1-0-0-RC1` but
  served `v1-0-0-rc1`, and everything derived from status (pool, scale-to-zero, the portal's schema
  ConfigMap lookup, the cdc's migration check) addressed a version that does not exist. Every site
  must use one rule, but importing crdgen into the composition-dynamic-controller linked 24 CEL/ANTLR
  packages it never uses and grew its stripped linux/amd64 binary 65.6 MB → 72.4 MB (+10.4%), one
  cdc per definition version. `versionname.Normalize` is crdgen's rule moved verbatim (stdlib only;
  `crdgen.NormalizeVersionName` delegates). `versionname.ForChart` = `Normalize("v" + chartVersion)`
  is the name core-provider has always served: `v1.0.0` → **`vv1-0-0`**, kept so that no existing
  definition's served version moves (Diego); plain `Normalize` would have moved all 22 v/V-prefixed
  shapes of the 33 tested.

- **2026-11-21 — `endpoints`: the delegated credential Secret** (authn#167): a delegated token's
  apiserver calls went through the person's `<user>-clientconfig`, whose groups came from the last
  sign-in and whose certificate only a sign-in renews, so they could disagree with the token's groups
  and expire after 24h. authn now issues a credential per exchange, one Secret per person and actor.
  `DelegatedSecretName(username, actor)` names it (`delegated-` and the hex SHA-256 of both, never
  ending in `-clientconfig`), `IsDelegatedSecretName` recognises one, and `CheckDelegatedCredential`
  tells a reader whether it is the token's: `held`, or `not-owned`, `expired`, `mismatch` (its
  certificate's Organizations aren't the token's groups). `ActorAnnotation` records the actor.
- **2026-11-21 — `UpgradeConfig.WriteNothing`: Reconcile reports what it would write, and writes
  nothing** (core-provider#597): a composition annotated `krateo.io/management-policy: observe` was
  still upgraded and drift-healed, because the cdc's Observe runs Reconcile, which always merges.
  Under WriteNothing every client Reconcile builds sends each non-read request as a server-side dry
  run (`dryRun=All` in the query, and in a DELETE's body, which the apiserver reads instead of the
  query when present: measured, a query-only dry-run DELETE deleted). helm's own merge runs
  unchanged and is reported in `WouldCreate`/`WouldDelete`/`WouldPatch`/`WouldChange`; the write
  fields stay empty. Refused with `Force`, `Wait`, `WaitForJobs` and `Atomic`
  (`ErrWriteNothingConflict`; so is a `HELM_DRIVER` the transport cannot cover, such as `sql`); a webhook denying a dry run is `ErrDryRunRefused`; a stored-manifest
  repair it would need is `ErrStoredManifestRepairWithheld`. Proven per arm by recording every
  request and comparing the namespace before and after.
- **2026-11-17 — crdgen: if/then/else property constraints are enforced, or reported** (plumbing#211):
  a property constraint in a branch other than `const`/`enum` became a bare `has()` with no warning,
  so `then: {required: [name], properties: {name: {minLength: 1}}}` admitted `name: ""` while
  `SchemaFullyEnforced` read True. Length, numeric and size bounds now translate to CEL, type-guarded
  as JSON Schema applies them; anything else in a branch warns `ConstraintDropped` and the rest is
  enforced. A property clause now holds where the property is absent, as JSON Schema's `properties`
  does, except where it is required, or defaulted in a condition (the apiserver defaults before it
  validates). Corpus of 1,191 values schemas: every CRD byte-identical.
- **2026-11-15 — crdgen: a node crdgen cannot type is any value, not an object** (plumbing#186):
  `{}` and an array without `items` (#187), and now a divergent `oneOf`/`anyOf` on an untyped node
  and an `allOf` with no object member, came out as `type: object` + preserve-unknown, so the
  apiserver refused every string, number, boolean and list there ("must be of type object"). Live
  case: trust-manager 0.20.0's `app.targetNamespaces` (`items: {}`), refused when installer derived
  it as `["krateo-system"]`. Now preserve-unknown with no `type`; the spec and status roots stay
  objects (`rootObject`). A loosening: an established CRD accepts the change, and objects stored
  under the old schema stay valid and writable (envtest).
- **2026-11-13 — `UpgradeConfig.BeforeRevision`: Reconcile tells the caller just before it writes a
  revision** (core-provider#461): called immediately before step 7's real Upgrade, never on a
  reconcile that writes none, so a caller can record an operation that may leave the release locked
  pending-upgrade without writing anything on steady-state reconciles. It cannot abort: by step 7 the
  merge has converged the live objects, and skipping the revision would leave the stored release
  stale for good. Additive.
- **2026-11-13 — Reconcile writes a revision when a child's rendered apiVersion moved:
  `ReconcileResult.StaleManifestVersions`** (plumbing#155, osh-049a): helm matches stored to
  rendered children version-independently, so a render whose only change is a child's apiVersion
  merged to identical content and read `Changed` false; the stored manifest kept naming the old
  version (and core-provider kept it served) until an unrelated change. A matched child at another
  apiVersion now counts toward `Changed`; the child's own verdict is unaffected.
- **2026-11-12 — a rollback's verdicts count declared authorization metadata too:
  `RollbackConfig.ContentAnnotations` / `ContentLabels`** (core-provider#465): as on `UpgradeConfig`,
  so a rollback whose only change to a child is who may do what reads `specChanged`, not
  `metadataOnly`. Additive.
- **2026-11-12 — helm verdicts count declared authorization labels as content:
  `UpgradeConfig.ContentLabels`** (core-provider#465): beside `ContentAnnotations`, the Objects
  verdicts of Reconcile and Upgrade now compare with `content.DiffersWith`, so a write that changes
  only a declared label (audit v0.13.0's `AuthorizationLabels()`) is `specChanged`, not
  `metadataOnly`. The `ContentAnnotations` doc no longer says "Reconcile only" (Upgrade uses it
  too) or that the verdict and c1 hash count the same keys (c1's set is fixed). Additive.
- **2026-11-12 — a dry run is never a write: `ApplyDryRun` / `UninstallDryRun`** (snowplow): every
  objectclient request with `DryRun` set reports op `dryRun`, created, updated, unchanged or
  refused alike, with Before/After as for the write it stood in for. A dry run was reported
  `updated`, so a caller recording writes, under the shared predicate (created/updated/deleted AND
  content changed), recorded a write that never happened whenever desired state drifted from live
  (oasgen-provider's Observe dry-runs its RBAC applies on every poll). Now excluded by
  construction. Not breaking for non-dry-run callers.
- **2026-11-12 — `content.DiffersWith`: declared labels count as content** (snowplow, for
  authn's session Secret labels): `Keys{Annotations, Labels}`; `DiffersWith` / `CanonicalWith` keep
  the declared labels under `metadata.labels` as declared annotations are kept. `Differs` and
  `Canonical` are unchanged (the With-forms with no labels, pinned by a differential). And a typed
  nil (`(*unstructured.Unstructured)(nil)` as `runtime.Object`) is the `no object` error, not a
  panic (#145).
- **2026-11-12 — a failed objectclient write still names the write** (core-provider#423): on
  error, `ApplyResult.Op` is the write the final attempt sent (`created`, or `updated` with
  `Before`) and `UninstallResult.Op` is `deleted` with `Before` for a refused Delete; `""` when no
  write was sent (a failed read, a `FromCurrent` refusal). The trail records writes the apiserver
  answered, refusals included, and v1.55.0 returned an empty result on every error. Not breaking:
  callers that ignore the result on error see no change.
- **2026-11-12 — `kubeutil/content`, the AUDIT-4 content comparison, exported** (core-provider#423):
  the canonical form the helm verdicts compared with (`contentDiffers` / `canonicalContent` in
  helm/v3) moves, unchanged, to `content.Differs` / `content.Canonical`, and the verdicts call it.
  A controller recording objectclient writes now reads "content changed" from the same code, so
  two writers can't disagree on one pair of objects. No behaviour change: the 40 content subtests
  moved with it and pass as before.
- **2026-11-12 — objectclient `Apply` and `Uninstall` report what they did** (core-provider#423):
  `Apply` returns an `ApplyResult` {`Op`, `Before`, `After`}. `Op` is `created`; `updated` (an
  Update the apiserver persisted, its resourceVersion moved); or `unchanged` (an Update the
  apiserver short-circuited, its resourceVersion unmoved, so the cluster keeps no trace of it).
  `Before` is the version the Update replaced. A dry run is never `unchanged`. `Uninstall`
  returns an `UninstallResult` {`Op`: `deleted` | `absent`, `Before`}; a Delete answered NotFound
  is `absent`. Apply still sends its unconditional Update: a caller recording changes reads the
  result rather than re-deriving them. **Breaking:** both now return a result with the error.
- **2026-11-12 — dialguard on js/wasm: requests go through fetch, and redirects are refused**
  (snowplow#1359, for the Agentiko sandbox):
  - **The bug:** on js/wasm, net/http uses the browser's fetch only for a Transport with no dial
    function. `dialguard.Transport()` always set one, so every plumbing client dialled Go's
    in-process network instead, which refuses a dialer carrying a Control hook. The JWKS never
    loaded and every token was a 503.
  - **Transport:** on js/wasm it now has no dial function, from snowplow's patch. The server
    build is unchanged, and `Dialer`/`Control` are unchanged. On js the destination policy and
    TLS client certificates don't apply, and the docs say so.
  - **Redirects:** fetch follows redirects itself, so `CheckRedirect` and the origin guards of
    `http/request` and `helm/getter` would never see a hop, and a JWKS fetch could be bounced
    anywhere. The new `dialguard.RoundTripper` sets fetch's redirect mode to `error` wherever
    net/http uses fetch, mirroring its choice (`jsFetchDisabled`: not under Node), and is the
    identity elsewhere. `Client`, `http/request` and both `helm/getter` paths (HTTP and OCI)
    use it. The OCI getter had its own transport literal with dialguard's dialer, so on js it
    could never use fetch; it's now built by `dialguard.Transport()`, which is the same on
    servers (core-provider's review).
  - **Proof:** the js tests run in CI under Node's real fetch and Go's network, against a
    redirecting server whose target must never be reached.
- **2026-11-11 — the CSR cleanup is bounded, and a failed create cleans up too** (plumbing#129,
  from the review of authn#123):
  - **Context:** the `certs` helpers take a `context.Context` first (a signature change, Diego), and
    signup passes the caller's.
  - **Bounded cleanup:** a cleanup delete runs on `context.WithoutCancel(ctx)` with
    `csrCleanupTimeout` (30s). A cancelled request still deletes the CSR it created, and an
    apiserver that never answers holds the signup 30s, not the 5 minutes of
    `certificateWaitTimeout`.
  - **Only our own CSR is deleted** (snowplow's review): the CSR's name is the user's, so
    another signup for the same user may hold it. The cleanup reads it and deletes it only if
    its `spec.request` is ours, with one DELETE carrying a UID precondition
    (`certs.DeleteCertificateSigningRequestUID`), so a CSR re-created in between is never
    touched. The cleanup delete from #123, which deleted by name, now works the same way.
  - **Failed create:** a create that fails may still have been stored (a timeout after the
    write). It is now cleaned up, if it is ours, a failed delete being joined after the
    create's error. A create refused outright, or a re-create that lost the name to
    another signup, leaves that signup's CSR alone.
- **2026-11-11 — Reconcile counts the caller's authorization annotations as content**
  (plumbing#124, AUDIT-4): audit v0.6.0's content hash counts the annotations authorization
  reads (`content_annotations`, `audit.AuthorizationAnnotations()`), but `canonicalContent`
  counted no annotation. A merge that changed only one would be a `metadataOnly` verdict
  next to a record whose `content_sha256` changed. `UpgradeConfig.ContentAnnotations` names
  them, and they're kept under `metadata.annotations` exactly as the hash keeps them: present
  with a non-null value. plumbing hard-codes no component's keys. The caller passes the
  schema's list, and an empty list keeps the previous behavior. A null member now counts as
absent at every depth, as c1 reads it, so a verdict never calls content changed whose hash
is the same. The three differences that remain on purpose (a ConfigMap's non-data fields,
RBAC as sets, a top-level empty list) are documented, and the parity test pins each one.
- **2026-11-11 — signup deletes its CSR** (authn#119 review): `signup.Do`/`DoWritten`
  created a CertificateSigningRequest under the fixed name of the identity (authn's own,
  `authn`), approved it, read the certificate and never deleted it. An approved CSR left
  under a well-known name is an attack surface, and it lingered until the apiserver's
  garbage collection. It is now deleted on every way out after its create. On success, a
  failed delete fails the signup so the caller retries; after any other failure the original
  error is kept, joined with the delete's when that fails too. A stale CSR from an earlier version is
  replaced by the existing AlreadyExists path, then deleted.
- **2026-11-11 — `usernames`: one definition of the rules for authn's usernames**: a demo installation's
  access-request form (identity-lifecycle) has to refuse the names authn's name guard would
  refuse, at request time. The reserved names and prefixes moved here verbatim from authn's
  guard, with `Check` for a requested username: non-empty, at most 63 characters, already
  in the DNS-1123 form authn issues, and not reserved. Whether a name is claimed or bound
  is decided in-cluster only, never on a public form, so nobody can enumerate who exists.
  The prefix `krateo:` is reserved too: platform identities a component impersonates
  (snowplow's `krateo:public`) must never be issued to a person.
- **2026-11-11 — `endpoints.StoreWritten` and `signup.DoWritten` report the write**
  (authn#119): authn records its own certificate renewal as an audit record (AUDIT-4), which
  must name the Secret written, the verb sent and the apiserver's answer. `Store` sends a
  create and, when the Secret exists, an update after the 409, and returned neither, so the
  verb could only have been guessed. `StoreWritten` returns `Written{Namespace, Name, UID,
  ResourceVersion, Verb, StatusCode}` for the request that stored the Secret, and
  `signup.DoWritten` passes it through. `Store` and `Do` are unchanged.
- **2026-11-11 — Reconcile reports every changed child** (#106): to write one
  controller audit record per child (AUDIT-4), core-provider's cdc must know each
  child the self-heal merge changed, what it sent, and whether the content changed.
  `ChangedObjects` stopped at 10 and couldn't tell a content change from a
  metadata-only one. `ReconcileResult.Objects` is a separate, uncapped list of
  `ObjectVerdict`s: the resource, name and uid, the verb sent, and one of
  `created`, `deleted`, `specChanged`, `metadataOnly`, `compareFailed`, `kept`,
  `deleteNotDone` or `deleteUnknown` (an intended deletion whose live state couldn't
  be read). It says what happened and leaves what counts to the caller, and
  `ObjectsComplete` says when the list may be missing a child. Checking helm's
  update loop showed that it lists a child under `Created` before the create runs and
  under `Updated` whatever the patch's outcome. So a failed write was counted as a
  change, in the existing counts too. A write now counts only when helm refreshed
  the object from the server (it has a resourceVersion). Failed writes are
  `createFailed` and `updateFailed` verdicts, and `ObjectsNotAttempted` counts the
  children helm never reached after a failed create. Content compares as snowplow ruled: RBAC rules and subjects as
  sets, Secrets by effective data and type. The capped diagnostic lists and their
  log lines are unchanged. Kept and not-done deletions now come from one read per
  object (`pendingDeletions`), shared by the verdicts and the `Changed` decision.
- **2026-11-10 — a retired signing key is a 401, not a 503** (#63): a token signed with
  a key authn no longer publishes got `ErrKeyUnavailable`, the same as an unreachable
  JWKS, so validators answered 503 (retry) and the portal, which offers sign-in only on
  401, left users on an error page until the token expired. Revoking leaked tokens by
  retiring their key had no clean way out. `JWKSKeySource` now reports a `kid` missing
  from the set its latest attempt fetched successfully, with that set's fetch time.
  When the token was issued before that fetch (beyond the 5s leeway),
  `ValidateWithKeySource` returns `ErrTokenInvalid` and `ErrKeyNotPublished`, because
  authn publishes a key from the moment it signs with it. Everything else stays
  `ErrKeyUnavailable`: a token issued after the cached set, such as one signed with a
  new key at the rotation moment while the refresh floor blocks a refetch; a token
  without `iat`; a latest attempt that failed; and a set with no usable key. A retired
  `kid` still in a cache younger than the TTL keeps verifying until the refresh, so a
  revocation lands within the TTL (5m by default). Callers that call `PublicKey`
  directly see `ErrKeyUnavailable` as before.
- **2026-11-08 — jwtutil `principal`**: `UserInfo`, `Actor` and `CreateTokenOptions`
  gain an optional `principal` claim, one of `human`, `agent`, `controller` or
  `service`. authn sets it from how a token was obtained, so the shared audit schema
  (installer#716) can record what kind of principal acted. On a delegated token the
  subject stays `human`, and each `act` link carries its actor's kind;
  `ActorPrincipal()` returns the outermost one. `CreateToken` refuses any other value.
  Reading is lenient: an absent, unknown or non-string kind reads as `""` and never
  fails validation, so older tokens and newer issuers don't break validators. Tokens
  created without it are unchanged.
- **2026-11-08 — `endpoints.SecretName`**: the session Secret's name,
  `<DNS-1123 username>-clientconfig`, was rebuilt by hand in `endpoints.Store`,
  `server/use/userconfig.go` and authn. Core-provider now needs it too, to delete a
  cdc's stale credential, where a near-miss deletes nothing and says nothing.
  `endpoints.SecretName(username)` is its one definition, and both plumbing call sites
  use it.
- **2026-11-08 — jwtutil `ValidateClaimsWithKeySource`**: verifies exactly like
  `ValidateWithKeySource`, which now wraps it, and returns the full `KrateoClaims`,
  registered claims such as `ExpiresAt` included. authn's `/delegate` needs the subject
  token's verified expiry, so a delegated token never outlives it; reading it from an
  unverified parse was CodeQL's `go/missing-jwt-signature-check`.
- **2026-11-08 — jwtutil `act`**: `UserInfo` and `CreateTokenOptions` gain an optional
  RFC 8693 `act` claim (`Actor`, nested for a chain). It's for authn's delegated tokens
  (AUDIT-6, installer#412): the subject stays the human, and `act` names the agent
  acting for them. Validators read `Actor()` and `DelegationChain()`. Tokens without
  `act` are unchanged, and a chain with an unnamed actor, or deeper than
  `MaxActorDepth` (8), is refused on create and on validate.
- **2026-08-07 — docs**: adopted the Krateo Documentation Standard (this bundle);
  `lint-docs` wired into CI.
- **2026-08-05 — envtest CI**: functional cache-staleness coverage for `helm/v3`
  runs against a real kube-apiserver (`make test-envtest`, `-tags envtest`) in CI
  alongside the race-enabled unit suite (#18).
- **2026-08-04 — v1.13.2**: `helm/v3` `Install` retries once on a stale-discovery
  REST-mapping miss (chart installed immediately after its CRD lands).
- **2026-08-04 — v1.13.1**: `kubeutil/objectclient.Apply` writes the server
  response back into the object — the fix for core-provider's
  CompositionDefinition deployed-digest gate never converging (desired hash was
  computed over the bare render instead of the server-defaulted object).
- **2026-08-03 — v1.13.0**: module identity migrated to
  `github.com/krateo-platformops/plumbing` (org independence; no `/v2` suffix).
- **2026-07-27 — v1.12.0**: five new `kubeutil` packages — `hasher`,
  `objectclient`, `secretref`, `rbacgen`, `dynamicwatch` — extracted as shared
  controller tooling.
- **2026-07-24 — v1.10.7 / v1.11.0**: crdgen sanitizes type-less object nodes so
  rich third-party schemas yield valid CRDs (#11); `NormalizeVersionName` exported
  (#12); the **direct JSON-Schema → structural-OpenAPI-v3 transpiler** replaced
  the legacy crdgen path (#15 RFC, #16) — see
  [crdgen/docs/ref-resolution-redesign.md](../crdgen/docs/ref-resolution-redesign.md).
- **2026-07-12 — v1.10.6**: `Upgrade` propagates `TakeOwnership` (self-healing
  adoption was silently dropped).
- **2026-07-11 — v1.10.5**: `labels` package created — the shared home for the
  cross-repo composition label keys (compile-time contract between core-provider
  and composition-dynamic-controller).
- **2026-07-09..10 — v1.10.0..v1.10.3**: the **apply-if-changed `Reconcile`**
  landed with semantic change-detection, then hardened: don't wedge on a child's
  CRD-version migration, adopt live-owned children missing from the stored
  manifest, repair the stored manifest against unserved GVKs. This is the engine
  behind CDC's no-churn self-healing Observe.
- **2026-07 — traceparent scoping**: the `krateo.io/traceparent` post-render stamp
  was scoped to `*.krateo.io` resources only — stamping every child made GKE
  re-ensure LoadBalancer Services on every reconcile (IP reserve/release thrash).
  Shipped on the `v1.7.x` maintenance line (extended through `v1.7.16`) while
  `main` was ahead.
- **2026-04-22 — v1.8.0**: the pretty logger was removed in favor of stdlib
  `slog` JSON output (a brief v1.10.x restore of `slogs/pretty` was reverted).
- **2026-02..06 — v1.0.0..v1.9.0**: the Helm `Client` introduced (v1.0.0) and
  grown: discovery cache with CRD informer (v1.6.0), REST-config + chart caching
  (v1.7.1), duplicate-resource validation (v1.7.2); crdgen fixes (concurrent
  generation race, int-or-string, min/max lengths); AWS Signature v4 request
  support; eventbus + discovery events; throttled event recorder; probes, wait,
  pgutil.
- **pre-v1.0.0**: utility-belt era (`v0.x`) — jqutil, maps, endpoints, jwtutil,
  shortid and friends accumulated as the platform services were extracted.
