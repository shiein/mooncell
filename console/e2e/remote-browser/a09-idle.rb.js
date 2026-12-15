import { test, expect } from '@playwright/test';
import {
  IDLE_URL,
  clickRemote,
  createUserWithOAGrant,
  deleteUserIfExists,
  login,
  originHeaders,
  requireHarnessEnv,
  resetTelemetry,
  startWorkspaceSession,
  updateUserGrants,
  waitTelemetry,
} from './helpers.js';

test.beforeEach(() => requireHarnessEnv());

async function newIdleContext(browser) {
  return browser.newContext({
    baseURL: IDLE_URL,
    ignoreHTTPSErrors: true,
    viewport: { width: 1280, height: 760 },
  });
}

function observeRemoteWebSocket(page) {
  const controlTypes = [];
  const closeWatchers = [];
  const state = { closed: false };
  page.on('websocket', (ws) => {
    if (!ws.url().includes('/api/remote-browser/')) return;
    ws.on('framesent', (frame) => {
      if (typeof frame.payload !== 'string') return;
      try {
        const msg = JSON.parse(frame.payload);
        if (msg && msg.type) controlTypes.push(msg.type);
      } catch (_) {}
    });
    ws.on('close', () => {
      state.closed = true;
      for (const resolve of closeWatchers.splice(0)) resolve(true);
    });
  });
  return {
    controlTypes,
    waitClose: async (timeout = 8000) => {
      if (state.closed) return true;
      return Promise.race([
        new Promise((resolve) => closeWatchers.push(resolve)),
        new Promise((resolve) => setTimeout(() => resolve(false), timeout)),
      ]);
    },
  };
}

test('A09: 空闲提醒严格 continue、误触阻断、登录续期不续浏览器、撤权/改密/到期回收', async ({ page, browser }) => {
  test.setTimeout(120000);
  const suffix = Date.now().toString(36);
  const password = 'User@12345';
  const password2 = 'User@23456';
  const userContinue = `rb_a09_c_${suffix}`;
  const userPassword = `rb_a09_p_${suffix}`;
  const userExpire = `rb_a09_e_${suffix}`;
  const contexts = [];
  const usernames = [userContinue, userPassword, userExpire];

  const makePage = async () => {
    const ctx = await newIdleContext(browser);
    contexts.push(ctx);
    return ctx.newPage();
  };

  try {
    await resetTelemetry(page);
    await login(page);
    await createUserWithOAGrant(page, userContinue, password);
    await createUserWithOAGrant(page, userPassword, password);
    await createUserWithOAGrant(page, userExpire, password);

    const pageContinue = await makePage();
    const pagePassword = await makePage();
    const pageExpire = await makePage();
    await login(pageContinue, { user: userContinue, pass: password }, IDLE_URL);
    await login(pagePassword, { user: userPassword, pass: password }, IDLE_URL);
    await login(pageExpire, { user: userExpire, pass: password }, IDLE_URL);

    const wsContinue = observeRemoteWebSocket(pageContinue);
    const wsPassword = observeRemoteWebSocket(pagePassword);
    const wsExpire = observeRemoteWebSocket(pageExpire);
    let touchPosts = 0;
    let appPolls = 0;
    let dataPosts = 0;
    let workspaceMounted = false;
    pageContinue.on('request', (req) => {
      if (!workspaceMounted) return;
      const path = new URL(req.url()).pathname;
      if (req.method() === 'POST' && path === '/api/session/touch') touchPosts += 1;
      if (req.method() === 'GET' && path === '/api/apps') appPolls += 1;
      if (req.method() === 'POST' && path === '/api/data') dataPosts += 1;
    });

    // 三个普通用户并发占用三路会话；撤权、改密与自然到期互不误杀。
    await startWorkspaceSession(pageContinue, 'oa');
    workspaceMounted = true;
    await startWorkspaceSession(pagePassword, 'oa');
    await startWorkspaceSession(pageExpire, 'oa');
    const expireStartedAt = Date.now();

    // idle Console 使用 1 分钟空闲配置（最后 1/3 即最后 20 秒发提醒），因此约 40~45 秒后出现服务端提醒；
    // 整个等待期远超 5 秒，借此实证工作台不触发全局 touchSession、/api/apps 轮询或 /api/data 写入。
    await expect(pageContinue.getByText('远程浏览器会话即将空闲到期')).toBeVisible({ timeout: 52000 });
    expect(touchPosts, 'workspace must not emit global login touch').toBe(0);
    expect(appPolls, 'workspace must not run the application 5s /api/apps poll').toBe(0);
    expect(dataPosts, 'workspace must not emit background /api/data writes').toBe(0);

    // 提醒期间误触画布和向聚焦输入宿主按键都不会进入远端输入协议；frameAck/continue 以外的控制被阻断。
    const inputCountBefore = wsContinue.controlTypes.filter((t) => t === 'pointer' || t === 'key' || t === 'ime').length;
    await clickRemote(pageContinue, 18, 16);
    await pageContinue.locator('.rb-ime-float').focus().catch(() => {});
    await pageContinue.keyboard.press('x');
    await pageContinue.waitForTimeout(300);
    const inputCountAfter = wsContinue.controlTypes.filter((t) => t === 'pointer' || t === 'key' || t === 'ime').length;
    expect(inputCountAfter).toBe(inputCountBefore);

    // 明确 continue 才解除遮蔽；解除后真实输入立即恢复并被服务端 OA 遥测确认。
    await pageContinue.getByRole('button', { name: '继续会话' }).click();
    await expect(pageContinue.getByText('远程浏览器会话即将空闲到期')).toBeHidden({ timeout: 8000 });
    await clickRemote(pageContinue, 18, 16);
    await pageContinue.keyboard.press('x');
    await waitTelemetry(pageContinue, 'name-input', (ev) => ev.value === 'x', 3500);

    // 撤权和改密分别关闭对应会话，不影响第三个自然到期会话。
    await updateUserGrants(page, userContinue, []);
    expect(await wsContinue.waitClose(), 'revoked session websocket must close').toBe(true);
    const passwordUpdate = await page.request.put(`/api/users/${encodeURIComponent(userPassword)}`, {
      headers: originHeaders(page),
      data: { password: password2 },
    });
    expect(passwordUpdate.ok(), `password update: ${passwordUpdate.status()} ${await passwordUpdate.text()}`).toBeTruthy();
    expect(await wsPassword.waitClose(), 'password-reset session websocket must close').toBe(true);

    // 对第三个会话反复做 Mooncell 登录续期。它只允许续登录 Lease，不允许续浏览器空闲；
    // 因而仍在原空闲截止时间后被巡检回收，且过期后没有 continue 复活入口。
    await expect.poll(async () => {
      await pageExpire.request.post('/api/session/touch').catch(() => {});
      const res = await pageExpire.request.get('/api/remote-browser/sessions/current?siteId=oa');
      return res.status();
    }, { timeout: 72000, intervals: [1000, 2000, 2000, 5000] }).toBe(204);
    expect(Date.now() - expireStartedAt).toBeGreaterThanOrEqual(50000);
    expect(await wsExpire.waitClose(3000), 'expired session websocket must close').toBe(true);
    await expect(pageExpire.getByText('远程会话已结束', { exact: true })).toBeVisible({ timeout: 8000 });
    await expect(pageExpire.getByRole('button', { name: '继续会话' })).toHaveCount(0);
  } finally {
    for (const ctx of contexts.splice(0)) await ctx.close().catch(() => {});
    for (const username of usernames) await deleteUserIfExists(page, username);
  }
});
