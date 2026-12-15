import { expect } from '@playwright/test';

export const ADMIN = { user: 'admin', pass: '1qaz@WSX' };
export const MAIN_URL = process.env.RB_E2E_MAIN_URL;
export const IDLE_URL = process.env.RB_E2E_IDLE_URL;
export const OA_URL = process.env.RB_E2E_OA_URL;
export const DISABLED_URL = process.env.RB_E2E_DISABLED_URL;

export function requireHarnessEnv() {
  for (const key of ['RB_E2E_MAIN_URL', 'RB_E2E_IDLE_URL', 'RB_E2E_DISABLED_URL', 'RB_E2E_OA_URL', 'RB_E2E_CROSS_URL']) {
    expect(process.env[key], `${key} must be provided by e2e/run-remote-browser-https.sh`).toBeTruthy();
  }
}

export async function login(page, cred = ADMIN, base = '') {
  await page.goto(`${base}/`);
  const username = page.locator('input[autocomplete="username"]');
  await expect(username).toBeVisible();
  await username.fill(cred.user);
  await page.locator('input[type="password"]').fill(cred.pass);
  await page.getByRole('button', { name: '登录' }).click();
  await expect(username).toHaveCount(0, { timeout: 10000 });
}


export function originHeaders(page) {
  return { Origin: new URL(page.url()).origin };
}

export async function logoutApi(page) {
  await page.request.post('/api/logout').catch(() => {});
}

export async function telemetry(page) {
  const res = await page.request.get(`${OA_URL}/__telemetry`);
  expect(res.ok()).toBeTruthy();
  return res.json();
}

export async function resetTelemetry(page) {
  const res = await page.request.post(`${OA_URL}/__reset`);
  expect(res.ok()).toBeTruthy();
}

export async function waitTelemetry(page, kind, pred = null, timeout = 8000) {
  const deadline = Date.now() + timeout;
  let last = { events: [], crossHits: 0 };
  while (Date.now() < deadline) {
    last = await telemetry(page);
    const found = (last.events || []).find((ev) => ev.kind === kind && (!pred || pred(ev)));
    if (found) return found;
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  throw new Error(`timed out waiting for OA telemetry ${kind}; events=${JSON.stringify(last.events)}`);
}

export async function openWorkspace(page, siteId = 'oa') {
  await page.goto(`/#/remote-browser/${encodeURIComponent(siteId)}`);
  await expect(page.locator('.rb-shell')).toBeVisible();
}

export async function waitCanvasReady(page, timeout = 20000) {
  const canvas = page.locator('canvas.rb-canvas');
  await expect(canvas).toBeVisible({ timeout });
  await page.waitForFunction(() => {
    const c = document.querySelector('canvas.rb-canvas');
    return c && c.width >= 300 && c.height >= 200;
  }, null, { timeout });
  return canvas;
}

export async function startWorkspaceSession(page, siteId = 'oa') {
  await openWorkspace(page, siteId);
  await expect(page.getByRole('button', { name: '启动会话' })).toBeVisible();
  await page.getByRole('button', { name: '启动会话' }).click();
  return waitCanvasReady(page);
}

async function remotePoint(page, xPercent, yPercent) {
  const canvas = page.locator('canvas.rb-canvas');
  await expect(canvas).toBeVisible();
  const box = await canvas.boundingBox();
  if (!box) throw new Error('remote canvas has no bounding box');
  return {
    x: box.x + box.width * xPercent / 100,
    y: box.y + box.height * yPercent / 100,
  };
}

export async function clickRemote(page, xPercent, yPercent, options = {}) {
  const pt = await remotePoint(page, xPercent, yPercent);
  await page.mouse.click(pt.x, pt.y, options);
}

export async function wheelRemote(page, xPercent, yPercent, deltaY) {
  const pt = await remotePoint(page, xPercent, yPercent);
  await page.mouse.move(pt.x, pt.y);
  await page.mouse.wheel(0, deltaY);
}

export async function sendImeText(page, text) {
  const toggle = page.getByRole('button', { name: '输入条' });
  const input = page.locator('.rb-ime-bar input');
  if (!(await input.isVisible().catch(() => false))) {
    await toggle.click();
  }
  await input.fill(text);
  await page.locator('.rb-ime-bar').getByRole('button', { name: '发送' }).click();
}

export async function canvasSignature(page) {
  return page.evaluate(() => {
    const c = document.querySelector('canvas.rb-canvas');
    if (!c || !c.width || !c.height) return '';
    return c.toDataURL('image/png').length + ':' + c.width + 'x' + c.height;
  });
}

export async function endWorkspaceSession(page) {
  const footerButton = page.locator('.rb-statusbar-right').getByRole('button', { name: '结束会话' });
  if (await footerButton.isVisible().catch(() => false)) {
    await footerButton.click();
  } else {
    await page.getByRole('button', { name: '结束会话' }).first().click();
  }
  const dialog = page.getByRole('dialog').filter({ hasText: '结束后将立即关闭' });
  await expect(dialog).toBeVisible();
  await dialog.getByRole('button', { name: '结束会话' }).click();
  await expect(page.getByText('远程会话已结束', { exact: true })).toBeVisible({ timeout: 10000 });
}

export async function closeCurrentSessionApi(page, siteId = 'oa') {
  const current = await page.request.get(`/api/remote-browser/sessions/current?siteId=${encodeURIComponent(siteId)}`);
  if (current.status() !== 200) return;
  const body = await current.json();
  if (body && body.sessionId) {
    await page.request.delete(`/api/remote-browser/sessions/${encodeURIComponent(body.sessionId)}`, { headers: originHeaders(page) });
  }
}

export async function oaPolicyDigest(page) {
  const sitesRes = await page.request.get('/api/remote-browser/sites');
  expect(sitesRes.ok()).toBeTruthy();
  const sites = (await sitesRes.json()).sites || [];
  const oa = sites.find((s) => s.id === 'oa');
  expect(oa, 'admin site list must include oa digest').toBeTruthy();
  return oa.policyDigest;
}

export async function createUserWithGrants(page, username, password, remoteBrowserGrants = []) {
  const res = await page.request.post('/api/users', {
    headers: originHeaders(page),
    data: {
      username,
      password,
      appIds: [],
      dataResourceGrants: [],
      serverResourceGrants: [],
      etlGrants: [],
      remoteBrowserGrants,
    },
  });
  expect(res.ok(), `create user ${username}: ${res.status()} ${await res.text()}`).toBeTruthy();
}

export async function createUserWithOAGrant(page, username, password) {
  const digest = await oaPolicyDigest(page);
  await createUserWithGrants(page, username, password, [{ siteId: 'oa', policyDigest: digest }]);
  return digest;
}

export async function createSessionApi(page, siteId, requestId, viewport = { width: 960, height: 640, deviceScaleFactor: 1 }) {
  return page.request.post('/api/remote-browser/sessions', {
    headers: originHeaders(page),
    data: { siteId, requestId, viewport },
  });
}

export async function deleteUserIfExists(page, username) {
  await page.request.delete(`/api/users/${encodeURIComponent(username)}`, { headers: originHeaders(page) }).catch(() => {});
}

export async function updateUserGrants(page, username, remoteBrowserGrants) {
  const res = await page.request.put(`/api/users/${encodeURIComponent(username)}`, {
    headers: originHeaders(page),
    data: { remoteBrowserGrants },
  });
  expect(res.ok(), `update grants for ${username}: ${res.status()} ${await res.text()}`).toBeTruthy();
}

export async function waitForRemoteEnded(page, timeout = 12000) {
  await expect(page.getByText('远程会话已结束', { exact: true })).toBeVisible({ timeout });
}
