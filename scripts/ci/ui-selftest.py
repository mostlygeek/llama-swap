#!/usr/bin/env python3
"""UI selftest runner: loads __selftest.html in headless Chromium and fails
when any embedded UI test fails, the page errors, or suspiciously few tests
ran (e.g. the module graph failed to load — see the blank-UI hotfix).

Standalone by design (scripts/ci/ convention): needs only python3, playwright
(`pip install playwright && playwright install --with-deps chromium`) and a
running llama-swap server to point at.

Usage:
    ui-selftest.py --url http://127.0.0.1:8080 [--min-tests 150] [--timeout 60]

Exit codes: 0 all green, 1 failures/errors, 2 usage or setup problems.
"""

import argparse
import sys
import time

from playwright.sync_api import sync_playwright


def check_app_mount(browser, base_url):
    """Load the real SPA entry (main.js graph) and assert it mounted: #app has
    children, no console errors, no failed (4xx/5xx) subresource requests.

    The __selftest.html page imports its own module set and never touches
    main.js, so a broken import in the app graph passes the selftests while
    the whole UI renders blank. This phase is the blank-page detector.
    """
    page = browser.new_page()
    console_errors = []
    failed_requests = []
    page.on("console", lambda m: console_errors.append(f"console.{m.type}: {m.text}") if m.type == "error" else None)
    page.on("pageerror", lambda e: page_errors_local.append(f"pageerror: {e}"))
    page.on("response", lambda r: failed_requests.append(f"{r.status} {r.url}") if r.status >= 400 else None)

    try:
        page.goto(base_url.rstrip("/") + "/ui/", wait_until="networkidle")
    except Exception as err:
        print(f"ui-selftest: FAIL — could not load {base_url}/ui/: {err}", file=sys.stderr)
        page.close()
        return False

    mounted = page.eval_on_selector("#app", "el => el.children.length") or 0
    ok = mounted > 0
    if not ok:
        print("ui-selftest: FAIL — #app is empty; the module graph failed to load (blank page)", file=sys.stderr)
    for e in console_errors:
        print(f"ui-selftest: FAIL — {e}", file=sys.stderr)
        ok = False
    for r in failed_requests:
        print(f"ui-selftest: FAIL — failed request: {r}", file=sys.stderr)
        ok = False
    if ok:
        print(f"ui-selftest: app mounted ({mounted} top-level nodes, no console errors)")
    page.close()
    return ok


# module-level holder so check_app_mount's closures can record page errors
page_errors_local = []


def parse_args():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--url", required=True, help="llama-swap base URL, e.g. http://127.0.0.1:8080")
    ap.add_argument("--min-tests", type=int, default=150,
                    help="fail when fewer than this many selftests ran (guards against a "
                         "silently empty run when the module graph fails to load)")
    ap.add_argument("--timeout", type=int, default=60, help="seconds to wait for the run to settle")
    return ap.parse_args()


def main():
    args = parse_args()
    target = args.url.rstrip("/") + "/ui/__selftest.html"

    with sync_playwright() as p:
        browser = p.chromium.launch(headless=True)

        global page_errors_local
        page_errors_local = []
        if not check_app_mount(browser, args.url):
            browser.close()
            return 1

        page = browser.new_page()
        page_errors = []
        page.on("pageerror", lambda e: page_errors.append(str(e)))

        try:
            page.goto(target, wait_until="networkidle")
        except Exception as err:
            print(f"ui-selftest: could not load {target}: {err}", file=sys.stderr)
            browser.close()
            return 2

        # The harness renders one .summary element ("N/M passed") when the
        # synchronous tests finish; async tests (await atest(...)) settle
        # after. Wait until the summary line is stable for a couple of
        # polls, or until the timeout.
        deadline = time.time() + args.timeout
        last_summary, stable_since = None, None
        while time.time() < deadline:
            summaries = page.eval_on_selector_all(".summary", "els => els.map(e => e.textContent.trim())")
            current = summaries[0] if summaries else None
            if current and current == last_summary:
                if time.time() - stable_since >= 1.5:
                    break
            else:
                stable_since = time.time()
            last_summary = current
            time.sleep(0.3)

        summaries = page.eval_on_selector_all(".summary", "els => els.map(e => e.textContent.trim())")
        failures = page.eval_on_selector_all("li.fail", "els => els.map(e => e.textContent.trim())")
        passed = page.eval_on_selector_all("li.pass", "els => els.length")
        browser.close()

    print(f"ui-selftest: summary: {summaries}")
    print(f"ui-selftest: {passed} passed, {len(failures)} failed")

    ok = True
    if len(summaries) != 1:
        print("ui-selftest: FAIL — no single selftest summary rendered; the page did not run", file=sys.stderr)
        ok = False
    elif "all green" not in summaries[0] and " 0 FAILED" not in summaries[0]:
        print(f"ui-selftest: FAIL — {summaries[0]}", file=sys.stderr)
        ok = False
    for f in failures:
        print(f"ui-selftest: FAIL — {f}", file=sys.stderr)
        ok = False
    if passed < args.min_tests:
        print(f"ui-selftest: FAIL — only {passed} tests ran, want >= {args.min_tests} "
              f"(module graph likely failed to load)", file=sys.stderr)
        ok = False
    for e in page_errors + page_errors_local:
        print(f"ui-selftest: pageerror — {e}", file=sys.stderr)
        ok = False

    if ok:
        print("ui-selftest: all green")
        return 0
    return 1


if __name__ == "__main__":
    sys.exit(main())
