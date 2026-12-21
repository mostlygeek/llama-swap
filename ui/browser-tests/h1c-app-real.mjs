import { chromium } from '@playwright/test';
import assert from 'node:assert/strict';

const base = process.env.H1A_BASE_URL ?? 'http://127.0.0.1:28497';
const protocol = '2026-07-28';
const rpc = async (method, params, extra = {}) => {
  const response = await fetch(`${base}/api/mcp`, {
    method: 'POST',
    headers: {
      'content-type': 'application/json',
      'Mcp-Protocol-Version': protocol,
      'Mcp-Method': method,
      ...(params?.name ? { 'Mcp-Name': params.name } : {}),
      ...extra,
    },
    body: JSON.stringify({ jsonrpc: '2.0', id: 1, method, ...(params ? { params } : {}) }),
  });
  assert.equal(response.status, 200);
  return response.json();
};

const listing = await rpc('tools/list');
const names = listing.result.tools.map((tool) => tool.name);
for (const name of ['support__gpu_status', 'support__registered_models', 'support__model_manager_tasks', 'support__storage_status', 'support__recent_errors']) {
  assert(names.includes(name), `missing ${name}`);
}
const noSession = await rpc('tools/call', { name: 'support__model_manager_tasks', arguments: {} });
assert.equal(noSession.result.isError, true);
assert.match(noSession.result.content[0].text, /sign in/i);
assert.doesNotMatch(JSON.stringify(noSession), /X-Manager-Key|secret|\/home\//i);
console.log('PASS real /api/mcp advertises read-only tools and hides Model Manager data without a session');

const browser = await chromium.launch();
const page = await browser.newPage({ viewport: { width: 1280, height: 800 } });
try {
  await page.goto(`${base}/ui/#/models/lento`);
  await page.getByRole('button', { name: 'Open support chat' }).click();
  const contextToggle = page.getByLabel('Use page context');
  await contextToggle.waitFor({ state: 'visible' });
  await assert.doesNotReject(page.getByText(/Page: .*models.*lento/i).waitFor({ state: 'visible' }));
  await contextToggle.uncheck();
  await page.getByText(/Page:/i).waitFor({ state: 'hidden' });
  await contextToggle.check();
  await page.getByText(/Page: .*models.*lento/i).waitFor({ state: 'visible' });
  console.log('PASS page route/model context is visible and can be disabled');
} finally {
  await browser.close();
}
