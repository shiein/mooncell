import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';

test('应用列表展示授权应用的部署 Agent，并在窄屏保留表内滚动', async ({ page }) => {
  const login = async (username, password) => {
    await page.locator('input[autocomplete="username"]').fill(username);
    await page.locator('input[type="password"]').fill(password);
    await page.getByRole('button', { name: '登录', exact: true }).click();
  };
  const openApps = () => page.getByRole('button', { name: '应用', exact: true }).click();
  const remoteName = '华东应用节点';
  const remoteAddr = '127.0.0.1:30056';
  const token = randomUUID();
  const localID = 'e2e-agent-column-local';
  const remoteID = 'e2e-agent-column-remote';

  await page.setViewportSize({ width: 2240, height: 980 });
  await page.goto('/');
  await login('admin', '1qaz@WSX');
  await expect(page.getByRole('button', { name: '应用', exact: true })).toBeVisible();
  const registered = await page.request.post('/api/agents', { data: { name: remoteName, addr: remoteAddr, token } });
  expect(registered.ok(), await registered.text()).toBeTruthy();
  const { id: agentId } = await registered.json();
  for (const [id, name, target] of [[localID, '本机测试应用', undefined], [remoteID, '远端测试应用', agentId]]) {
    const saved = await page.request.put(`/api/apps/${id}/config`, {
      data: { name, type: 'native-binary', runner: 'nohup', path: `/srv/apps/${id}/app`, agentId: target, agentName: '伪造节点名' },
    });
    expect(saved.ok(), await saved.text()).toBeTruthy();
  }
  // 应用定期刷新如实读取新建记录。
  await openApps();
  const table = page.locator('.app-list-table');
  await expect(table.getByRole('columnheader', { name: '部署 Agent' })).toBeVisible();
  await expect(table.getByRole('row').filter({ hasText: '本机测试应用' })
    .getByRole('cell', { name: '本机 Agent', exact: true })).toBeVisible();
  await expect(table.getByRole('row').filter({ hasText: '远端测试应用' })
    .getByRole('cell', { name: remoteName, exact: true })).toBeVisible();
  expect(await page.locator('.content-inner').evaluate((node) => node.clientWidth)).toBe(1680);

  await page.setViewportSize({ width: 1024, height: 860 });
  const tableCard = table.locator('..');
  expect(await tableCard.evaluate((node) => {
    node.scrollLeft = node.scrollWidth;
    return node.scrollLeft;
  })).toBeGreaterThan(0);
  expect(await page.locator('.content').evaluate((node) => node.scrollWidth)).toBeLessThanOrEqual(800);

  const renamedAgent = '华东生产节点';
  const renamed = await page.request.put(`/api/agents/${agentId}`, { data: { name: renamedAgent, addr: remoteAddr } });
  expect(renamed.ok(), await renamed.text()).toBeTruthy();
  const username = 'e2e-agent-column-user';
  const password = randomUUID();
  const created = await page.request.post('/api/users', { data: { username, password, appIds: [remoteID] } });
  expect(created.ok(), await created.text()).toBeTruthy();
  await page.getByRole('button', { name: '退出登录' }).click();
  await login(username, password);
  await openApps();
  await expect(table.getByRole('cell', { name: renamedAgent, exact: true })).toBeVisible();
  await expect(table.getByText('本机测试应用')).toHaveCount(0);
  expect((await page.request.get('/api/agents')).status()).toBe(403);
  const listed = await page.request.get('/api/apps');
  const { apps } = await listed.json();
  expect(apps.map(({ id, agentName }) => ({ id, agentName }))).toEqual([{ id: remoteID, agentName: renamedAgent }]);
  expect(JSON.stringify(apps)).not.toContain(remoteAddr);
  expect(JSON.stringify(apps)).not.toContain(token);
});
