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
    window.__competing = [0, 1].map((index) => fetch('/v1/chat/completions', {
      method: 'POST', headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ model: 'lento', messages: [{ role: 'user', content: `continuous client ${index}` }], stream: true }),
    }).then((response) => response.text()));
  });
  await page.getByText('2 active', { exact: true }).waitFor({ state: 'visible', timeout: 3000 });
  await page.getByRole('button', { name: 'Open support chat' }).click();
  const composer = page.getByPlaceholder('Ask about llama-swap...');
  await composer.waitFor({ state: 'visible' });

  await page.getByRole('tab', { name: 'Table' }).click();
  await page.keyboard.press('Escape');
  await page.locator('#support-chat').waitFor({ state: 'visible' });
  await composer.focus();
  await page.keyboard.press('Escape');
  await page.locator('#support-chat').waitFor({ state: 'hidden' });
  console.log('PASS Escape minimizes only while focus is inside the support chat');
  await page.getByRole('button', { name: 'Open support chat' }).click();
  await composer.waitFor({ state: 'visible' });

  const sent = page.waitForRequest((request) =>
    request.url().includes('/v1/chat/completions') && request.postData()?.includes('this support request'),
    { timeout: 3000 },
  );
  await composer.fill('this support request must wait');
  await composer.press('Enter');
  await sent;
  await page.getByText('trozo0').waitFor({ state: 'visible', timeout: 12000 });
  console.log('PASS chat request is sent and answered while two other same-model requests are active');
  await page.evaluate(() => Promise.all(window.__competing));
} finally {
  await browser.close();
}
