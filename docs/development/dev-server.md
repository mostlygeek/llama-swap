# Dev server: llama-swap + the Vite dev UI

How an agent stands up a live llama-swap and the UI dev server so the user
can try a feature interactively while it is being built. You start the
services yourself, you stop them when you are done, and you tell the user
where to point their browser.

Two services, both on all interfaces:

| Service    | Address           | What it is |
|------------|-------------------|------------|
| llama-swap | `0.0.0.0:54321`   | the real server, `go run` against your working tree |
| vite dev   | `0.0.0.0:5173`    | the UI with hot reload, proxying API calls to llama-swap |

The vite dev server proxies `/api`, `/logs`, `/upstream`, `/unload`, `/v1`
and `/sdapi` (websocket upgrades included) to `LLAMA_SWAP_URL`, which
defaults to `http://localhost:8080` (see `ui/vite.config.ts`). Pointing it
at 54321 is what keeps a test server from colliding with a real one.

## 1. Create a config for what you are working on

Write a config in `build/` (gitignored), named for the feature, e.g.
`build/<topic>-dev.yaml`. Design it to exercise the change under
development: the hooks, monitors, models or routes involved, not a generic
config. Validate it first:

```
go run . -config build/<topic>-dev.yaml -validate
```

For backend behavior you cannot get from a real model (or should not pay a
GPU for), use `fake-model`, a tiny OpenAI-compatible server in this repo:

```
go build -o build/fake-model ./cmd/fake-model
```

```yaml
models:
  fake:
    cmd: ./build/fake-model -listen 127.0.0.1:${PORT} -tokens 300 -tps 300
```

`-listen` must match the model's `proxy`. llama-swap starts the model on the
first request, so the port is free until then. See
`docs/kb/guides/tools/fake-model.md` for the flags (load time, tps, cache
tokens). If the config touches auth, see `docs/development/auth-system.md`
for the hook chain and a sample `auth-test.yaml` lives in `build/` after
running the auth workflow.

## 2. Start llama-swap

Logs and PID files go in `build/dev-server/` (gitignored). Run this from the
repo root; the later steps use `$LOGDIR`:

```
LOGDIR="$PWD/build/dev-server"
mkdir -p "$LOGDIR"
```

From the repo root, in the background. `setsid` starts a new process
group, and the shell inside it records its own PID, which is the group ID
step 5 stops (`$!` is not: `setsid` may fork first):

```
setsid sh -c 'echo $$ > "$1"; shift; exec "$@"' sh "$LOGDIR/llamaswap-dev.pid" \
  go run . -config build/<topic>-dev.yaml -listen 0.0.0.0:54321 \
  > "$LOGDIR/llamaswap-dev.log" 2>&1 < /dev/null &
```

No `embed_ui` tag here: the UI is served by the vite dev server, which is
the one exception to the always-embed rule in `AGENTS.md`. Add
`-watch-config` if you will be editing the config while the server runs.

## 3. Start the vite dev server

```
cd ui
[ -d node_modules ] || npm ci
LLAMA_SWAP_URL=http://127.0.0.1:54321 \
  setsid sh -c 'echo $$ > "$1"; shift; exec "$@"' sh "$LOGDIR/vite-dev.pid" \
  npm start -- --strictPort \
  > "$LOGDIR/vite-dev.log" 2>&1 < /dev/null &
cd ..
```

`--strictPort` makes vite exit if 5173 is taken instead of moving to 5174,
so the URLs below stay right. If the check in step 4 fails, read
`vite-dev.log` and tell the user the port is in use rather than picking
another.

## 4. Verify, then report to the user

Check both are actually serving before claiming success:

```
curl -s http://127.0.0.1:54321/health
curl -s -o /dev/null -w "%{http_code}\n" http://127.0.0.1:5173/
```

Then tell the user both addresses, using the machine's LAN address when
they are not on it (`hostname -I` for candidates):

- the dev UI: `http://<host>:5173`
- llama-swap: `http://<host>:54321` (also the API base and the log tail at
  `/logs`)

Include any credentials the config needs (API keys, etc.) and one example
curl for the feature under test.

**Auth caveat:** the UI never sends an API key, so with an auth chain in
the config its proxied calls get 401. Verify auth behavior with curl, and
for UI-centric work use a keyless config (or a chain ending in `allow`).
Both services listen on all interfaces, so that gives anyone who can reach
the machine Root: they can run inference and unload models. Use it only on
a trusted network, and tell the user it is open.

## 5. Stop everything when you exit

Do not leave the services running when your session ends. Stop the process
groups you started, which takes `go run`'s compiled binary and vite's node
process with them, then check nothing survived:

```
for f in "$LOGDIR"/llamaswap-dev.pid "$LOGDIR"/vite-dev.pid; do
  [ -f "$f" ] && kill -- -"$(cat "$f")" && rm "$f"
done
sleep 2
pgrep -af '[b]uild/fake-model|-dev[.]yaml|vite --[s]trictPort' || echo "all stopped"
```

llama-swap starts each model in its own process group and stops them when
it shuts down, so fake-model normally exits with it; the `pgrep` catches one
that did not. Kill any survivor that belongs to this session, and tell the
user you stopped the dev server.