import { test, expect } from '@playwright/test';
import {
  MAIN_URL,
  createSessionApi,
  createUserWithGrants,
  createUserWithOAGrant,
  deleteUserIfExists,
  login,
  oaPolicyDigest,
  openWorkspace,
  originHeaders,
  requireHarnessEnv,
  startWorkspaceSession,
  updateUserGrants,
} from './helpers.js';

test.beforeEach(() => requireHarnessEnv());

async function newMainContext(browser) {
  return browser.newContext({
    baseURL: MAIN_URL,
    ignoreHTTPSErrors: true,
    viewport: { width: 1280, height: 760 },
  });
}

test('A05: 多用户/多登录/同名重建/授权事务与旧客户端编辑不产生继承或半成品', async ({ page, browser }) => {
  test.setTimeout(70000);
  const suffix = Date.now().toString(36);
  const password = 'User@12345';
  const password2 = 'User@23456';
  const password3 = 'User@34567';
  const userA = `rb_a05_a_${suffix}`;
  const userB = `rb_a05_b_${suffix}`;
  const userC = `rb_a05_c_${suffix}`;
  const contexts = [];
  const usernames = [userA, userB, userC];

  const makePage = async () => {
    const ctx = await newMainContext(browser);
    contexts.push(ctx);
    return ctx.newPage();
  };

  try {
    await login(page);
    const digest = await createUserWithOAGrant(page, userA, password);
    await createUserWithGrants(page, userB, password, []);
    await createUserWithOAGrant(page, userC, password);

    // 未授权用户：菜单隐藏，直接 API 创建 fail-closed 403。
    const pageB = await makePage();
    await login(pageB, { user: userB, pass: password }, MAIN_URL);
    const sessionB = await pageB.request.get('/api/session');
    expect((await sessionB.json()).features.remoteBrowser).toBe(false);
    await expect(pageB.getByRole('navigation').getByRole('button', { name: '远程浏览器', exact: true })).toHaveCount(0);
    const denied = await createSessionApi(pageB, 'oa', `a05-denied-${suffix}`);
    expect(denied.status()).toBe(403);

    // 第一个登录创建真实会话；同一用户第二个登录有不同的 LeaseID，
    // 既不能认领旧会话，也受 per-user 配额约束，不能另起第二个 Chromium。
    const pageA1 = await makePage();
    await login(pageA1, { user: userA, pass: password }, MAIN_URL);
    await startWorkspaceSession(pageA1, 'oa');
    const pageA2 = await makePage();
    await login(pageA2, { user: userA, pass: password }, MAIN_URL);
    await openWorkspace(pageA2, 'oa');
    const currentA2 = await pageA2.request.get('/api/remote-browser/sessions/current?siteId=oa');
    expect(currentA2.status()).toBe(204);
    const duplicate = await createSessionApi(pageA2, 'oa', `a05-duplicate-${suffix}`);
    expect(duplicate.status()).toBe(429);
    expect((await duplicate.json()).code).toBe('QUOTA_EXCEEDED');

    // 删除活动用户后，同名重建不会继承旧授权；即便管理员重新授权，
    // 新 user_id/lease 也不能认领已删除用户的旧会话。
    await deleteUserIfExists(page, userA);
    await createUserWithGrants(page, userA, password2, []);
    const pageA3 = await makePage();
    await login(pageA3, { user: userA, pass: password2 }, MAIN_URL);
    const sessionA3 = await pageA3.request.get('/api/session');
    expect((await sessionA3.json()).features.remoteBrowser).toBe(false);
    await updateUserGrants(page, userA, [{ siteId: 'oa', policyDigest: digest }]);
    const sessionA3Granted = await pageA3.request.get('/api/session');
    expect((await sessionA3Granted.json()).features.remoteBrowser).toBe(true);
    const currentRecreated = await pageA3.request.get('/api/remote-browser/sessions/current?siteId=oa');
    expect(currentRecreated.status()).toBe(204);

    // 旧客户端/旧表单编辑只提交密码、不提交 remoteBrowserGrants 字段时必须保留授权。
    const preserve = await page.request.put(`/api/users/${encodeURIComponent(userC)}`, {
      headers: originHeaders(page),
      data: { password: password2 },
    });
    expect(preserve.ok(), `preserve update: ${preserve.status()} ${await preserve.text()}`).toBeTruthy();
    let usersRes = await page.request.get('/api/users');
    let userCRow = (await usersRes.json()).users.find((u) => u.username === userC);
    expect((userCRow.remoteBrowserGrants || [])[0]).toMatchObject({ siteId: 'oa', policyDigest: digest });

    // 授权 digest 无效时整个用户更新事务回滚：密码不落库，旧远程浏览器授权也保留。
    const invalidTx = await page.request.put(`/api/users/${encodeURIComponent(userC)}`, {
      headers: originHeaders(page),
      data: {
        password: password3,
        remoteBrowserGrants: [{ siteId: 'oa', policyDigest: 'sha256:0000000000000000000000000000000000000000000000000000000000000000' }],
      },
    });
    expect(invalidTx.status()).toBe(400);
    usersRes = await page.request.get('/api/users');
    userCRow = (await usersRes.json()).users.find((u) => u.username === userC);
    expect((userCRow.remoteBrowserGrants || [])[0]).toMatchObject({ siteId: 'oa', policyDigest: digest });
    const loginCtx = await newMainContext(browser);
    contexts.push(loginCtx);
    const oldPasswordLogin = await loginCtx.request.post('/api/login', { data: { username: userC, password: password2 } });
    expect(oldPasswordLogin.status(), `old password login: ${oldPasswordLogin.status()} ${await oldPasswordLogin.text()}`).toBe(200);
    const rolledBackPasswordLogin = await loginCtx.request.post('/api/login', { data: { username: userC, password: password3 } });
    expect(rolledBackPasswordLogin.status()).toBe(401);

    // 显式空数组仍是“清空授权”的语义，与省略字段的“保留授权”严格区分。
    await updateUserGrants(page, userC, []);
    usersRes = await page.request.get('/api/users');
    userCRow = (await usersRes.json()).users.find((u) => u.username === userC);
    expect(userCRow.remoteBrowserGrants || []).toEqual([]);
  } finally {
    for (const ctx of contexts.splice(0)) await ctx.close().catch(() => {});
    for (const username of usernames) await deleteUserIfExists(page, username);
  }
});


test('A05: 站点清单降级时保留授权，下线站点允许显式移除', async ({ page }) => {
  const user = 'rb_grants_' + Date.now().toString(36);
  await login(page);
  try {
    await createUserWithOAGrant(page, user, 'Test-' + Math.random().toString(36).slice(2));
    let broken = true;
    await page.route('**/api/remote-browser/sites', (route) => route.fulfill({
      json: broken ? { sites: [], error: 'test configuration error' } : { sites: [] },
    }));
    await page.getByRole('navigation').getByRole('button', { name: '用户管理' }).click();
    const edit = page.getByRole('row').filter({ hasText: user }).getByTitle('编辑授权');
    const dialog = page.getByRole('dialog');
    const save = async () => {
      const response = page.waitForResponse((r) => r.url().endsWith('/api/users/' + user) && r.request().method() === 'PUT');
      await dialog.getByRole('button', { name: '保存', exact: true }).click();
      const res = await response;
      expect(res.ok()).toBeTruthy();
      await expect(dialog).toHaveCount(0);
      return res.request().postDataJSON();
    };
    await edit.click();
    await expect(dialog).toContainText('站点列表加载失败');
    expect(await save()).not.toHaveProperty('remoteBrowserGrants');
    broken = false;
    await edit.click();
    await expect(dialog).toContainText('已下线站点');
    await dialog.getByRole('button', { name: '移除下线站点授权' }).click();
    expect((await save()).remoteBrowserGrants).toEqual([]);
  } finally {
    await deleteUserIfExists(page, user);
  }
});
