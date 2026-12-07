import { test, expect } from '@playwright/test';

test('应用、回收站和审计日志在表格内滚动，标题与分页留在一屏内', async ({ page }) => {
  const apps = Array.from({ length: 65 }, (_, i) => ({
    id: `scroll-app-${i}`, name: `测试应用 ${i}`, type: 'native-binary', runner: 'nohup',
    path: `/srv/apps/scroll-app-${i}/app`, status: 'stopped',
  }));
  const audit = Array.from({ length: 130 }, (_, i) => ({
    id: `scroll-audit-${i}`, time: 1733000000000 - i * 1000, user: 'admin',
    action: '修改配置', target: `审计对象 ${i}`, result: '成功',
  }));
  const trash = apps.map((app) => ({ ...app, name: `回收站应用 ${app.id}`, deletedAt: 1733000000000 }));

  await page.route('**/api/data', (route) => route.fulfill({ json: { apps, audit: [] } }));
  await page.route('**/api/apps', (route) => route.fulfill({ json: { apps } }));
  await page.route(/\/api\/apps\/trash\?/, (route) => {
    const offset = Number(new URL(route.request().url()).searchParams.get('offset')) || 0;
    return route.fulfill({ json: { items: trash.slice(offset, offset + 50), hasMore: offset + 50 < trash.length } });
  });
  await page.route(/\/api\/audit\?/, (route) => {
    const offset = Number(new URL(route.request().url()).searchParams.get('offset')) || 0;
    return route.fulfill({ json: { items: audit.slice(offset, offset + 100), total: audit.length } });
  });

  const content = page.locator('.content');
  const noPageScroll = () => expect(content.evaluate((el) => ({
    top: el.scrollTop, overflow: el.scrollHeight - el.clientHeight,
  }))).resolves.toEqual({ top: 0, overflow: 0 });
  const scrollTable = async (region, heading, lastRow) => {
    const header = region.getByRole('columnheader').first();
    await expect(header).toBeInViewport();
    await expect(region.getByText(lastRow, { exact: true })).not.toBeInViewport();
    const before = await header.boundingBox();
    const title = await heading.boundingBox();
    await region.hover();
    await page.mouse.wheel(0, 600);
    await expect.poll(() => region.evaluate((el) => el.scrollTop)).toBeGreaterThan(300);
    expect((await header.boundingBox()).y).toBeCloseTo(before.y, 0);
    expect((await heading.boundingBox()).y).toBeCloseTo(title.y, 0);
    await noPageScroll();

    await region.focus();
    await page.keyboard.press('End');
    await expect(region.getByText(lastRow, { exact: true })).toBeInViewport();
    await noPageScroll();
  };

  await page.setViewportSize({ width: 1920, height: 900 });
  await page.goto('/');
  await page.locator('input[autocomplete="username"]').fill('admin');
  await page.locator('input[type="password"]').fill('1qaz@WSX');
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await page.getByRole('button', { name: '应用', exact: true }).click();

  const appTable = page.getByRole('region', { name: '应用表格', exact: true });
  const appTitle = page.getByRole('heading', { name: '应用 Applications' });
  await scrollTable(appTable, appTitle, '测试应用 64');
  await page.setViewportSize({ width: 1024, height: 600 });
  expect(await appTable.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeGreaterThan(0);
  await noPageScroll();
  await appTable.evaluate((el) => { el.scrollTop = 0; });
  await appTable.getByRole('button', { name: '选择 测试应用 0', exact: true }).click();
  await expect(page.getByRole('button', { name: '批量停止' })).toBeInViewport();
  await noPageScroll();

  await page.getByRole('button', { name: '回收站', exact: true }).click();
  const trashTable = page.getByRole('region', { name: '回收站应用表格' });
  await scrollTable(trashTable, page.getByRole('heading', { name: '应用回收站' }), '回收站应用 scroll-app-49');
  await expect(page.getByRole('button', { name: '下一页' })).toBeInViewport();
  await page.getByRole('button', { name: '下一页' }).click();
  await expect(trashTable.getByText('回收站应用 scroll-app-50', { exact: true })).toBeInViewport();

  await page.getByRole('button', { name: '审计日志', exact: true }).click();
  const auditTable = page.getByRole('region', { name: '审计日志表格' });
  await scrollTable(auditTable, page.getByRole('heading', { name: '审计日志 Audit' }), '审计对象 99');
  await expect(page.getByRole('button', { name: '下一页' })).toBeInViewport();
  await page.getByRole('button', { name: '下一页' }).click();
  await expect(auditTable.getByText('审计对象 100', { exact: true })).toBeInViewport();
  expect(await auditTable.evaluate((el) => el.scrollTop)).toBe(0);
  await noPageScroll();
});
