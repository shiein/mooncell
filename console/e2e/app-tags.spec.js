import { test, expect } from '@playwright/test';
import { randomUUID } from 'node:crypto';

test('应用标签可添加、改名、删除，也可和环境筛选叠加', async ({ page }) => {
  const login = async (username, password) => {
    await page.locator('input[autocomplete="username"]').fill(username);
    await page.locator('input[type="password"]').fill(password);
    await page.getByRole('button', { name: '登录', exact: true }).click();
    await expect(page.getByRole('button', { name: '应用', exact: true })).toBeVisible();
  };
  const openApps = () => page.getByRole('button', { name: '应用', exact: true }).click();
  const alpha = 'e2e-tags-alpha';
  const beta = 'e2e-tags-beta';
  const config = (id, name, stage) => ({ name, stage, type: 'native-binary', runner: 'nohup', path: `/srv/apps/${id}/app` });

  await page.setViewportSize({ width: 1440, height: 800 });
  await page.goto('/');
  await login('admin', '1qaz@WSX');
  expect((await page.request.put(`/api/apps/${alpha}/config`, { data: config(alpha, '标签测试应用', 'prod') })).ok()).toBeTruthy();
  expect((await page.request.put(`/api/apps/${beta}/config`, { data: config(beta, '另一个应用', 'test') })).ok()).toBeTruthy();
  expect((await page.request.put(`/api/apps/${beta}/tags`, { data: { tags: ['未授权标签'] } })).ok()).toBeTruthy();
  await page.reload();
  await openApps();

  const table = page.getByRole('region', { name: '应用表格', exact: true });
  const row = table.getByRole('row').filter({ hasText: '标签测试应用' });
  const manage = row.getByRole('button', { name: '管理 标签测试应用 的标签' });
  const dialog = page.getByRole('dialog');
  const filters = page.getByRole('group', { name: '按标签筛选' });

  await manage.click();
  await expect(dialog.getByRole('heading', { name: '管理应用标签' })).toBeVisible();
  await dialog.getByRole('textbox', { name: '标签 1' }).fill('支付');
  await dialog.getByRole('button', { name: '添加标签' }).click();
  await dialog.getByRole('textbox', { name: '标签 2' }).fill('内部');
  await dialog.getByRole('button', { name: '保存标签' }).click();
  await expect(row.getByText('支付', { exact: true })).toBeVisible();

  const paymentFilter = filters.getByRole('button', { name: '支付' });
  await paymentFilter.click();
  await expect(paymentFilter).toHaveAttribute('aria-pressed', 'true');
  await expect(table.getByText('另一个应用')).toHaveCount(0);
  const environment = page.getByRole('combobox').filter({ has: page.getByRole('option', { name: '全部环境' }) });
  await environment.selectOption('test');
  await expect(table.getByText('没有匹配的应用')).toBeVisible();
  await environment.selectOption('all');
  await expect(row).toBeVisible();

  await manage.click();
  await dialog.getByRole('textbox', { name: '标签 1' }).fill('网关');
  await dialog.getByRole('button', { name: '移除标签 2' }).click();
  await dialog.getByRole('button', { name: '保存标签' }).click();
  await expect(filters.getByRole('button', { name: '网关' })).toBeVisible();
  await expect(paymentFilter).toHaveCount(0);
  await expect(filters.getByRole('button', { name: '内部' })).toHaveCount(0);
  await expect(table.getByText('另一个应用')).toBeVisible();

  const savedConfig = await page.request.put(`/api/apps/${alpha}/config`, {
    data: { ...config(alpha, '标签测试应用', 'prod'), tags: ['配置页的旧标签'] },
  });
  expect(savedConfig.ok()).toBeTruthy();
  const { apps } = await (await page.request.get('/api/apps')).json();
  expect(apps.find((app) => app.id === alpha).tags).toEqual(['网关']);

  const locked = await page.request.post(`/api/apps/${alpha}/lock`);
  expect(locked.ok()).toBeTruthy();
  expect((await page.request.put(`/api/apps/${alpha}/tags`, { data: { tags: [] } })).status()).toBe(423);
  await manage.click();
  await expect(dialog.getByLabel('Agent 连接密钥')).toBeVisible();
  await dialog.getByRole('button', { name: '取消', exact: true }).click();

  const username = 'e2e-app-tag-user';
  const password = randomUUID();
  expect((await page.request.post('/api/users', { data: { username, password, appIds: [alpha] } })).ok()).toBeTruthy();
  await page.getByRole('button', { name: '退出登录' }).click();
  await login(username, password);
  await openApps();
  await expect(filters.getByRole('button', { name: '网关' })).toBeVisible();
  await expect(filters.getByRole('button', { name: '未授权标签' })).toHaveCount(0);
  await expect(manage).toHaveCount(0);
  expect((await page.request.put(`/api/apps/${alpha}/tags`, { data: { tags: [] } })).status()).toBe(403);
});
