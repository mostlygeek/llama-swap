---
title: API keys, access control, and keeping secrets out of your config
summary: Require API keys with apiKeys or an auth hook chain; no per-key limits or permissions; use env macros for secrets.
category: guides
tags: [security, api-keys, auth, secrets, env, rate-limit, users, permissions, access-control]
config_keys: [apiKeys, auth, macros, peers.*.apiKey, models.*.env]
updated: 2026-12-05
---

# API keys and keeping secrets out of your config

## Requiring a key

By default llama-swap is unauthenticated. Add `apiKeys` and every request needs
one:

```yaml
apiKeys:
  - "sk-hunter2"
```

Clients may present it as `Authorization: Bearer <key>`, `x-api-key: <key>`, or
HTTP Basic. The web UI and everything under `/api/` are covered too.

A handful of static files stay reachable without a key regardless:
`/favicon.ico`, `/ui/site.webmanifest`, and the two icons it references
(`/ui/web-app-manifest-192x192.png`, `/ui/web-app-manifest-512x512.png`).
Browsers fetch all of these themselves — the favicon for the tab, the
manifest and its icons to decide whether to offer installing llama-swap as a
PWA — and have no way to attach your API key to those requests.

Generate a real one:

```console
$ printf "sk-%s\n" "$(head -c 48 /dev/urandom | base64)"
```

Multiple keys are allowed, which is how you rotate without downtime: add the
new key, move clients over, remove the old one.

All keys are equivalent. llama-swap has no per-key rate limiting, user
accounts, roles, or per-key permissions. Put a reverse proxy or API gateway in
front of llama-swap when you need those controls.

**`apiKeys` is not a substitute for a firewall.** llama-swap starts processes
on your machine. Do not expose it to the internet on the strength of a bearer
token alone.

## The auth chain

`auth` is the longer form of `apiKeys`. It is an ordered list of hooks.
llama-swap runs them in order until one allows the request. If none does,
the request gets a `401`.

```yaml
auth:
  - use: apiKeys
    settings:
      keys: ["${env.LLAMA_SWAP_KEY}"]
```

The hooks:

- `apiKeys`: allows a request whose key is in `settings.keys`.
- `allow`: allows every request. It must be the last hook. On its own it is
  the same as setting no auth at all.

`apiKeys: [...]` at the top level means exactly the same as an `auth` list
with one `apiKeys` hook. You can't set both: config loading fails with
`apiKeys and auth cannot both be set`. With neither, every request is
allowed.

With `-config-dir`, `auth` lists from several files are joined in filename
order. So an `allow` in an early file followed by hooks in a later one fails
with `must be the last hook`.

Set `logLevel: debug` to see which hook allowed, denied or passed each
request. Refused requests are logged at info level.

## Basic auth is refused on cross-site requests

When you log in to the UI through the browser's password prompt, the browser
remembers that Basic login and sends it with every request to llama-swap,
including ones another web page starts (an image tag or a form post). So that
another site can't unload models or start generations with your login,
llama-swap answers `403 forbidden: cross-site request with browser
credentials` when a Basic-authenticated request is marked cross-site or
same-site by the browser (`Sec-Fetch-Site`), or, for browsers without that
header, carries an `Origin` whose host differs from `Host` on a non-GET
request. A plain link from another site to `/ui/` still works.

Bearer and `x-api-key` credentials are not affected, nor are non-browser
clients. If a browser app on another origin gets that 403, have it send
`Authorization: Bearer <key>` instead of relying on the browser's Basic login.

## Keep the keys out of the file

Use env macros so the config itself is safe to commit:

```yaml
apiKeys:
  - "${env.LLAMA_SWAP_KEY}"
  - "${env.LLAMA_SWAP_KEY_ROTATE}"
```

`${env.VAR}` is substituted before anything else. **If the variable is not set,
config loading fails with an error** — which is what you want. A typo becomes a
startup failure rather than an instance running with an empty key list.

The same applies anywhere a secret appears:

```yaml
peers:
  openrouter:
    proxy: https://openrouter.ai/api
    apiKey: ${env.OPENROUTER_API_KEY}
    models: [z-ai/glm-4.7, moonshotai/kimi-k2-0905]

models:
  hf-model:
    env:
      - "HF_TOKEN=${env.HF_TOKEN}"
    cmd: llama-server --port ${PORT} -hf some/repo
```

## How peer keys are used

`peers.*.apiKey` is injected into outgoing requests to that peer, as **both**
`Authorization: Bearer <key>` and `x-api-key: <key>`. Leave it blank and no key
is added. It accepts a macro, so use `${env.*}`.

This is the key llama-swap presents *to* the peer. It is unrelated to the
`apiKeys` clients present *to* llama-swap.

## What ends up in your config file

Worth being aware of, because config files get pasted into issues and chats:

- `apiKeys` — literal keys, unless you used env macros
- `peers.*.apiKey` — literal peer keys, same
- `models.*.env` — literal `NAME=value` pairs
- `models.*.cmd` / `cmdStop` — full command lines, which often carry
  `--api-key` flags and absolute paths
- `macros` — **after** env substitution has already run

That last one is the non-obvious one: a macro like
`llama: "llama-server --api-key ${env.KEY}"` holds the resolved secret once the
config is loaded.

Before sharing a config, strip those. Redact rather than delete so the shape of
the problem survives.

## Related

- `reference/config/apiKeys`, `reference/config/peers`
- `guides/configuration/macros` — how env macros resolve
