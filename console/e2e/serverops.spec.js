import { expect, test } from '@playwright/test';

test('运维连接默认不保活和保存密码，显式保存后需本地口令解密', async ({ page }) => {
  const resourceURL = '**/api/server-resources/browser-fixture';
  const connections = [];
  let lease = false;
  let rejectSavedPassword = false;
  let terminalSocket;
  const password = 'fake-server-secret';
  const passphrase = 'separate local passphrase';
  await page.route(resourceURL, (route) => route.fulfill({ json: {
    id: 'browser-fixture', name: 'SSH 测试主机', host: 'target.fixture', port: 22,
    username: 'ops', hostKeyStatus: 'trusted', hostKeySha256: 'SHA256:fixture',
  } }));
  await page.route(`${resourceURL}/sessions`, async (route) => {
    const body = route.request().postDataJSON();
    if (!body.password && !lease) {
      await route.fulfill({ status: 428, json: { code: 'PASSWORD_REQUIRED', message: '请输入 SSH 密码' } });
      return;
    }
    connections.push(body);
    if (body.password === password && rejectSavedPassword) {
      await route.fulfill({ status: 422, json: { code: 'SSH_AUTH_FAILED' } });
      return;
    }
    lease = true;
    await route.fulfill({ json: { sessionId: 'ssh-fixture', keepAlive: body.keepAlive } });
  });
  await page.route(`${resourceURL}/sessions/ssh-fixture`, (route) => route.fulfill({ json: { ok: true } }));
  await page.route(`${resourceURL}/sessions/ssh-fixture/**`, (route) => route.fulfill({
    status: 502, json: { code: 'SFTP_UNAVAILABLE', message: '当前 SSH 连接未能打开 SFTP 文件通道' },
  }));
  await page.routeWebSocket(`${resourceURL}/sessions/ssh-fixture/terminal`, (ws) => {
    terminalSocket = ws;
    ws.onMessage(() => {});
    ws.send(JSON.stringify({ type: 'ready' }));
  });

  await page.goto('/');
  await page.locator('input[autocomplete="username"]').fill('admin');
  await page.locator('input[type="password"]').fill('1qaz@WSX');
  await page.getByRole('button', { name: '登录' }).click();
  await expect(page.locator('input[autocomplete="username"]')).toHaveCount(0);
  await page.goto('/#/server-operations/browser-fixture');
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByLabel(/保持连接/)).not.toBeChecked();
  await expect(dialog.getByLabel(/在此浏览器加密保存/)).not.toBeChecked();
  await dialog.getByLabel('SSH 密码', { exact: true }).fill(password);
  await dialog.getByLabel(/保持连接/).check();
  await dialog.getByLabel(/在此浏览器加密保存/).check();
  const localPassphrase = dialog.getByLabel('本地加密口令', { exact: true });
  await localPassphrase.fill(passphrase);
  await dialog.getByRole('button', { name: '连接', exact: true }).click();
  await expect(page.getByText('已连接 · 保活')).toBeVisible();
  await expect(page.getByText('文件 · target.fixture')).toBeVisible();
  await expect(page.getByText(/管理员提供的目标机 SFTP/)).toBeVisible();
  await expect.poll(() => page.evaluate(() => Object.entries(localStorage)
    .find(([key]) => key.startsWith('mc:ssh-credential:'))?.[1] || '')).toContain('"v":1');
  const stored = await page.evaluate(() => JSON.stringify(localStorage));
  expect(stored).not.toContain(password);
  expect(stored).not.toContain(passphrase);

  await expect(page.getByRole('button', { name: '常用命令' })).toBeEnabled();
  terminalSocket.close({ code: 1001 });
  await expect(page.getByText('终端连接中断')).toBeVisible();
  await expect(page.getByText('文件 · target.fixture')).toBeVisible();
  await page.getByRole('button', { name: '重连终端' }).click();
  await expect(page.getByRole('button', { name: '常用命令' })).toBeEnabled();
  expect(connections).toHaveLength(1);

  await page.getByRole('button', { name: '常用命令' }).click();
  await dialog.getByLabel('操作', { exact: true }).selectOption('firewall-add');
  await dialog.getByLabel('端口', { exact: true }).fill('8443');
  await dialog.getByLabel('防火墙', { exact: true }).selectOption('firewalld');
  const copy = dialog.getByRole('button', { name: '复制命令' });
  await expect(copy).toBeDisabled();
  await dialog.getByLabel(/我确认目标主机和端口/).check();
  await expect(dialog.getByLabel('命令预览')).toHaveValue(/--add-port=8443\/tcp/);
  await expect(copy).toBeEnabled();
  await dialog.getByLabel('端口', { exact: true }).fill('9663');
  await expect(copy).toBeDisabled();
  await dialog.getByRole('button', { name: '关闭', exact: true }).last().click();

  await page.getByRole('button', { name: '断开', exact: true }).click();
  await page.getByRole('banner').getByRole('button', { name: '连接', exact: true }).click();
  await expect(page.getByText('已连接 · 保活')).toBeVisible();
  expect(connections.at(-1)).toMatchObject({ password: '', keepAlive: true });
  await page.getByRole('button', { name: '断开', exact: true }).click();
  await page.getByRole('button', { name: '连接选项' }).click();
  await expect(dialog.getByText(/将使用本次 Mooncell 登录的 SSH 凭据/)).toBeVisible();
  await dialog.getByLabel(/保持连接/).uncheck();
  await dialog.getByRole('button', { name: '连接', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  expect(connections.at(-1)).toMatchObject({ password: '', keepAlive: false });

  lease = false;
  rejectSavedPassword = true;
  await page.reload();
  await localPassphrase.fill('wrong local passphrase');
  await dialog.getByRole('button', { name: '连接', exact: true }).click();
  await expect(dialog.getByRole('alert')).toHaveText(/无法解密/);
  expect(connections).toHaveLength(3);
  await localPassphrase.fill(passphrase);
  await dialog.getByRole('button', { name: '连接', exact: true }).click();
  await expect(dialog.getByRole('alert')).toHaveText(/SSH 用户名或密码错误/);
  await expect(dialog.getByLabel('SSH 密码', { exact: true })).toBeVisible();
  await expect(localPassphrase).toHaveCount(0);
  await dialog.getByLabel('SSH 密码', { exact: true }).fill('changed-fixture-password');
  await dialog.getByRole('button', { name: '连接', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  expect(connections.at(-2)).toMatchObject({ password, keepAlive: false });
  expect(connections.at(-1)).toMatchObject({ password: 'changed-fixture-password', keepAlive: false });
});
