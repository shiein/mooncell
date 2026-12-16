import { test, expect } from '@playwright/test';
import { ADMIN, DISABLED_URL, login, originHeaders, requireHarnessEnv } from './helpers.js';

test.beforeEach(() => requireHarnessEnv());

test('A01: 旧配置/功能关闭时菜单隐藏，远程浏览器 API 保持纯文本 404 且不影响原模块', async ({ page }) => {
  const pageErrors = [];
  page.on('pageerror', (err) => pageErrors.push(err.message));
  await login(page, ADMIN, DISABLED_URL);

  await expect(page.getByRole('navigation').getByRole('button', { name: '远程浏览器', exact: true })).toHaveCount(0);
  const session = await page.request.get(`${DISABLED_URL}/api/session`);
  expect(session.ok()).toBeTruthy();
  expect((await session.json()).features.remoteBrowser).toBe(false);

  const sites = await page.request.get(`${DISABLED_URL}/api/remote-browser/sites`);
  expect(sites.status()).toBe(404);
  expect(sites.headers()['content-type'] || '').not.toContain('application/json');
  const create = await page.request.post(`${DISABLED_URL}/api/remote-browser/sessions`, {
    data: { siteId: 'oa', requestId: 'disabled-must-not-create', viewport: { width: 800, height: 600 } },
  });
  expect(create.status()).toBe(404);
  expect(create.headers()['content-type'] || '').not.toContain('application/json');

  await page.goto(`${DISABLED_URL}/#/remote-browser/oa`);
  await expect(page.locator('.rb-shell')).toHaveCount(0);
  await expect(page.getByText('远程浏览器未启用或无站点权限')).toBeVisible();

  // 自更新入口仍按原模块规则处理：空/非 multipart 包进入既有 400 校验，而不是被远程浏览器影响。
  const update = await page.request.post(`${DISABLED_URL}/api/console/self-update`);
  expect(update.status()).toBe(400);
  expect(pageErrors).toEqual([]);
});

test('A02/A06: 单站点离线按站点诊断，创建失败不伪装 ready 且不占用可恢复会话', async ({ page }) => {
  await login(page);

  const statusRes = await page.request.get('/api/remote-browser/status');
  expect(statusRes.ok()).toBeTruthy();
  const statuses = (await statusRes.json()).sites || [];
  const oa = statuses.find((s) => s.siteId === 'oa');
  const oacap = statuses.find((s) => s.siteId === 'oacap');
  const broken = statuses.find((s) => s.siteId === 'broken');
  expect(oa, JSON.stringify(statuses)).toMatchObject({ connected: true });
  expect(oacap, JSON.stringify(statuses)).toMatchObject({ connected: true });
  expect(broken, JSON.stringify(statuses)).toBeTruthy();
  expect(broken.connected).toBe(false);
  expect(broken.errorCode || '').toBeTruthy();

  await page.getByRole('navigation').getByRole('button', { name: '远程浏览器', exact: true }).click();
  const rowNamed = (name) => page.getByRole('row').filter({ has: page.getByRole('cell', { name, exact: true }) });
  await expect(rowNamed('隔离 OA')).toContainText('可用');
  await expect(rowNamed('隔离 OA（办公增强）')).toContainText('可用');
  await expect(rowNamed('离线诊断站点')).toContainText('离线');

  const createBroken = await page.request.post('/api/remote-browser/sessions', {
    headers: originHeaders(page),
    data: {
      siteId: 'broken',
      requestId: `broken-${Date.now()}`,
      viewport: { width: 800, height: 600, deviceScaleFactor: 1 },
    },
  });
  expect(createBroken.status()).toBe(503);
  const failure = await createBroken.json();
  expect(['RUNTIME_UNAVAILABLE', 'SITE_UNAVAILABLE']).toContain(failure.code);
  expect(JSON.stringify(failure)).not.toContain(process.env.RB_E2E_ROOT || '__missing_root__');

  const current = await page.request.get('/api/remote-browser/sessions/current?siteId=broken');
  expect(current.status()).toBe(204);
  const after = await page.request.get('/api/remote-browser/status');
  const offline = (await after.json()).sites.find((s) => s.siteId === 'broken');
  expect(offline.sessions).toBe(0);
});
