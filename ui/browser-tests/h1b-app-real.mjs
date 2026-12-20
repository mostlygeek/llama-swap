import { chromium } from '@playwright/test';
import assert from 'node:assert/strict';

const base = process.env.H1A_BASE_URL ?? 'http://127.0.0.1:28497';
const browser = await chromium.launch();
const page = await browser.newPage({ viewport: { width: 1280, height: 800 } });
try {
  const warm = await fetch(`${base}/v1/chat/completions`, {
    method: 'POST', headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ model: 'lento', messages: [{ role: 'user', content: 'warmup' }], stream: true }),
  });
  assert.equal(warm.status, 200, 'warmup request loads the configured test model');
  await warm.text();

  await page.goto(`${base}/ui/#/models`);
  await page.waitForFunction(() => {
    const model = document.querySelector('#support-chat [aria-label="Model"]');
    return model instanceof HTMLInputElement && model.value === 'lento';
  }, null, { timeout: 10000 });
  console.log('PASS default picks the already loaded tool-capable model');
  await page.goto(`${base}/ui/#/`);
  await page.getByRole('tab', { name: 'Table' }).click();

  await page.evaluate(() => {
    window.__competing = fetch('/v1/chat/completions', {
      method: 'POST', headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ model: 'lento', messages: [{ role: 'user', content: 'hold the only model slot' }], stream: true }),
    }).then((response) => response.text());
  });
  await page.getByText('1 active', { exact: true }).waitFor({ state: 'visible', timeout: 3000 });
  await page.getByRole('button', { name: 'Open support chat' }).click();
  const composer = page.getByPlaceholder('Ask about llama-swap...');
  await composer.waitFor({ state: 'visible' });
  await composer.fill('this support request must wait');
  await composer.press('Enter');
  const queued = page.locator('#support-chat [role="status"]').filter({ hasText: 'En cola' });
  await queued.waitFor({ state: 'visible', timeout: 5000 });
  console.log('PASS same-model request waiting behind the occupied model slot shows En cola');
  await page.getByText('trozo0').waitFor({ state: 'visible', timeout: 12000 });
  await queued.waitFor({ state: 'hidden', timeout: 8000 });
  console.log('PASS queue status clears when response streaming begins');
} finally {
  await browser.close();
}
