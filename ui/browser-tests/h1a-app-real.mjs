import { chromium } from '@playwright/test';
import assert from 'node:assert/strict';
import { mkdirSync } from 'node:fs';
import { resolve } from 'node:path';

const base = process.env.H1A_BASE_URL ?? 'http://127.0.0.1:28497';
const out = process.argv[2] ?? resolve(process.cwd(), '../handoff');
mkdirSync(out, { recursive: true });
const browser = await chromium.launch();
const page = await browser.newPage({ viewport: { width: 1280, height: 800 } });
page.on('pageerror', (error) => console.error('PAGE ERROR', error.message));
const failures = [];
const check = (condition, message) => {
  console.log(condition ? 'PASS' : 'FAIL', message);
  if (!condition) failures.push(message);
};

try {
  await page.goto(`${base}/ui/#/models`);
  await page.waitForTimeout(1200);
  const main = page.locator('main').last();
  const closed = page.locator('#support-chat');
  const closedState = await closed.evaluate((e) => ({ hidden: e.hidden, inert: e.inert, display: getComputedStyle(e).display }));
  check(closedState.hidden && closedState.inert && closedState.display === 'none', `chat starts hidden and inert in production CSS (${JSON.stringify(closedState)})`);
  const baseHeight = await main.evaluate((e) => e.getBoundingClientRect().height);
  const routes = ['/', '/models', '/settings', '/manager', '/logs', '/hardware', '/performance', '/tailcat', '/playground'];
  for (const route of routes) {
    await page.goto(`${base}/ui/#${route}`);
    await page.waitForTimeout(300);
    const layout = await main.evaluate((e) => {
      const r = e.getBoundingClientRect();
      const child = [...e.children].find((c) => c.id !== 'support-chat' && getComputedStyle(c).display !== 'none' && c.getBoundingClientRect().height > 0);
      return { height: r.height, top: r.top, scrollHeight: e.scrollHeight, contentTop: child?.getBoundingClientRect().top ?? -1 };
    });
    check(Math.abs(layout.height - baseHeight) < 2, `${route} main height remains ${baseHeight}px (got ${layout.height}px)`);
    check(layout.contentTop >= layout.top && layout.contentTop < layout.top + 48, `${route} content begins at the top of main (got ${layout.contentTop - layout.top}px)`);
  }
  await page.screenshot({ path: resolve(out, 'h1aR-models.png'), fullPage: true });

  await page.evaluate(() => localStorage.setItem('playground-docs-model', JSON.stringify('lento')));
  await page.reload();
  await page.waitForTimeout(500);
  await page.goto(`${base}/ui/#/models`);
  await page.waitForTimeout(500);
  await page.getByRole('button', { name: 'Open support chat' }).click();
  await page.waitForTimeout(300);
  const open = page.locator('#support-chat');
  const before = await main.evaluate((e) => e.getBoundingClientRect().height);
  check(await open.isVisible(), 'support chat opens in actual application');
  check(Math.abs((await main.evaluate((e) => e.getBoundingClientRect().height)) - before) < 2, 'opening chat does not expand main');
  await page.screenshot({ path: resolve(out, 'h1aR-open.png'), fullPage: true });
  const composer = page.getByPlaceholder('Ask about llama-swap...');
  check(await composer.isEnabled(), 'real app accepts a support prompt with the slow test model');
  await composer.fill('verify streaming survives route changes');
  await composer.press('Enter');
  await page.waitForFunction(() => document.querySelector('#support-chat')?.innerText.includes('trozo0'), null, { timeout: 10000 });
  const contentBeforeRoute = (await open.innerText()).match(/trozo\d+/g)?.length ?? 0;
  await page.locator('a[href*="logs"]').first().click();
  await page.waitForTimeout(500);
  const contentAfterRoute = (await open.innerText()).match(/trozo\d+/g)?.length ?? 0;
  check(contentAfterRoute > contentBeforeRoute, `response continues streaming after route change (${contentBeforeRoute} -> ${contentAfterRoute})`);
  await page.keyboard.press('Escape');
  await page.waitForFunction(() => document.querySelector('#support-chat')?.hidden === true);
  await page.waitForFunction(() => [...document.querySelectorAll('button')].some((e) => /new reply/i.test(e.getAttribute('aria-label') ?? '')), null, { timeout: 12000 });
  check(true, 'minimized chat shows unread badge when the real response completes');
  await page.reload();
  await page.waitForTimeout(500);
  await page.getByRole('button', { name: /Open support chat/ }).click();
  await page.waitForFunction(() => document.querySelector('#support-chat')?.innerText.includes('trozo39'), null, { timeout: 5000 });
  check(true, 'completed real conversation is restored after reload');
  await page.getByRole('button', { name: 'Close support chat' }).click();

  await page.goto(`${base}/ui/#/`);
  await page.waitForTimeout(300);
  await page.getByRole('tab', { name: 'Table' }).click();
  await page.waitForTimeout(100);
  await page.getByRole('button', { name: 'Open support chat' }).click();
  await page.waitForTimeout(100);
  const chatRect = await page.locator('#support-chat').boundingBox();
  await page.mouse.move(chatRect.x + 150, chatRect.y + 20);
  await page.mouse.down();
  await page.mouse.move(Math.max(100, chatRect.x - 600), chatRect.y + 20, { steps: 8 });
  await page.mouse.up();
  await page.locator('button[title="Export as markdown"]').click();
  const modal = page.locator('[role="dialog"][aria-modal="true"]');
  await modal.waitFor({ state: 'visible' });
  const modalLayer = await modal.evaluate((e) => ({ z: Number(getComputedStyle(e).zIndex), top: e.getBoundingClientRect().top }));
  const chatLayer = await open.evaluate((e) => Number(getComputedStyle(e).zIndex));
  check(modalLayer.z > chatLayer, `real export dialog is above chat (${modalLayer.z} > ${chatLayer})`);
  await page.screenshot({ path: resolve(out, 'h1aR-dialog.png'), fullPage: true });
  await page.keyboard.press('Escape');
  await modal.waitFor({ state: 'hidden' });
  check(await open.isVisible(), 'Escape closes the real dialog without minimizing chat');
  await page.keyboard.press('Escape');
  await page.waitForTimeout(150);
  check(await open.evaluate((e) => e.hidden && e.inert && getComputedStyle(e).display === 'none'), 'Escape minimizes support chat after dialog is closed');

  await page.goto(`${base}/ui/#/models`);
  await page.waitForTimeout(200);
  await page.getByRole('button', { name: 'Open support chat' }).click();
  await page.waitForTimeout(150);
  await page.goto(`${base}/ui/#/help`);
  await page.waitForTimeout(300);
  await page.getByRole('button', { name: 'Close support chat' }).click();
  await page.waitForTimeout(250);
  check(page.url().endsWith('#/models'), 'closing expanded /help returns to prior /models page');
  check(await page.locator('#support-chat').evaluate((e) => e.hidden), 'chat closes after leaving /help');

  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(`${base}/ui/#/playground`);
  await page.waitForTimeout(400);
  check(await page.locator('.support-launcher').evaluate((e) => getComputedStyle(e).display === 'none'), 'mobile launcher is hidden to avoid covering Playground actions');
  const overlap = await page.evaluate(() => {
    const launcher = document.querySelector('.support-launcher')?.getBoundingClientRect();
    if (!launcher) return false;
    return [...document.querySelectorAll('main button, main textarea')].some((e) => {
      if (!e.offsetParent || e.closest('#support-chat')) return false;
      const r = e.getBoundingClientRect();
      return r.left < launcher.right && r.right > launcher.left && r.top < launcher.bottom && r.bottom > launcher.top;
    });
  });
  check(!overlap, 'mobile launcher does not overlap Playground controls');
  await page.screenshot({ path: resolve(out, 'h1aR-mobile.png'), fullPage: true });
} finally {
  await browser.close();
}
if (failures.length) process.exitCode = 1;
