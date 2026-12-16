import { test, expect } from '@playwright/test';
import {
  createSessionApi,
  endWorkspaceSession,
  login,
  openWorkspace,
  requireHarnessEnv,
  startWorkspaceSession,
  waitCanvasReady,
} from './helpers.js';

test.beforeEach(() => requireHarnessEnv());

async function currentSession(page) {
  const res = await page.request.get('/api/remote-browser/sessions/current?siteId=oa');
  if (res.status() === 204) return null;
  expect(res.ok(), `current session status ${res.status()}`).toBeTruthy();
  return res.json();
}

test('A08: 首次进入不创建、同 requestId 幂等、F5/重挂载恢复、结束后刷新不复活', async ({ page }) => {
  test.setTimeout(50000);
  await login(page);
  const browserCreatePosts = [];
  page.on('request', (req) => {
    if (req.method() === 'POST' && new URL(req.url()).pathname === '/api/remote-browser/sessions') {
      browserCreatePosts.push(req.url());
    }
  });

  await openWorkspace(page, 'oa');
  await expect(page.getByRole('button', { name: '启动会话' })).toBeVisible();
  expect(await currentSession(page)).toBeNull();
  await page.waitForTimeout(500);
  expect(browserCreatePosts).toEqual([]);

  // 网络重试/双击同 requestId 只创建一次；两个响应引用同一 sessionId。
  const requestId = `a08-idem-${Date.now()}`;
  const [first, second] = await Promise.all([
    createSessionApi(page, 'oa', requestId),
    createSessionApi(page, 'oa', requestId),
  ]);
  expect(first.status()).toBe(201);
  expect(second.status()).toBe(201);
  const [firstBody, secondBody] = await Promise.all([first.json(), second.json()]);
  expect(firstBody.sessionId).toBeTruthy();
  expect(secondBody.sessionId).toBe(firstBody.sessionId);

  // F5 只读 current 并接管已有会话，不重新 POST 创建。
  await page.reload();
  await waitCanvasReady(page);
  expect(browserCreatePosts).toEqual([]);

  // Hash 重挂载同样恢复既有会话。
  await page.goto('/#/');
  await expect(page.getByRole('navigation')).toBeVisible();
  await page.goto('/#/remote-browser/oa');
  await waitCanvasReady(page);
  expect(browserCreatePosts).toEqual([]);

  // 用户显式结束后刷新仍是 204/启动按钮，绝不借恢复逻辑复活进程。
  await endWorkspaceSession(page);
  await page.reload();
  await expect(page.getByRole('button', { name: '启动会话' })).toBeVisible();
  expect(await currentSession(page)).toBeNull();
  await page.waitForTimeout(400);
  expect(browserCreatePosts).toEqual([]);

  // 已关闭 requestId 不能被重放成第二个会话。
  const replay = await createSessionApi(page, 'oa', requestId);
  expect(replay.status()).toBe(409);
});

test('A08: 并发控制端不抢占，短线可恢复，超过重连窗口后回收', async ({ page }) => {
  test.setTimeout(45000);
  await login(page);
  await startWorkspaceSession(page, 'oa');

  // 同 LeaseID 的第二标签看到明确占用态；原控制端保持连接，不被抢占。
  const secondTab = await page.context().newPage();
  await openWorkspace(secondTab, 'oa');
  await expect(secondTab.getByText('会话已在其他窗口使用')).toBeVisible();
  await expect(page.locator('canvas.rb-canvas')).toBeVisible();
  await expect(page.getByText('远程会话 · 已连接')).toBeVisible();
  await secondTab.close();

  // 控制端短线断开：服务端先进入可恢复 detached；同一登录重开后直接接管。
  await page.close();
  const reconnectPage = await page.context().newPage();
  await expect.poll(async () => {
    const cur = await currentSession(reconnectPage);
    return cur && cur.recoverable === true && cur.hasController === false;
  }, { timeout: 8000 }).toBe(true);
  await openWorkspace(reconnectPage, 'oa');
  await waitCanvasReady(reconnectPage);
  await expect(reconnectPage.getByText('远程会话 · 已连接')).toBeVisible();

  // 再次断开后等待 reconnect_seconds + 周期巡检，当前会话被回收而不是无限保留。
  await reconnectPage.close();
  const probePage = await page.context().newPage();
  await expect.poll(async () => {
    const res = await probePage.request.get('/api/remote-browser/sessions/current?siteId=oa');
    return res.status();
  }, { timeout: 16000, intervals: [500, 1000, 1000, 2000] }).toBe(204);
  await openWorkspace(probePage, 'oa');
  await expect(probePage.getByRole('button', { name: '启动会话' })).toBeVisible();
  await probePage.close();
});


test('A08: 离开工作台后迟到的创建响应不能接管控制端', async ({ page }) => {
  await login(page);
  await openWorkspace(page);
  let release;
  const gate = new Promise((resolve) => { release = resolve; });
  let created;
  const ready = new Promise((resolve) => { created = resolve; });
  await page.route('**/api/remote-browser/sessions', async (route) => {
    const response = await route.fetch();
    created(response.status());
    await gate;
    await route.fulfill({ response });
  });
  const streams = [];
  page.on('websocket', (ws) => {
    if (ws.url().includes('/api/remote-browser/sessions/')) streams.push(ws.url());
  });
  await page.getByRole('button', { name: '启动会话' }).click();
  expect(await ready).toBe(201);
  await page.goto('/#/');
  await expect(page.getByRole('navigation')).toBeVisible();
  const received = page.waitForResponse('**/api/remote-browser/sessions');
  release();
  await (await received).finished();
  await openWorkspace(page);
  await waitCanvasReady(page);
  expect(streams).toHaveLength(1);
  await endWorkspaceSession(page);
});
