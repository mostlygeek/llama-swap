# gosec suppressions (false positives)

`make gosec` runs `gosec` against `GOOS=linux`, `darwin`, and `windows` and is
expected to report **zero findings** in CI. Every gosec finding in `internal/`
has been reviewed. The genuine ones were **fixed by handling the error / adding
a limit**, not suppressed:

- All `G104` unhandled-error findings were fixed by explicitly handling or
  discarding the error (`_ =` / `_, _ =`), across `internal/` and `cmd/`.
- All `G112` slowloris findings were fixed by setting `ReadHeaderTimeout` on
  every `http.Server` (`llama-swap.go`, `cmd/*`).

The remaining findings are false positives or by-design, suppressed inline with
a documented `// #nosec <rule> -- <reason>` marker. This file is the
human-readable audit ledger for those suppressions. Policy (per `AGENTS.md`):
suppress a false positive at the exact line with a one-line justification —
never restructure code to dodge the scanner, and never blanket-disable a rule.

The five `G202` SQL-concatenation suppressions retired on 2026-12-21 with the
store port: the old `internal/store/store.go` dynamic-WHERE builder was
replaced by `internal/store/sqlite`, whose queries bind every value and take
sort columns from a whitelist (no markers needed).
When you add or remove a `#nosec`, update this file.

To list the live markers at any time:

```sh
grep -rn "#nosec" internal/
```

Total: **118** suppressions across **18** rules (G103 ×23, G104 ×22, G115 ×22, G304 ×13, G204 ×9, G202 ×8, G404 ×4, G117 ×2, G118 ×2, G120 ×2, G710 ×3, G124 ×3, G401 ×1, G407 ×1, G505 ×1, G703 ×1, G705 ×1).

---

Header counts are enforced `#nosec` markers (TestNosecLedgerInSync); grouped prose below may describe several sites per marker.

## G115 — integer overflow in numeric conversions · 22 markers · HIGH

**Verdict: false positive on the supported 64-bit build targets.**

Every flagged expression converts a bounded system/hardware counter — RAM/VRAM
byte counts (divided down by `1024*1024`), GPU utilization percentages, or
fixed-width syscall fields — read from gopsutil / mactop / LACT / the Windows
D3DKMT and PDH APIs. The values are physically bounded well below `MaxInt`/the
target width on the 64-bit targets the project ships (`amd64`, `arm64`).
The `internal/hw/dxgi_windows.go` sites reinterpret DXGI `HRESULT` status codes
and the fixed 32-bit LUID ABI field: an `HRESULT` is defined as a 32-bit value,
so truncating the syscall `uintptr` return to 32 bits and testing its sign bit
is the documented Win32 `SUCCEEDED`/`FAILED` semantics, not an overflow.
Files: `internal/perf/{monitor_unix,monitor_darwin,monitor_windows,gpu_parse,d3dkmt_windows,pdh_windows}.go`,
`internal/hw/{detect_linux,dxgi_windows}.go`.

## G103 — use of unsafe.Pointer · 23 markers · (info)

**Verdict: required, by design.** All sites are in the Windows GPU/adapter
telemetry syscall paths (`internal/perf/monitor/d3dkmt_windows.go`, `pdh_windows.go`,
`internal/hw/dxgi_windows.go`, `internal/process/treecleanup_windows.go`), where
`unsafe.Pointer` is mandatory to marshal fixed-layout structs and COM vtable
pointers across the `syscall`/`golang.org/x/sys/windows` boundary. There is no
safe alternative for these OS ABIs.

## G401/G505 — SHA-1 for the websocket handshake · 2 sites · MEDIUM

**Verdict: false positive.** `internal/server/realtime_defer.go` computes the
`Sec-WebSocket-Accept` response value with `sha1.Sum(key + websocketGUID)`
(upstream #1299 realtime port). RFC 6455 §4.2.1 mandates exactly this
SHA-1 digest for the websocket opening handshake; it is a protocol
constant, not a cryptographic primitive choice, and its "weakness" is
irrelevant to a value that only proves the peer understood the handshake.
The import marker covers G505, the digest line G401.

## G204 — subprocess launched with a variable · 8 sites in `internal/` (+2 in `cmd/`) · MEDIUM

**Verdict: by design — this is the product.** llama-swap's core function is to
launch operator-configured model server commands (`cmd`, `cmdStop`) and helper
tools (`nvidia-smi`, `rocm-smi`, `xpu-smi`, `powermetrics`). The command source is the
operator's trusted config, not attacker input.
Files: `internal/process/{process_command,runtime_windows}.go`,
`internal/perf/{monitor_unix,monitor_darwin,monitor_windows}.go`,
`internal/hw/{detect_linux,intel_linux}.go`; the `cmd`/`cmdStop` launches in
`internal/process/process_command.go` account for two of the sites, and
`cmd/vllm-wrapper/main.go` carries two more outside the audit test's scope.

## G304 — file inclusion via variable · 13 sites · MEDIUM

**Verdict: false positive.** Every path is either the operator-supplied config
file (`internal/config/{config,merge,load_windows}.go`), the operator-supplied
Tailcat key file from the `-listen-tailcat` flag
(`internal/tailcat/transport.go`), or an internally
constructed sysfs/hwmon path enumerated by the kernel
(`internal/hw/{detect_linux,amd_linux}.go`, `internal/perf/monitor/sysfs_linux.go` —
the GPU telemetry provider reads `/sys/class/drm/*/` + `/proc/<pid>/fdinfo/`
paths it derives from `ReadDir` listings, never from request input). None
derive from request input.

## G404 — weak random number generator · 4 sites · HIGH

**Verdict: false positive.** `internal/router/loading.go` uses `math/rand` only
to spread load and jitter across ready processes. This is not a security or
cryptographic context; a CSPRNG would add cost without benefit.

## G202 — SQL string concatenation · 8 sites · MEDIUM

**Verdict: false positive.** `internal/store/sqlite` builds its `WHERE`
clauses with `?` placeholders and appends only whitelist-built fragments (the
sort-column map, bucket-bounds literals). No user input reaches the SQL text;
`TestActivity_SortColumnsCoverStoreKeys` pins the whitelist to the accepted
sort keys. This replaces the five markers the pre-port
`internal/store/store.go` carried. The eighth site is the prune batch
delete (rowids collected from the walked batch).

## G124 — cookie attribute from computed value · 3 sites · MEDIUM

**Verdict: by design.** `internal/server/ui_auth.go` builds the UI session
cookie through `uiSessionCookieFor`, which sets HttpOnly, SameSite=Strict
and a Secure flag computed from the request's TLS or Origin/Referer scheme —
so the cookie keeps working behind both direct TLS and TLS-terminating
reverse proxies. gosec cannot see through the computed value. The sign-out
path expires the same cookie at the path sign-in set.

## G407 — hardcoded IV/nonce · 1 site · HIGH

**Verdict: false positive.** `internal/server/ui_auth.go` calls
`aes.NewCipher` + `cipher.NewGCM` and passes a nil nonce to `Seal`, which
makes AES-GCM generate a fresh random nonce per session value; the nonce is
embedded in the output. gosec reads the literal `nil` as a hardcoded IV. The
28-byte header (version/flags/timestamps/path length) is authenticated
together with the API key.

## G117 — marshaling of a struct with a sensitive field · 2 sites · MEDIUM

**Verdict: false positive.** `internal/config/redact.go` marshals the config as
the first step of `RedactedYAML`/`ConfigTopLevelKeys`, which then scrub the
credential-named keys (`apiKeys`) before returning. The marshaled intermediate
never leaves the function un-redacted.

## G120 — unbounded form parsing · 2 sites · MEDIUM

**Verdict: false positive.** `internal/swaputil/http.go` parses multipart forms
with an explicit `MaxMultiPartSize` (32 MB) in-memory bound. A hard total-size
cap would break the large audio/image uploads this proxy must forward.

## G710 — open redirect · 3 sites · MEDIUM

**Verdict: false positive.** `internal/server/comfyui.go` (moved from
`internal/server/api.go` by the upstream #1145 port), `internal/server/api.go`,
and `internal/server/audiocpp.go` (upstream #1223 port) issue relative,
same-origin redirects with fixed `/comfyui/`, `/upstream/`, and `/audiocpp/`
prefixes; only the query string is carried over and the host is never
user-controlled.

## G104 — errors unhandled · 22 markers · LOW

**Verdict: false positive.** `internal/swaputil/http.go` `extractContext`'s
multipart cleanup defer calls `r.MultipartForm.RemoveAll()` as best-effort
temp-file removal (upstream #1409). It runs in a `defer` while returning the
real result; a removal failure leaves an orphaned temp file but cannot affect
the request outcome, and there is no meaningful recovery action.

**Plus 12 sites in `internal/store/sqlite` + `internal/server`** and 1 in `internal/server/legacy_pins.go` (best-effort rows.Close after scanning) (upstream's backend): `Close()`
on databases/rows in error paths and mid-loop `rows.Close()` before
returning the real error — best-effort cleanup where the original error is
what propagates; a Close failure there is unactionable.

## G118 — goroutine uses context.Background · 2 sites · MEDIUM

**Verdict: by design.** `internal/server/ui_auth.go` seal/unseal round-trips
int64 Unix seconds through uint64 and back (values written by the same
server, clamped non-negative on write) — the conversion is exact.
`internal/process/process_command.go` starts the process
lifecycle goroutine, which intentionally outlives any single request context.
`internal/process/busy.go` starts the busy-check poller the same way; it is
bounded by generation checks (`busyGen`) and the process leaving `StateReady`.

## G703 — path traversal via taint · 1 site · HIGH

**Verdict: false positive.** `internal/perf/monitor_unix.go` reads the LACT
daemon socket path from the operator-configured `LACT_DAEMON_SOCKET_PATH`
environment variable.

## G705 — XSS via taint · 1 site · MEDIUM

**Verdict: false positive.** `internal/server/log.go` streams log history as
`text/plain` with `X-Content-Type-Options: nosniff`, so the browser never
interprets it as HTML.
