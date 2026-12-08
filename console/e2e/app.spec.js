import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';

// 关键前端流程的端到端验证(真实 Console + SQLite,浏览器驱动真实前端)。
const ADMIN = { user: 'admin', pass: '1qaz@WSX' };
const usernameInput = (page) => page.locator('input[autocomplete="username"]');

async function login(page) {
  await page.goto('/');
  await expect(usernameInput(page)).toBeVisible();
  await usernameInput(page).fill(ADMIN.user);
  await page.locator('input[type="password"]').fill(ADMIN.pass);
  await page.getByRole('button', { name: '登录' }).click();
  // 成功的稳定信号:离开登录页(用户名输入框消失)
  await expect(usernameInput(page)).toHaveCount(0, { timeout: 10000 });
}

test('登录页无任何前端绕过入口(演示向导已移除)', async ({ page }) => {
  await page.goto('/');
  await expect(usernameInput(page)).toBeVisible();
  // 不存在演示初始化向导入口;用户名/密码默认不预填(不泄露默认口令)
  await expect(page.getByText(/首次初始化向导|演示/)).toHaveCount(0);
  await expect(usernameInput(page)).toHaveValue('');
  await expect(page.locator('input[type="password"]')).toHaveValue('');
});

test('登录失败显示错误,不进入主壳', async ({ page }) => {
  await page.goto('/');
  await usernameInput(page).fill('admin');
  await page.locator('input[type="password"]').fill('wrong-pass');
  await page.getByRole('button', { name: '登录' }).click();
  await expect(page.getByText(/登录失败|用户名或密码/)).toBeVisible();
  await expect(usernameInput(page)).toBeVisible(); // 仍在登录页
});

test('刷新已登录页面只初始化一次会话', async ({ page }) => {
  await login(page);
  let sessionRequests = 0;
  await page.route('**/api/session', async (route) => {
    sessionRequests++;
    await route.continue();
  });
  const hydrated = page.waitForResponse((response) => new URL(response.url()).pathname === '/api/data');
  await page.reload();
  await hydrated;
  await page.getByRole('navigation').getByRole('button', { name: '应用', exact: true }).click();
  await expect(page.getByRole('button', { name: /新建应用/ })).toBeVisible();
  expect(sessionRequests).toBe(1);
});

for (const status of [200, 401]) {
  test(`主动登录优先于迟到的会话恢复响应（HTTP ${status}）`, async ({ page }) => {
    await login(page);
    const username = `session-${randomUUID()}`;
    const password = randomUUID();
    const created = await page.request.post('/api/users', { data: { username, password, appIds: [] } });
    expect(created.ok()).toBeTruthy();

    await page.addInitScript((responseStatus) => {
      const fetch = window.fetch.bind(window);
      let release;
      const held = new Promise((resolve) => { release = resolve; });
      window.fetch = async (url, options) => {
        if (url !== '/api/session') return fetch(url, options);
        const response = responseStatus === 200
          ? await fetch(url, options)
          : new Response('{}', { status: responseStatus });
        window.delayedSession = {
          status: response.status,
          user: (await response.clone().json()).user,
          release,
        };
        // 旧响应已到达，模拟其处理被延迟到新登录之后。
        await held;
        return response;
      };
    }, status);

    await page.reload();
    await page.waitForFunction(() => !!window.delayedSession);
    expect(await page.evaluate(() => window.delayedSession.status)).toBe(status);
    if (status === 200) {
      expect(await page.evaluate(() => window.delayedSession.user)).toBe(ADMIN.user);
    }
    await usernameInput(page).fill(username);
    await page.locator('input[type="password"]').fill(password);
    await page.getByRole('button', { name: '登录', exact: true }).click();
    await expect(page.getByText(username, { exact: true })).toBeVisible();

    await page.evaluate(() => {
      window.delayedSession.release();
      return new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    });
    await expect(page.getByText(username, { exact: true })).toBeVisible();
    await expect(page.getByRole('navigation').getByRole('button', { name: 'Agent 管理', exact: true })).toHaveCount(0);
    await expect(usernameInput(page)).toHaveCount(0);
    expect((await (await page.request.get('/api/session')).json()).user).toBe(username);
  });
}

test('Agent 首轮指标待采样时仍显示在线，并在采样成功后显示实测值', async ({ page }) => {
  let sampling = true;
  await page.route('**/api/agent/system', (route) => {
    if (sampling) {
      return route.fulfill({ status: 503, json: { code: 'SYSTEM_SAMPLE_PENDING' } });
    }
    return route.fulfill({ json: {
      cpuPercent: 13, memPercent: 21, memUsedMB: 1024, memTotalMB: 4096,
      diskPercent: 37, diskUsedGB: 37, diskTotalGB: 100,
    } });
  });
  await login(page);
  await page.getByRole('navigation').getByRole('button', { name: '总览', exact: true }).click();
  await expect(page.getByText('Agent 在线', { exact: true })).toBeVisible();
  await expect(page.getByText('在线 · 等待采样', { exact: true })).toBeVisible();
  sampling = false;
  await expect(page.getByText(/37\/100 GB/)).toBeVisible();
  await expect(page.getByText('在线 · 等待采样', { exact: true })).toHaveCount(0);
});

test('登录 → 导航到应用列表 → 打开新建应用向导', async ({ page }) => {
  await login(page);
  await page.getByRole('button', { name: '应用', exact: true }).click();
  const create = page.getByRole('button', { name: /新建应用/ });
  await expect(create).toBeVisible();
  await create.click();
  // 向导第一步:选择部署类型(唯一标题)
  await expect(page.getByText('第 1 步 · 选择部署类型')).toBeVisible();
});

test('Java 工作目录留空时使用 JAR 目录，启动失败显示 Agent 原因', async ({ page }) => {
  await login(page);
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByRole('button', { name: /新建应用/ }).click();
  await page.getByRole('button', { name: /Java JAR/ }).click();
  await page.getByRole('button', { name: '下一步', exact: true }).click();
  const form = page.getByRole('dialog');
  const path = '/home/java/e2e-gateway/gateway.jar';
  await form.getByPlaceholder('如:数据查询平台后端').fill('视频网关');
  await form.getByRole('combobox').filter({ has: page.locator('option[value="nohup"]') }).selectOption('nohup');
  await form.getByPlaceholder('/srv/apps/my-app/app.jar').fill(path);
  await form.getByPlaceholder('8080', { exact: true }).fill('9080');
  await expect(form.getByPlaceholder('JAR 所在目录')).toHaveValue('');
  await form.getByRole('button', { name: '执行预检' }).click();
  await form.getByRole('button', { name: '创建应用' }).click();

  const start = page.getByRole('button', { name: '启动', exact: true });
  await expect(start).toBeVisible();
  const { apps } = await (await page.request.get('/api/apps')).json();
  expect(apps.find((app) => app.path === path)).toMatchObject({ workdir: '', runner: 'nohup' });
  await start.click();
  await expect(page.getByText('找不到可用的 JAR 制品，请检查制品路径或先部署', { exact: false })).toBeVisible();
  await expect(start).toBeVisible();
});

test('Agent 返回进程已停止时，Console 判定启动失败', async ({ page }) => {
  await login(page);
  const saved = await page.request.put('/api/apps/e2e-legacy-start/config', {
    data: { name: '旧版 Agent 启动测试', type: 'native-binary', runner: 'nohup', path: '/srv/apps/e2e-legacy-start/app' },
  });
  expect(saved.ok()).toBeTruthy();
  const response = await page.request.post('/api/agent/apps/e2e-legacy-start/lifecycle?action=start');
  expect(response.status()).toBe(409);
  expect(await response.json()).toMatchObject({ error: expect.stringContaining('启动后进程未处于运行状态') });
});

test('应用锁阻止写操作，密钥解锁仅对当前登录有效', async ({ page }) => {
  await login(page);
  const id = 'e2e-app-lock';
  const config = { name: '应用锁测试', type: 'native-binary', runner: 'systemd', path: '/srv/apps/e2e-app-lock/app', status: 'stopped' };
  const saved = await page.request.put(`/api/apps/${id}/config`, { data: config });
  expect(saved.ok()).toBeTruthy();
  await page.reload();
  await page.getByRole('navigation').getByRole('button', { name: '应用', exact: true }).click();
  const row = page.getByRole('row').filter({ hasText: config.name });
  await row.getByRole('button', { name: '锁定应用' }).click();
  await expect(page.getByRole('dialog')).toContainText('是否使用 Agent 连接密钥锁定');
  await page.getByRole('button', { name: '确认锁定' }).click();
  await expect(row.getByRole('button', { name: '解锁应用' })).toBeVisible();

  for (const [method, path, data] of [
    ['POST', `/api/agent/apps/${id}/lifecycle?action=start`],
    ['POST', `/api/agent/apps/${id}/lifecycle?action=stop`],
    ['POST', `/api/agent/apps/${id}/lifecycle?action=restart`],
    ['POST', `/api/agent/apps/${id}/deploy/stream`],
    ['POST', `/api/agent/apps/${id}/restore/stream`],
    ['DELETE', `/api/agent/apps/${id}`],
    ['DELETE', `/api/apps/${id}`],
    ['POST', '/api/upload/start', { appId: id, filename: 'app.bin', size: 10 }],
    ['PUT', `/api/apps/${id}/config`, { ...config, operationLocked: false, appLockID: '' }],
  ]) {
    const res = await page.request.fetch(path, { method, data });
    expect(res.status(), `${method} ${path}`).toBe(423);
    expect(await res.json()).toMatchObject({ code: method === 'DELETE' ? 'APP_DELETE_KEY_REQUIRED' : 'APP_LOCKED' });
  }

  await row.getByText(config.name).click();
  await page.getByRole('button', { name: '实时日志', exact: true }).click();
  await page.getByRole('button', { name: '暂停', exact: true }).click();
  await expect(page.getByRole('dialog')).toContainText('暂停日志跟随');
  await page.getByRole('dialog').getByRole('button', { name: '取消', exact: true }).click();
  await expect(page.getByRole('button', { name: '暂停', exact: true })).toBeVisible();

  await page.getByRole('button', { name: '启动', exact: true }).click();
  const key = page.getByLabel('Agent 连接密钥', { exact: true });
  await key.fill('wrong-fixture-key');
  await page.getByRole('button', { name: '验证并解锁' }).click();
  await expect(page.getByRole('alert')).toHaveText('Agent 连接密钥错误');
  await expect(key).toHaveValue('');
  await key.fill('tok');
  await page.getByRole('button', { name: '验证并解锁' }).click();
  await expect(page.getByRole('button', { name: '停止', exact: true })).toBeVisible();

  const readLock = async () => (await page.request.get(`/api/apps/${id}/lock`)).json();
  await page.reload();
  expect(await readLock()).toEqual({ locked: true, unlocked: true });
  await page.getByTitle('退出登录').click();
  await expect(usernameInput(page)).toBeVisible();
  await login(page);
  expect(await readLock()).toEqual({ locked: true, unlocked: false });
  await page.getByRole('navigation').getByRole('button', { name: '应用', exact: true }).click();
  await row.getByRole('button', { name: '解锁应用' }).click();
  await page.getByLabel('Agent 连接密钥', { exact: true }).fill('tok');
  await page.getByRole('button', { name: '验证并解锁' }).click();
  await expect(page.getByText('「应用锁测试」本次登录已解锁', { exact: true })).toBeVisible();
  await row.getByRole('button', { name: '管理应用锁' }).click();
  await page.getByRole('button', { name: '重新锁定', exact: true }).click();
  await expect(row.getByRole('button', { name: '解锁应用', exact: true })).toBeVisible();
  expect(await readLock()).toEqual({ locked: true, unlocked: false });
  await row.getByRole('button', { name: '解锁应用' }).click();
  await page.getByLabel('Agent 连接密钥', { exact: true }).fill('tok');
  await page.getByRole('button', { name: '验证并解锁' }).click();
  await row.getByRole('button', { name: '管理应用锁' }).click();
  await page.getByRole('button', { name: '取消锁定', exact: true }).click();
  await page.getByRole('dialog').getByRole('button', { name: '取消锁定', exact: true }).click();
  await expect(row.getByRole('button', { name: '锁定应用', exact: true })).toBeVisible();
});

test('后端应用展示内存和 CPU，详情重启后回填新 PID', async ({ page }) => {
  await login(page);
  const id = 'e2e-metrics-restart';
  const name = '资源用量测试';
  const config = { name, type: 'native-binary', runner: 'systemd', stage: 'prod', path: '/srv/apps/metrics/app', status: 'stopped' };
  expect((await page.request.put(`/api/apps/${id}/config`, { data: config })).ok()).toBeTruthy();
  expect((await page.request.post(`/api/agent/apps/${id}/lifecycle?action=start`)).ok()).toBeTruthy();
  await page.reload();
  await page.getByRole('navigation').getByRole('button', { name: '应用', exact: true }).click();
  const row = page.getByRole('row').filter({ hasText: name });
  const labels = row.getByRole('cell').filter({ hasText: name }).locator('.badge');
  await expect(labels).toHaveText(['生产', '内存 184 MB', 'CPU 50.0%']);

  await row.getByText(name, { exact: true }).click();
  await expect(page.getByText('pid 4321 · active', { exact: true })).toBeVisible();
  await expect(page.getByText('整机 CPU 占比 50.0% · 内存 184 MB', { exact: true })).toBeVisible();
  const stop = page.getByRole('button', { name: '停止', exact: true });
  const restart = page.getByRole('button', { name: '重启', exact: true });
  expect((await restart.boundingBox()).x).toBeGreaterThan((await stop.boundingBox()).x);
  const operation = page.waitForResponse((res) => res.url().endsWith(`/apps/${id}/lifecycle?action=restart`));
  await restart.click();
  expect(await (await operation).json()).toMatchObject({ active: true, pid: '5432', mem: '184 MB', cpu: '200.0%', cpuHost: '50.0%' });
  await expect(page.getByText('pid 5432 · active', { exact: true })).toBeVisible();

  const failure = page.waitForResponse((res) => res.url().endsWith(`/apps/${id}/lifecycle?action=restart`));
  await restart.click();
  expect(await (await failure).json()).toMatchObject({ error: '模拟启动失败，原进程已停止', status: { active: false } });
  await expect(page.getByRole('button', { name: '启动', exact: true })).toBeVisible();
  await expect(restart).toHaveCount(0);
  await expect(page.getByText('pid 5432 · active', { exact: true })).toHaveCount(0);
  await page.getByRole('navigation').getByRole('button', { name: '应用', exact: true }).click();
  await expect(labels).toHaveText(['生产']);
});

test('Java 原目标无法验证时允许管理员确认后修正 JAR 路径', async ({ page }) => {
  await login(page);
  const id = 'e2e-java-target';
  const name = 'Java 目标恢复测试';
  const oldPath = '/old-area/app.jar';
  const newPath = '/srv/apps/java-target/app.jar';
  const data = { name, type: 'java-jar', runner: 'nohup', path: oldPath, status: 'running', pid: '5678' };
  expect((await page.request.put(`/api/apps/${id}/config`, { data })).ok()).toBeTruthy();
  await page.reload();
  await page.getByRole('navigation').getByRole('button', { name: '应用', exact: true }).click();
  await page.getByText(name, { exact: true }).click();
  await page.locator('button.tab').filter({ hasText: '配置' }).click();
  await page.getByRole('button', { name: '编辑', exact: true }).click();
  await page.locator(`input[value="${oldPath}"]`).fill(newPath);
  await page.getByRole('button', { name: '保存配置', exact: true }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('确认迁移 Java 应用');
  await dialog.getByRole('button', { name: '确认并迁移' }).click();
  await expect(page.getByRole('button', { name: '编辑', exact: true })).toBeVisible();
  const stored = (await (await page.request.get('/api/apps')).json()).apps.find((app) => app.id === id);
  expect(stored).toMatchObject({ path: newPath, status: 'stopped', javaLaunchApplied: false });
  expect(stored.pid).toBeUndefined();
});

test('部署探活逐次输出，完成后保留各行时间', async ({ page }) => {
  await login(page);
  const saved = await page.request.put('/api/apps/e2e-probe-flow/config', {
    data: { name: '部署探活测试', type: 'native-binary', runner: 'systemd', path: '/srv/apps/e2e-probe-flow/app' },
  });
  expect(saved.ok()).toBeTruthy();
  await page.reload();
  await page.getByRole('navigation').getByRole('button', { name: '应用', exact: true }).click();
  await page.getByText('部署探活测试', { exact: true }).click();
  await page.getByRole('button', { name: '部署新版本', exact: true }).click();
  await page.locator('input[type="file"]').setInputFiles({ name: 'app.bin', buffer: Buffer.from('e2e-artifact'), mimeType: 'application/octet-stream' });
  await page.getByRole('button', { name: /开始部署/ }).click();

  const retry = page.locator('.console .ln').filter({ hasText: 'TCP 未通过' });
  const passed = page.locator('.console .ln').filter({ hasText: 'TCP 通过' });
  await expect(retry).toBeVisible();
  await expect(passed).toHaveCount(0);
  const timestamp = await retry.locator('.ts').textContent();
  await expect(passed).toBeVisible();
  await expect(page.getByText('部署成功 · v1 已上线', { exact: true })).toBeVisible();
  await expect(retry).toHaveCount(1);
  expect(await retry.locator('.ts').textContent()).toBe(timestamp);
  expect(await passed.locator('.ts').textContent()).not.toBe(timestamp);
});

test('回滚步骤按执行顺序展示，完成时间取 Agent 帧', async ({ page }) => {
  await login(page);
  const saved = await page.request.put('/api/apps/e2e-probe-rollback/config', {
    data: { name: '回滚探活测试', type: 'native-binary', runner: 'systemd', path: '/srv/apps/e2e-probe-rollback/app' },
  });
  expect(saved.ok()).toBeTruthy();
  await page.reload();
  await page.getByRole('navigation').getByRole('button', { name: '应用', exact: true }).click();
  await page.getByText('回滚探活测试', { exact: true }).click();
  await page.getByRole('button', { name: '部署新版本', exact: true }).click();
  await page.locator('input[type="file"]').setInputFiles({
    name: 'app.bin', buffer: Buffer.from('e2e-artifact'), mimeType: 'application/octet-stream',
  });
  await page.getByRole('button', { name: /开始部署/ }).click();
  const log = page.locator('.console');
  const summary = log.locator('.ln').filter({ hasText: '已自动回滚' });
  await expect(summary).toBeVisible();
  const text = await log.textContent();
  expect(text.indexOf('读取备份')).toBeLessThan(text.indexOf('旧版本探活通过'));
  const passed = log.locator('.ln').filter({ hasText: '旧版本探活通过' });
  expect(await passed.locator('.ts').textContent()).toBe(await summary.locator('.ts').textContent());
});

test('登录态在刷新后保持(httpOnly 会话)', async ({ page }) => {
  await login(page);
  await page.reload();
  await expect(usernameInput(page)).toHaveCount(0); // 仍在主壳,不回登录页
  await expect(page.getByRole('button', { name: '总览', exact: true })).toBeVisible();
});

test('Agent token 错误不会被误判为 Console 会话过期', async ({ page }) => {
  await login(page);
  const created = await page.request.post('/api/agents', {
    data: { name: 'E2E 错误 token Agent', addr: '127.0.0.1:9111', token: 'wrong-token' },
  });
  expect(created.ok()).toBeTruthy();
  const { id } = await created.json();

  try {
    const pingResponse = page.waitForResponse((r) => r.url().endsWith(`/api/agents/${id}/ping`));
    await page.getByRole('button', { name: 'Agent 管理', exact: true }).click();
    const ping = await pingResponse;
    expect(ping.status()).toBe(502);
    expect(await ping.json()).toMatchObject({ code: 'AGENT_AUTH_FAILED', online: false });

    const row = page.locator('tr').filter({ hasText: 'E2E 错误 token Agent' });
    await expect(row.getByText('共享 token 错误', { exact: true })).toBeVisible();
    await expect(usernameInput(page)).toHaveCount(0);
    await expect(page.getByRole('button', { name: '总览', exact: true })).toBeVisible();
  } finally {
    await page.request.delete(`/api/agents/${id}`);
  }
});

test('登出回到登录页', async ({ page }) => {
  await login(page);
  await page.getByTitle('退出登录').click();
  await expect(usernameInput(page)).toBeVisible({ timeout: 8000 });
});

test('登录后文件柜可选择永久存储并按永久状态展示', async ({ page }) => {
  await login(page);
  await page.getByRole('button', { name: '文件柜', exact: true }).click();

  const expiry = page.getByLabel('存储期限');
  await expect(expiry.locator('option')).toHaveText([
    '1 天后清理',
    '7 天后清理',
    '30 天后清理',
    '永不过期（永久存储）',
  ]);
  await expiry.selectOption('0');

  const responsePromise = page.waitForResponse((r) => r.url().endsWith('/api/cabinet') && r.request().method() === 'POST');
  await page.locator('input[type="file"]').setInputFiles({
    name: '永久文件.txt',
    mimeType: 'text/plain',
    buffer: Buffer.from('permanent-cabinet-file'),
  });
  const response = await responsePromise;
  expect(response.ok()).toBeTruthy();
  const meta = await response.json();
  expect(meta.expires).toBe(0);

  await expect(page.getByText('永久文件.txt')).toBeVisible();
  await expect(page.getByText('永久', { exact: true })).toBeVisible();
  await expect(page.getByText(/永久存储/).last()).toBeVisible();
});

test('admin 切换普通用户后只展示授权应用且不显示 Agent 功能', async ({ page }) => {
  await login(page);
  for (const app of [
    { id: 'acl-allowed', name: 'ACL 已授权应用' },
    { id: 'acl-denied', name: 'ACL 未授权应用' },
  ]) {
    await page.request.put(`/api/apps/${app.id}/config`, {
      data: { ...app, type: 'native-binary', runner: 'systemd', status: 'stopped', version: 'v1', path: `/srv/apps/${app.id}/app`, backupKeep: 10, logPaths: [] },
    });
  }
  const created = await page.request.post('/api/users', {
    data: { username: 'acl-user', password: 'acl-pass', appIds: ['acl-allowed'] },
  });
  expect(created.ok()).toBeTruthy();

  await page.getByTitle('退出登录').click();
  await usernameInput(page).fill('acl-user');
  await page.locator('input[type="password"]').fill('acl-pass');
  await page.getByRole('button', { name: '登录' }).click();
  await expect(usernameInput(page)).toHaveCount(0);

  const allowed = page.getByRole('row').filter({ hasText: 'ACL 已授权应用' });
  await expect(allowed.getByRole('cell', { name: '本机 Agent', exact: true })).toBeVisible();
  await expect(page.getByText('ACL 未授权应用')).toHaveCount(0);
  await expect(page.getByRole('button', { name: /新建应用/ })).toHaveCount(0);
  await expect(page.getByRole('navigation').getByRole('button', { name: 'Agent 管理' })).toHaveCount(0);
  await expect(page.getByText(/Agent 在线|Agent 不可达|Agent 探测中/)).toHaveCount(0);
  expect((await page.request.get('/api/agents')).status()).toBe(403);
});

test('新建应用 Runner 按真实能力置灰(pm2 不可用)', async ({ page }) => {
  await login(page);
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByRole('button', { name: /新建应用/ }).click();
  await expect(page.getByText('第 1 步 · 选择部署类型')).toBeVisible();
  // 选 native-binary(runners: systemd / pm2)→ 下一步到表单
  await page.getByRole('button', { name: /原生二进制/ }).click();
  await page.getByRole('button', { name: '下一步', exact: true }).click();
  // 假 Agent 报 pm2 不可用 → 该 option 置灰禁用;systemd 可用
  await expect(page.locator('option[value="pm2"]')).toBeDisabled();
  await expect(page.locator('option[value="systemd"]')).toBeEnabled();
});

test('Runner 不可用时预检提交首个可用 Runner(systemd 而非 pm2)', async ({ page }) => {
  await login(page);
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByRole('button', { name: /新建应用/ }).click();
  // node 的 Runner 顺序是 pm2 / systemd;假 Agent 报 pm2 不可用 → 应回落 systemd
  await page.getByRole('button', { name: /Node\.js/ }).click();
  await page.getByRole('button', { name: '下一步', exact: true }).click();
  await page.getByPlaceholder(/数据查询平台后端/).fill('e2e-runner');
  // node 必填:入口文件 + 端口(端口探活默认口径),否则「执行预检」按钮 disabled(requiredMissing 守卫)。
  await page.getByPlaceholder('server.js').fill('server.js');
  await page.getByPlaceholder('8080').fill('8090');
  // 拦截预检请求:UI 不手选 Runner 时,提交的应是 systemd(首个可用)而非 pm2(第一个但不可用)
  const reqPromise = page.waitForRequest((r) => r.url().includes('/api/agent/precheck'));
  await page.getByRole('button', { name: '执行预检' }).click();
  const req = await reqPromise;
  expect(req.url()).toContain('runner=systemd');
  expect(req.url()).not.toContain('runner=pm2');
});

test('tomcat-war 的 tomcat Runner 置灰(caps 缺 tomcat key → fail-closed)', async ({ page }) => {
  await login(page);
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByRole('button', { name: /新建应用/ }).click();
  await page.getByRole('button', { name: /Tomcat WAR/ }).click();
  await page.getByRole('button', { name: '下一步', exact: true }).click();
  // 假 Agent 能力清单不含 tomcat key → fail-closed:tomcat Runner option 置灰(不再恒可用)
  await expect(page.locator('option[value="tomcat"]')).toBeDisabled();
});

test('TongWeb WAR 使用独立目标路径和强制 HTTP 健康检查', async ({ page }) => {
  await login(page);
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByRole('button', { name: /新建应用/ }).click();
  await page.getByRole('button', { name: /TongWeb WAR/ }).click();
  await page.getByRole('button', { name: '下一步', exact: true }).click();

  await expect(page.locator('option[value="tongweb"]')).toBeEnabled();
  await expect(page.locator('select').filter({ has: page.locator('option[value="HTTP 200"]') })).toHaveValue('HTTP 200');
  await page.getByPlaceholder(/数据查询平台后端/).fill('e2e-tongweb-frontend');
  await page.getByPlaceholder('/opt/TongWeb/deployment/frontend.war').fill('/opt/TongWeb/deployment/frontend.war');
  await page.getByPlaceholder('http://127.0.0.1:8080/healthz').fill('http://127.0.0.1:8080/frontend/health');

  const reqPromise = page.waitForRequest((r) => r.url().includes('/api/agent/precheck'));
  await page.getByRole('button', { name: '执行预检' }).click();
  const req = await reqPromise;
  const u = new URL(req.url());
  expect(u.searchParams.get('type')).toBe('tongweb-war');
  expect(u.searchParams.get('runner')).toBe('tongweb');
  expect(u.searchParams.get('binPath')).toBe('/opt/TongWeb/deployment/frontend.war');
  expect(u.searchParams.get('port')).toBe('');
});

test('切换类型后陈旧 Runner 自动纠正(systemd → 软链)', async ({ page }) => {
  await login(page);
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByRole('button', { name: /新建应用/ }).click();
  // 先选 native-binary,手动选 systemd(可用)
  await page.getByRole('button', { name: /原生二进制/ }).click();
  await page.getByRole('button', { name: '下一步', exact: true }).click();
  const runnerSel = page.locator('select').filter({ has: page.locator('option[value="systemd"]') });
  await runnerSel.selectOption('systemd');
  await expect(runnerSel).toHaveValue('systemd');
  // 退回选 static-nginx(runner 仅 软链)→ 陈旧的 systemd 应被自动清空、回落 软链
  await page.getByRole('button', { name: '上一步', exact: true }).click();
  await page.getByRole('button', { name: /Static \/ Nginx/ }).click();
  await page.getByRole('button', { name: '下一步', exact: true }).click();
  const staticSel = page.locator('select').filter({ has: page.locator('option[value="软链"]') });
  await expect(staticSel).toHaveValue('软链');
});

test('真实应用部署弹窗无"示例制品演示"入口(必须真实文件)', async ({ page }) => {
  await login(page);
  await page.request.put('/api/apps/e2e-dep/config', {
    data: { id: 'e2e-dep', name: 'E2E 部署测试', type: 'native-binary', runner: 'systemd', status: 'running', version: 'v1', path: '/srv/apps/e2e-dep/app', backupKeep: 5, logPaths: [] },
  });
  await page.reload();
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByText('E2E 部署测试').click();
  await page.getByRole('button', { name: /部署新版本/ }).click();
  await expect(page.getByText(/拖拽制品到此处/)).toBeVisible();
  await expect(page.getByRole('button', { name: '使用示例制品演示' })).toHaveCount(0);
});

test('配置页 Runner 按 Agent 能力置灰(pm2 不可用)', async ({ page }) => {
  await login(page);
  await page.request.put('/api/apps/e2e-cfg/config', {
    data: { id: 'e2e-cfg', name: 'E2E 配置测试', type: 'native-binary', runner: 'systemd', status: 'running', version: 'v1', path: '/srv/apps/e2e-cfg/app', backupKeep: 5, logPaths: [] },
  });
  await page.reload();
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByText('E2E 配置测试').click();
  await page.locator('button.tab').filter({ hasText: '配置' }).click();
  await page.getByRole('button', { name: /编辑/ }).click();
  await expect(page.locator('option[value="pm2"]')).toBeDisabled();
});

test('配置页编辑端口保存成功(数值归一化;备份保留固定 10 只读)', async ({ page }) => {
  await login(page);
  await page.request.put('/api/apps/e2e-save/config', {
    data: { id: 'e2e-save', name: 'E2E 保存测试', type: 'native-binary', runner: 'systemd', status: 'running', version: 'v1', path: '/srv/apps/e2e-save/app', port: 8080, backupKeep: 10, logPaths: [] },
  });
  await page.reload();
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByText('E2E 保存测试').click();
  await page.locator('button.tab').filter({ hasText: '配置' }).click();
  await page.getByRole('button', { name: /编辑/ }).click();
  // 备份保留份数固定 10、只读;改端口应归一化为数值并保存成功
  const keepInput = page.locator('xpath=//label[contains(@class,"field-label") and contains(.,"备份保留份数")]/following-sibling::input[1]');
  await expect(keepInput).toBeDisabled();
  await expect(keepInput).toHaveValue('10');
  const portInput = page.locator('xpath=//label[contains(@class,"field-label") and contains(.,"端口")]/following-sibling::input[1]');
  await portInput.fill('9090');
  await page.getByRole('button', { name: /保存配置/ }).click();
  await expect(page.getByText('配置已保存')).toBeVisible({ timeout: 8000 });
});

test('tomcat 不显示启停按钮(容器托管,无 systemd 单元)', async ({ page }) => {
  await login(page);
  await page.request.put('/api/apps/e2e-tc/config', {
    data: { id: 'e2e-tc', name: 'E2E Tomcat', type: 'tomcat-war', runner: 'tomcat', status: 'running', version: 'v1', path: '/opt/tomcat/webapps/app.war', backupKeep: 5, logPaths: [] },
  });
  await page.reload();
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByText('E2E Tomcat').click();
  // tomcat 无 systemd 单元,点启停必 500 → 不应显示启停按钮
  await expect(page.getByRole('button', { name: '停止', exact: true })).toHaveCount(0);
  await expect(page.getByRole('button', { name: '启动', exact: true })).toHaveCount(0);
  await expect(page.getByRole('button', { name: '重启', exact: true })).toHaveCount(0);
  // 但「部署新版本」仍应有
  await expect(page.getByRole('button', { name: /部署新版本/ })).toBeVisible();
});

test('真实应用日志流失败显示错误态(不伪造模拟日志)', async ({ page }) => {
  await login(page);
  await page.request.put('/api/apps/e2e-log/config', {
    data: { id: 'e2e-log', name: 'E2E 日志测试', type: 'native-binary', runner: 'systemd', status: 'running', version: 'v1', path: '/srv/apps/e2e-log/app', backupKeep: 5, logPaths: [] },
  });
  await page.reload();
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByText('E2E 日志测试').click();
  await page.locator('button.tab').filter({ hasText: '实时日志' }).click();
  // 假 Agent 无 logs/stream 端点 → 流失败 → 错误态 + 重试,不出现模拟日志
  await expect(page.getByText('无法读取实时日志')).toBeVisible({ timeout: 8000 });
  await expect(page.getByRole('button', { name: /重试/ })).toBeVisible();
});

test('应用日志支持实时行数、历史文件搜索、上下文和分页', async ({ page }) => {
  await login(page);
  const path = '/srv/apps/e2e-log-history/app.log';
  const saved = await page.request.put('/api/apps/e2e-log-history/config', {
    data: { name: '历史日志测试', type: 'native-binary', runner: 'systemd', path: '/srv/apps/e2e-log-history/app', logPaths: [path] },
  });
  expect(saved.ok()).toBeTruthy();
  await page.reload();
  await page.getByRole('navigation').getByRole('button', { name: '应用', exact: true }).click();
  await page.getByText('历史日志测试', { exact: true }).click();
  await page.getByRole('button', { name: '实时日志', exact: true }).click();
  await expect(page.getByText('实时 fixture')).toBeVisible();
  const live = page.waitForResponse((response) => response.url().includes('/logs/stream?tail=500'));
  await page.getByRole('combobox', { name: '实时日志行数' }).selectOption('500');
  expect((await live).ok()).toBeTruthy();
  await expect(page.getByText('缓冲 1 / 500 行')).toBeVisible();
  await page.setViewportSize({ width: 1280, height: 720 });
  const output = page.locator('.app-live-log-output');
  const naturalHeight = (await output.boundingBox()).height;
  await page.getByRole('button', { name: '全屏查看日志' }).click();
  await expect(page.getByRole('button', { name: '退出全屏' })).toBeVisible();
  await expect.poll(async () => (await output.boundingBox()).height).toBeGreaterThan(naturalHeight + 80);
  const fullView = page.getByRole('region', { name: '应用日志' });
  await expect.poll(async () => (await fullView.boundingBox()).height).toBe(720);
  await expect(page.getByText('实时 fixture')).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(page.getByRole('button', { name: '全屏查看日志' })).toBeVisible();

  await page.getByRole('button', { name: '历史', exact: true }).click();
  await page.getByRole('combobox', { name: '历史日志源' }).selectOption(path);
  await page.getByRole('combobox', { name: '历史日志文件' }).selectOption('current');
  await page.getByLabel('从第 N 行之后').fill('2');
  await page.getByPlaceholder('留空浏览全部').fill('history fixture');
  const request = page.waitForRequest((r) => r.url().includes('/logs/history?') && r.url().includes('afterLine=2'));
  await page.getByRole('button', { name: '查询', exact: true }).click();
  expect(new URL((await request).url()).searchParams.get('file')).toBe('current');

  const results = page.getByLabel('历史日志结果', { exact: true });
  await expect(results).toContainText('#3');
  await expect(results.locator('mark')).toHaveText('history fixture');
  await results.getByRole('button', { name: '上下文' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('上一行日志');
  await expect(dialog.locator('[data-target=true]')).toContainText('#3');
  await expect(dialog).toContainText('下一行日志');
  await dialog.getByRole('button', { name: '关闭', exact: true }).click();
  await page.getByRole('button', { name: '下一页' }).click();
  await expect(results).toContainText('page two');
  await page.getByRole('button', { name: '上一页' }).click();
  await expect(results).toContainText('#3');
});

test('真实应用备份接口失败显示错误态(不回退 mock)', async ({ page }) => {
  await login(page);
  // 经 API 建一个真实类型应用(假 Agent 的 backups 端点会 500)
  await page.request.put('/api/apps/e2e-bak/config', {
    data: {
      id: 'e2e-bak', name: 'E2E 备份测试', type: 'native-binary', runner: 'systemd',
      status: 'running', version: 'v1', path: '/srv/apps/e2e-bak/app',
      backupKeep: 5, logPaths: ['/srv/apps/e2e-bak/logs/app.log'],
    },
  });
  await page.reload();
  await page.getByRole('button', { name: '应用', exact: true }).click();
  const row = page.getByText('E2E 备份测试');
  await expect(row).toBeVisible();
  await row.click();
  // 进入详情页后点「备份」标签(Tabs 渲染为 button.tab)
  const bakTab = page.locator('button.tab').filter({ hasText: '备份' });
  await expect(bakTab).toBeVisible();
  await bakTab.click();
  // 备份失败态:显示错误提示,不回退/不显示 mock 备份
  await expect(page.getByText(/无法读取真实备份|Agent 备份列表不可用|Agent 不可达/).first()).toBeVisible({ timeout: 8000 });
});

test('真实部署结束后主动刷新备份列表与角标', async ({ page }) => {
  await login(page);
  await page.request.put('/api/apps/e2e-refresh/config', {
    data: { id: 'e2e-refresh', name: 'E2E 备份刷新', type: 'native-binary', runner: 'systemd', status: 'running', version: 'v0', path: '/srv/apps/e2e-refresh/app', backupKeep: 10, logPaths: [] },
  });
  await page.reload();
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByText('E2E 备份刷新').click();
  const bakTab = page.locator('button.tab').filter({ hasText: '备份' });
  await bakTab.click();
  await expect(page.getByText('v-old')).toBeVisible();

  await page.getByRole('button', { name: /部署新版本/ }).click();
  await page.locator('input[type="file"]').setInputFiles({ name: 'app.bin', mimeType: 'application/octet-stream', buffer: Buffer.from('e2e-artifact') });
  await page.getByRole('button', { name: /开始部署/ }).click();
  await expect(page.getByText('部署成功 · v1 已上线', { exact: true })).toBeVisible({ timeout: 8000 });
  await page.getByText('关闭', { exact: true }).click();

  await expect(page.getByText('v-new')).toBeVisible({ timeout: 8000 });
  await expect(bakTab).toContainText('2');
});

// 回归:static-nginx 新建必须真正落库、刷新后仍在。曾因两处叠加变成「假建」——
// (1) 向导对 static 默认 healthType=端口探活,被后端 validateAppConfig 拒绝(static 无独立进程,端口探活须有效端口);
// (2) addApp 乐观 fire-and-forget,不 await 落库结果就 toast「创建成功」并跳转,刷新后应用消失。
test('新建 static-nginx 应用真正落库、刷新后仍在(默认不做端口探活)', async ({ page }) => {
  await login(page);
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await page.getByRole('button', { name: /新建应用/ }).click();
  // 第 1 步:选 Static / Nginx(runner 仅「软链」,无运行时依赖)
  await page.getByRole('button', { name: /Static \/ Nginx/ }).click();
  await page.getByRole('button', { name: '下一步', exact: true }).click();
  // 第 2 步:应用名 + 目标目录(static 必填,否则「执行预检」按钮 disabled)
  await page.locator('xpath=//label[contains(@class,"field-label") and contains(.,"应用名")]/following-sibling::input[1]').fill('E2E 静态站点');
  await page.locator('xpath=//label[contains(@class,"field-label") and contains(.,"目标目录")]/following-sibling::input[1]').fill('/data/web/e2e-static');
  await page.getByRole('button', { name: '执行预检' }).click();
  // 第 3 步:fake-agent 预检恒通过 → 创建应用
  await page.getByRole('button', { name: '创建应用' }).click();
  await expect(page.getByText(/创建成功/)).toBeVisible({ timeout: 8000 });
  // 关键回归:刷新后应用仍在列表——证明真的落库了,不是「假建」。
  // 创建成功会跳到详情页,刷新后面包屑与侧栏都有「应用」,用侧栏导航消歧。
  await page.reload();
  await page.getByRole('navigation').getByRole('button', { name: '应用', exact: true }).click();
  await expect(page.getByText('E2E 静态站点')).toBeVisible({ timeout: 8000 });
});
