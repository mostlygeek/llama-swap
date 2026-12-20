# The auth system and adding auth hooks

How requests are authenticated and authorized, and how to add a new auth
hook or grant. Written for agents: read it before changing auth, adding a
hook, or checking or adding a grant.

## Architecture

- `internal/config/auth.go`: hook names, settings types, YAML decoding,
  load-time validation, `Config.EffectiveAuth()`.
- `internal/auth/`: the runtime side.
  - `auth.go`: `Decision`, `Hook`, `Logger`, the `constructors` table,
    `NewHooks`.
  - `identity.go`: `Identity`, `Credential` and the subject.
  - `context.go`: `NewContext`, `FromRequest` and `Has`, how handlers read
    the allowing hook's `Identity` and grants.
  - `hook_<name>.go`: one file per hook, e.g. `hook_apikeys.go`.
  - `granthooks.go`: `GrantHook`, `NewGrantHooks` and the `&`/`|`
    matchers; `granthook_<condition>.go` holds one condition each, e.g.
    `granthook_sourceip.go`. `headerflag.go`: `HeaderFlag` and the flag
    names.
  - `authfile.go`: the `authFile` format (roles, keys or their hashes, grant
    lists) and its checks; `hook_authfile.go` is the hook that reads and
    re-reads it.
  - `grant/`: what an allowed request may do (authorization).
    - `kind.go`: `Grant`, `Kind[T]`, and `flag`/`newKind` for declaring
      kinds.
    - `bag.go`: `Bag`. `list.go`: `List`, the YAML grant list shared by
      `authFile` and grant hooks. `grant` imports nothing from `auth`; reading grants
      from a request is `auth.Has`, called from a package's `authgrants.go`.
    - `grant_<var>.go`: one file per grant kind, named after its variable
      in lower case, e.g. `grant_model.go` for `Model`.
      The declaring functions are unexported, so kinds exist only in this
      package.
- `internal/server/auth.go`: `CreateAuthMiddleware` runs the chain, and
  `isCrossSiteBasicAuth` is the GHSA-g4gp-qf3f-4x4w check.
- `internal/server/server.go`: `New` builds the hooks into
  `Server.authHooks`, and `routes()` registers every route through a
  `routeTable` (`internal/server/route_table.go`), which puts each one behind
  the auth chain and one access grant, or marks it public.
- `internal/swaputil/http.go`: `ExtractAPIKeyWithSource` reads the key
  (Basic password, then Bearer, then `x-api-key`) and says where it came
  from.

`config` imports nothing from `auth` except `auth/grant`, which imports
neither; `auth` imports `config`. Keep it that way: settings types live in
`config` so `config.Load` can validate them, grants included (`grant.List`).
`internal/config/granthooks.go` and `granthooks_expr.go` hold the grant
hook settings and the `rules` expression parser.

## Config

```yaml
auth:
  - use: apiKeys
    settings:
      keys: ["${env.LLAMA_SWAP_KEY}"]
  - use: allow        # optional; must be last
```

- `Config.Auth` is `[]AuthHook{Use, Settings}`. `Settings` is the
  `AuthHookSettings` interface (`Validate() error`); the concrete type
  depends on `Use`. It is nil for hooks without settings (`allow`).
- Always read the chain with `cfg.EffectiveAuth()`, never `cfg.Auth`:

  | `apiKeys` | `auth` | `EffectiveAuth()`                  |
  |-----------|--------|------------------------------------|
  | unset     | unset  | `[allow]`                          |
  | set       | unset  | `[apiKeys{keys: apiKeys}]`         |
  | unset     | set    | `auth` as declared                 |
  | set       | set    | load error                         |

  `config.Load` does not rewrite `apiKeys` into `auth`, so `RedactedYAML`
  shows what the user wrote, and configs built in tests behave like loaded
  ones.
- `AuthHook.UnmarshalYAML` reads `use`, looks it up in `authHookSettings`,
  and decodes `settings` strictly (`decodeStrict`, shared with
  `performance.monitors`). Unknown hooks, unknown keys and unknown settings
  fields are errors.
- `validateAuth` (called from `LoadConfigFromReader`) checks: not both
  `apiKeys` and `auth`; `auth: []` is an error; settings present exactly when
  the hook has a settings type; each `Settings.Validate()`; `allow` is last.
  Errors look like `auth[1] (apiKeys): settings.keys[0]: ...`.
- Macros and `${env.*}` are expanded before decoding, so settings values can
  use them with no extra code.
- With `-config-dir`, `auth` lists from several files are concatenated in
  filename order.

## Runtime

```go
type Hook interface {
    Name() string                                         // "auth[0]:apiKeys"
    Auth(r *http.Request, id *Identity) (Decision, error)
}
```

`CreateAuthMiddleware` runs, per request:

```
for each hook:
    id := &auth.Identity{}          // fresh per hook
    d, err := hook.Auth(r, id)
    err != nil   → ERROR log, 500, stop
    d == Allow   → DEBUG log; if id.Credential() == CredentialBasic and the
                   request is cross-site → 403; else next handler with
                   auth.NewContext(id) (sealed); stop
    Deny / Pass  → DEBUG log, try the next hook
end of chain     → INFO log, 401 with a Bearer challenge for the UI and browser requests
                   and a Basic challenge for other clients
```

Before each hook runs, the middleware sets the Tailcat client node key on
its fresh `Identity` (`TailcatNode()`, empty off the Tailcat listener).
Tailcat is the transport, not a credential, so the key is there whichever
hook allows and the `tailcatNode` grant condition can match it.

Each hook gets its own `Identity`, so a credential or grant set by a hook
that didn't allow the request is dropped and can't leak into a later hook's
Allow.

Rules every hook relies on:

- **Only `Allow` grants access.** `Deny` (a credential was presented and
  isn't accepted) and `Pass` (no opinion, e.g. no credential) behave the
  same and only differ in the debug log. `Deny` is the zero value. No hook
  can veto a later hook's Allow; adding that would be a new `Decision`.
- **An error means "could not decide"**, not "denied". It stops the chain
  with a 500. Return `Deny`/`Pass` for bad or missing credentials, never an
  error.
- **Hooks are shared across all requests** and must be safe for concurrent
  use. Per-request state goes on the `Identity`. Build everything in the
  constructor; `Auth` should not do I/O unless the hook's purpose requires it.
- **Set the credential on Allow.** A hook that accepts a credential from the
  request calls `id.SetCredential(...)`. That's what enables the cross-site
  Basic check. `allow` leaves `CredentialNone`, so open access skips it.
- **Set grants on Allow.** Only the allowing hook's grants reach the
  handlers, and a request with none can do nothing that checks a grant. See
  [Grants](#grants).
- **Set the subject on Allow when the hook knows who it is.** `authFile` sets
  the key's name with `id.SetSubject`. It is logged, so never key material.
- **Never log or store key material**, including on the `Identity` or in a
  grant. Errors about a key file are logged, so they say where a problem is,
  never what the file says there: a key pasted into the wrong field would
  end up in the log.
- Compare secrets with `crypto/subtle.ConstantTimeCompare` against every
  candidate (see `keySet.check` in `hook_apikeys.go`, which other key-based
  hooks should reuse). `authFile` keeps every key as its SHA-256, so it
  hashes the presented key once and compares digests.
- `Auth` returns only a decision; it cannot write a response, redirect or set
  cookies. A browser login flow (OAuth) does not fit this interface and needs
  its own design.

Building:

- `server.New` calls `auth.NewHooks(cfg.EffectiveAuth())` before anything
  else. A constructor error (e.g. an unreadable file) fails startup, or on a
  hot reload keeps the old server running and logs the error.
- Files a hook reads are read in its constructor. A hook that re-reads its
  file at runtime (`authFile`) does it on the request path, at most every
  few seconds, not in a goroutine: hooks have no `Close`, and a config
  reload builds a new chain, so a goroutine would outlive its hook.
- `NewHooks` takes a `Logger` (may be nil) and hands each constructor one
  that prefixes messages with the hook's name, for events outside a single
  request, such as a file changing. Per-request decisions are logged by the
  middleware.
- The health checks and static UI assets are outside the chain. The UI checks
  access with `GET /api/ui/session`, which reads the session cookie, and
  submits a Bearer key to `POST /api/ui/session`. Both need the `operator`
  grant, so a key without it can't sign in. The POST sets an encrypted,
  HttpOnly, SameSite=Strict session cookie for same-origin requests. Sign-in
  attempts are limited to two per second with a burst of ten per direct peer
  IP (or IPv6 /64), before the chain runs.
  Clients connected through the same reverse proxy share its allowance.
  Auth middleware checks the key in the cookie through the current hook chain
  and strips the cookie before the request goes downstream. Explicit API
  credentials take precedence. The encryption key is process-local and
  survives a config reload, unless `ui.session.secret` sets it.
- The cookie seals the key with the sign-in time, the last renewal, an expiry
  set from `ui.session.ttl` and capped at `ui.session.maxLifetime` after
  sign-in, and the Secure flag and cookie path sign-in chose, which renewal
  and sign-out reuse whatever the later request shows. A session past its
  expiry, unused for the current ttl since its last renewal, or older than the
  current maxLifetime is no session at all, so lowering either applies to
  sessions already issued. `GET /api/ui/session` renews it only when the probe
  sends `X-Llama-Swap-Renew: 1`, which the UI does on load and when someone
  clicks or types, at most once a minute; the probe after a refused request
  and requests in the background never renew. An event or log stream a session
  opened ends when that session would under the current settings
  (`uiSessions.end`, `uiSessionStreamContext`), judged from the cookie that
  opened it, so a stream in use reconnects about once per ttl with the renewed
  cookie; the UI's event, log and model log views all reconnect. `DELETE
  /api/ui/session` expires the cookie, from the UI's own pages only; sessions
  are not stored, so a copied cookie lasts until it expires.

## Grant hooks

Auth decides whether a request gets in; the top-level `grants` list adds
grants to one that did, by what is true of it. Config:

```yaml
grants:
  - use: sourceIP
    settings: {cidrs: [192.168.1.0/24]}
    grants: [operator]
  - use: rules            # no grants of its own
    settings:
      rules:
        - when: "sourceIP(10.0.0.0/8) & keyName(ci-*)"
          grants: [{allowHeaderFlag: no-capture}]
```

```go
type GrantHook interface {
    Name() string                                              // "grants[0]:sourceIP"
    Grants(r *http.Request, id *Identity) (*grant.Bag, error) // nil: no match
}
```

- `CreateAuthMiddleware` runs every grant hook after a hook allows the
  request and the cross-site Basic check passes, and merges each returned
  bag into `id.Grants()` before `NewContext` seals it. An error is a 500.
  A refused request never reaches the grant hooks.
- Every hook and every rule runs; matches accumulate. Order doesn't matter.
- Bags are built once in `NewGrantHooks` and shared by every request: return
  them, don't change them.
- A condition that can't tell is false (no subject, unparsable
  `RemoteAddr`, no Tailcat node). That is why the expression language has no `!`.
- `server.New` builds `Server.grantHooks` with `auth.NewGrantHooks`. Tests
  that build a `Server` by hand and need them set it themselves.

Each condition's settings type is both a hook's `settings` and a function in
`rules` expressions. To add one, e.g. `host`:

1. `internal/config/granthooks.go`: a `GrantHookHost` name, a
   `GrantHostSettings` with `yaml` tags and `Validate()`, and a line in both
   `grantHookSettings` and `grantConditions` (how call arguments map to its
   fields).
2. `internal/auth/granthook_host.go`: a `matcher`, and a case in
   `newMatcher`.
3. Schema (`grants.items`: the `use` enum and an `if`/`then` branch), the
   grants section of the API keys KB guide, and tests:
   `TestAuth_GrantHook<Cond>`, `TestConfig_GrantHooksLoadErrors`,
   `TestConfig_GrantExpr`, `TestConfig_SchemaChecksGrantHooks`.

### Header flags

`allowHeaderFlag: <pattern>` lets a request change how it is handled with an
`x-llama-swap-<flag>` header. Grants only permit: the behavior applies when
the header is sent **and** the grant is held, checked with
`auth.HeaderFlag(r, name)` or `auth.HeaderFlagTrue(r, name)` inside a
`can...` function in the package's `authgrants.go`. After the
grant hooks run, `CreateAuthMiddleware` calls
`auth.StripUngrantedHeaderFlags`, which removes every ungranted
`x-llama-swap-*` header (unknown flags too, except `X-Llama-Swap-UI`), so a
peer that trusts its configured key more can't be steered by the client. Declare each
flag name as a constant in `headerflag.go` and list it in the KB guide's
header flag table. `FlagNoCapture` is checked, with the `SkipCapture` grant, by
`canSkipCaptures` in `internal/server/authgrants.go`.

## Grants

Hooks authenticate; grants authorize. A hook that allows a request records
what it may do on `id.Grants()`, and packages ask through their own
`authgrants.go`.

```go
// in a hook, before returning Allow
id.Grants().Set(grant.Model("qwen*"))

// in internal/server/authgrants.go
func canUseModel(r *http.Request, modelID string) bool {
    return auth.Has(r, grant.Model(modelID))
}

// in a handler
if !canUseModel(r, modelID) {
    swaputil.SendResponse(w, r, http.StatusForbidden, "forbidden: model not allowed")
    return
}
```

### authgrants.go

Every package that checks grants does it in one file, `authgrants.go`, so
what each grant means to that package is read in one place:

- One unexported function per question, named `can<Verb>...`:
  `canUseModel`, `canAccessRoute`, `canSkipCaptures`, `canSendHeaderFlag`.
- Signature `can...(r *http.Request, ...) bool`. Checks fail closed:
  anything a check can't answer (no `Identity`, a lookup that fails) is
  `false`, and it logs the failure itself if that matters.
- The body is the package's business: `auth.Has`, header
  flags, or several combined. Outside `authgrants.go`, call the
  `can...` functions, never `auth.Has` directly.
- Current files: `internal/server/authgrants.go` and
  `internal/auth/authgrants.go`.

Model:

- A `Grant` is a kind plus a value. A `Bag` is the set of a request's grants.
- A kind is either a flag (`Operator`) or a `Kind[T]`, a typed constructor:
  `grant.Model("mysource/qwen*")`. A wrong value type doesn't compile.
- `auth.Has(r, q)` is true when an entry of `q`'s kind matches `q` under the
  kind's match rule. Flags match when present.
- `anonymous` sets only its `settings.grants`, and only on a request with no
  `Authorization` or `x-api-key` header; any such header makes it pass.
- **No wildcard grant.** `allow` and `apiKeys` set `grant.FullAccess`
  (`grant/fullaccess.go`): `inference`, `operator`, `upstream`,
  `model: "**"` and `allowHeaderFlag: "*"`. It is a fixed list, so a new
  kind isn't part of it until it is added there. The `root` grant was
  removed; `grant.Parse` tells a config that still uses it what to write.

Rules:

- **Default deny.** A request without a matching grant gets `false`,
  including a request that never went through the chain.
- **Grants only add.** `Set` never fails and nothing removes a grant.
  Several entries of one kind combine: any match is enough.
- **Read-only after auth.** `auth.NewContext` seals the `Identity` and its
  `Bag`: `SetCredential` or `Set` after that panics. Handlers get the
  `Identity` with `auth.FromRequest(r)` (nil if the request skipped the
  chain). Only the middleware and tests call `auth.NewContext`.
- Don't change a value after setting it.

Current kinds:

| Kind | Value | Matches |
|------|-------|---------|
| `Inference` (`grant_inference.go`) | flag | the model endpoints and `/v1/models` |
| `Upstream` (`grant_upstream.go`) | flag | `/upstream/`, `/comfyui/`, `/audiocpp/` |
| `Operator` (`grant_operator.go`) | flag | the UI, `/api/*`, `/logs`, `/metrics`, `/running`, `/unload` |
| `Model` (`grant_model.go`) | `string` pattern | the fully qualified local or peer model ID a request is routed to |
| `AllowHeaderFlag` (`grant_allowheaderflag.go`) | `string` pattern | the short name of an `x-llama-swap-<flag>` header |
| `SkipCapture` (`grant_skipcapture.go`) | flag | itself; not in `FullAccess` |

`SkipCapture` changes behavior instead of permitting it, so it stays out of
`FullAccess`: otherwise every `apiKeys` and `allow` request would skip
capture. `canSkipCaptures` in `internal/server/authgrants.go` combines it
with the `no-capture` header flag.

`Inference`, `Upstream` and `Operator` are access grants: every route that
goes through the auth chain needs exactly one, checked by the `routeTable`
before the handler runs (`403 forbidden: <grant> not granted`).
`TestServer_RouteAccess` lists every route with its grant, so adding a route
means adding it there too.

`/v1/models` lists a name only when requesting it would pass the `Model`
check (`Server.modelNameGranted`, through `canUseModel`): the active profile's pin applied first,
then an alias by its model, a peer model by its fully qualified name, a
`pin` selector by its first target and any other selector when any target
is allowed. Anything answered before `Server.route`, like configured voices,
must make the same check itself.

`Model` patterns: `*` matches within one `/`-separated segment, `**`
across segments, everything else is literal. `mysource/qwen*` matches
`mysource/qwen-32b` but not `mysource/model`, `othersource/qwen-7b` or
`mysource/qwen/32b`; `*` alone matches only IDs with no namespace, and `**`
matches every ID. Patterns are compiled to an anchored regexp when `Set`
runs, not on each `Has`.

`Model` is checked in one place: `Server.route` (`internal/server/server.go`),
which every client request for a model goes through just before the local or
peer router, after aliases, selectors and profiles have settled the model
ID. A peer model asked for by its short name (`qwen`) is checked against its
fully qualified name (`gpu/qwen`), so the answer doesn't depend on the name
the client used. A request without the grant gets a 403. Don't call
`s.serveLocal`, `s.local.ServeHTTP` or `s.peer.ServeHTTP` from a handler:
that would skip the check, and `TestServer_RoutersOnlyCalledFromRoute`
fails. Startup preload is the one
exception; it is internal and has no `Identity`.

### Adding a grant kind

1. Declare it in `grant/grant_<var>.go` with a doc comment saying what it
   allows. Use `flag(name)` for yes/no grants, or `newKind(name, parse,
   compile, match)` for typed ones: `parse` reads the value written in a
   config file and rejects ones that can never match, `compile` turns a
   stored value into the form `match(have, want)` compares, once, in `Set`.
2. Write the match rule so that a missing grant denies. A limit is a grant
   too: unset means not allowed, not unlimited.
3. Add a `can...` function for it to the checking package's
   `authgrants.go` and call that from the handler, or from route middleware
   for a whole group of endpoints.
4. Have the hooks that should give it call `Set` before returning `Allow`.
5. Test the match rule in `grant/grant_<var>_test.go` (`TestGrant_<Kind>`, a
   table of grant, query and result), and the handler's 403.

Kind names are config vocabulary: `grant.Parse` reads them from an
`authFile`'s `grants:` lists (`- operator`, `- model: "qwen*"`), so treat them as
public API. A new kind that gates something already reachable takes access
away from existing `authFile` keys; prefer kinds that only widen.

## Adding a hook

Example: a hook named `myHook` with a `path` setting.

1. **`internal/config/auth.go`**
   - Name constant: `AuthHookMyHook AuthHookName = "myHook"`.
   - Settings struct with `yaml` tags and a pointer-receiver `Validate()`
     that reports errors as `settings.<field>: ...`. Validate everything that
     doesn't need I/O here (required fields, absolute paths, formats).
   - One line in `authHookSettings`:
     `AuthHookMyHook: func() AuthHookSettings { return &AuthMyHookSettings{} }`.
     Use `nil` if the hook takes no settings.
2. **`internal/auth/hook_myhook.go`**
   - Unexported type `hookMyHook` with
     `Auth(*http.Request, *Identity) (Decision, error)`.
   - Constructor `newHookMyHook(s config.AuthHookSettings, log Logger) (authorizer, error)`
     that starts with `settings := s.(*config.AuthMyHookSettings)`. The
     assertion may panic: a mismatch is a bug in the two tables, caught by
     `TestAuth_ConstructorsMatchConfig`.
   - Do I/O and parsing here; wrap errors with useful context (file path,
     line number). `NewHooks` prefixes `auth[i] (myHook): `.
   - Before returning `Allow`, set the request's grants on `id.Grants()`.
     Give `grant.FullAccess` only to credentials that should have full
     access.
3. **`internal/auth/auth.go`**: one line in `constructors`.
4. **`docs/config-schema.json`** (the canonical schema; edit it in place):
   add the name to the `use` enum and its description, and add an
   `if`/`then` branch for its settings under `auth.items.allOf`
   (`additionalProperties: false`).
5. **Redaction**: if a setting holds a secret, make sure its field name is
   caught by `secretKeyHints` (substring) or `secretKeyNames` (exact) in
   `internal/config/redact.go`, and test it with `RedactedYAML("auth")`.
   Secret values otherwise leak through the MCP `config__get_config` tool.
6. **Docs**: add the hook to the auth chain section of
   `docs/kb/guides/api-integration/api-keys-and-auth.md`, with a working
   config and what goes wrong. Update the commented `auth` block in
   `docs/config.example.yaml` (it must stay commented: the example sets
   `apiKeys`, and the schema refuses both).
7. **Tests**:
   - `internal/auth`: `TestAuth_<Hook>` for each decision (allow, deny,
     pass), the credential and grants it records, and constructor errors.
   - `internal/config/auth_test.go`: settings decode and each `Validate`
     error, in `TestConfig_AuthLoadErrors`.
   - `internal/config/config_schema_test.go`: good and bad settings in
     `TestConfig_SchemaChecksAuthHooks`.
   - `internal/server/auth_test.go`: if the hook accepts Basic credentials,
     add it to the cross-site Basic case.

## Testing gotchas

- Tests that build a `Server` by hand or change `s.cfg` and re-run
  `s.routes()` must also set `s.authHooks = mustAuthHooks(s.cfg)`
  (`internal/server/server_test.go`). Otherwise the old chain keeps running.
- `stubHook` in `internal/server/auth_test.go` returns a fixed decision or
  error, for testing the runner without real hooks.
- To test a handler's grant check, build an `Identity`, set its grants and
  attach it: `r = r.WithContext(auth.NewContext(r.Context(), id))`.
- Run `go test ./internal/auth ./internal/config ./internal/server`, then
  `make test-dev`.
