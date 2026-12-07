import { expect, test } from '@playwright/test';

test('应用下线后可从回收站还原管理记录', async ({ page }) => {
  await page.goto('/');
  await page.locator('input[autocomplete="username"]').fill('admin');
  await page.locator('input[type="password"]').fill('1qaz@WSX');
  await page.getByRole('button', { name: '登录' }).click();
  await expect(page.locator('input[autocomplete="username"]')).toHaveCount(0);

  const response = await page.request.put('/api/apps/e2e-trash/config', {
    data: {
      name: '回收站测试应用', type: 'native-binary', runner: 'systemd',
      path: '/srv/apps/e2e-trash/app', status: 'running', version: 'v1',
    },
  });
  expect(response.ok()).toBeTruthy();
  await page.reload();
  await page.getByRole('button', { name: '应用', exact: true }).click();
  const row = page.getByRole('row').filter({ hasText: '回收站测试应用' });
  await row.getByTitle('删除应用').click();
  const dialog = page.getByRole('dialog');
  const key = dialog.getByLabel('Agent 连接密钥');
  const remove = dialog.getByRole('button', { name: '删除', exact: true });
  await expect(remove).toBeDisabled();
  await key.fill('wrong-fixture-key');
  await remove.click();
  await expect(dialog.getByRole('alert')).toContainText('Agent 连接密钥错误');
  await expect(key).toHaveValue('');
  await expect(row).toBeVisible();
  await key.fill('tok');
  await remove.click();
  await expect(row).toHaveCount(0);

  await page.getByRole('button', { name: '回收站', exact: true }).click();
  await expect(page.getByRole('heading', { name: '应用回收站' })).toBeVisible();
  await row.getByRole('button', { name: '还原', exact: true }).click();
  await page.getByRole('dialog').getByRole('button', { name: '还原', exact: true }).click();
  await expect(page.getByText('回收站为空')).toBeVisible();
  await page.getByRole('button', { name: '返回应用列表' }).click();
  await expect(row).toContainText('v1');

  const apps = await (await page.request.get('/api/apps')).json();
  expect(apps.apps.find((app) => app.id === 'e2e-trash')).toMatchObject({
    name: '回收站测试应用', version: 'v1', status: 'stopped',
  });
});
