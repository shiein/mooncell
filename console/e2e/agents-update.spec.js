import { test, expect } from '@playwright/test';

test('全选仅包含可更新 Agent，单台失败后继续更新下一台', async ({ page }) => {
  const agents = [
    { id: 'arm', name: 'ARM 节点', os: 'linux/arm64', version: 'v1' },
    { id: 'x86', name: 'x86 节点', os: 'linux/amd64', version: 'v1' },
    { id: 'current', name: '已更新节点', os: 'linux/amd64', version: 'v2' },
    { id: 'offline', name: '离线节点' },
    { id: 'unsupported', name: '无匹配包节点', os: 'linux/riscv64', version: 'v1' },
  ];
  const requests = [];
  await page.route('**/api/agents', (route) => route.fulfill({
    json: { agents: agents.map(({ id, name }) => ({ id, name, addr: `${id}.fixture.invalid:9100` })) },
  }));
  await page.route('**/api/agent-binaries', (route) => route.fulfill({
    json: { binaries: [
      { arch: 'amd64', sha256: 'x86-digest', version: 'v2', size: 1, time: 1 },
      { arch: 'arm64', sha256: 'arm-digest', version: 'v3', size: 1, time: 1 },
    ] },
  }));
  await page.route('**/api/agents/*/ping', (route) => {
    const id = new URL(route.request().url()).pathname.split('/')[3];
    const agent = agents.find((item) => item.id === id);
    return route.fulfill({ json: { ok: Boolean(agent.os), os: agent.os, version: agent.version } });
  });
  await page.route('**/api/agents/*/update?*', (route) => {
    const url = new URL(route.request().url());
    const id = url.pathname.split('/')[3];
    requests.push([id, url.searchParams.get('expectedSha256')]);
    if (id === 'arm') return route.fulfill({ status: 502, json: { error: '重启未确认' } });
    return route.fulfill({ json: { ok: true, confirmed: true, version: 'v2' } });
  });

  await page.goto('/');
  await page.locator('input[autocomplete="username"]').fill('admin');
  await page.locator('input[type="password"]').fill('1qaz@WSX');
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await page.getByRole('button', { name: 'Agent 管理', exact: true }).click();

  const arm = page.getByRole('button', { name: '选择 ARM 节点' });
  const x86 = page.getByRole('button', { name: '选择 x86 节点' });
  const selectAll = page.getByRole('button', { name: '全选可更新 Agent' });
  const batch = page.getByRole('button', { name: '批量更新', exact: true });
  await expect(arm).toBeEnabled();
  await expect(x86).toBeEnabled();
  await expect(page.getByText('在线 · linux/riscv64')).toBeVisible();
  await expect(page.getByRole('button', { name: '选择 无匹配包节点' })).toBeDisabled();
  await expect(page.getByRole('button', { name: '选择 离线节点' })).toBeDisabled();
  await expect(page.getByRole('button', { name: '选择 已更新节点' })).toBeDisabled();
  await expect(page.getByRole('row').filter({ hasText: '已更新节点' })
    .getByRole('button', { name: '更新', exact: true })).toBeEnabled();

  await arm.click();
  await batch.click();
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByText('linux/arm64 · v1 → v3')).toBeVisible();
  await expect(dialog.getByRole('button', { name: '确认更新 1 台' })).toBeVisible();
  await dialog.getByRole('button', { name: '取消' }).click();
  expect(requests).toEqual([]);
  await selectAll.click();
  await expect(arm).toHaveAttribute('aria-pressed', 'true');
  await expect(x86).toHaveAttribute('aria-pressed', 'true');
  await batch.click();
  await expect(dialog.getByText('linux/amd64 · v1 → v2')).toBeVisible();
  await dialog.getByRole('button', { name: '确认更新 2 台' }).click();
  await expect(dialog.getByRole('status')).toContainText('成功 1 台 · 失败 1 台 · 跳过 0 台 · 共 2 台');
  await expect(dialog.getByText('重启未确认')).toBeVisible();
  await expect(dialog.getByText('已上线 v2')).toBeVisible();
  expect(requests).toEqual([['arm', 'arm-digest'], ['x86', 'x86-digest']]);
  await dialog.getByRole('button', { name: '完成' }).click();
  await expect(x86).toBeDisabled();
  await expect(arm).toBeEnabled();
});
