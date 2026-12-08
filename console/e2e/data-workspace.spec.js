import { test, expect } from '@playwright/test';

test('SQL 工作台可从多语句选区定位并执行跨行建表语句', async ({ page }) => {
  const ddl = "CREATE TABLE sql_fixture (\n  id INTEGER PRIMARY KEY,\n  label TEXT DEFAULT 'x;y'\n);";
  const script = ddl + '\nCREATE INDEX sql_fixture_idx ON sql_fixture (label);';
  const executeRequests = [];
  const resource = {
    id: 'ddl-fixture', name: 'DDL 测试库', dbType: 'pgx',
    host: 'fixture.invalid', port: 5432, databaseName: 'fixture', accessMode: 'write',
  };
  await page.route('**/api/data-resources', (route) => route.fulfill({ json: { resources: [resource] } }));
  const workspace = { workspaceId: 'fixture', autoCommit: true, txState: 'none' };
  const responses = {
    '/workspaces': workspace,
    '/workspaces/fixture': { ok: true },
    '/metadata/children': { children: [] },
    '/saved-sql': { savedSql: [] },
    '/capabilities': { ddlSupported: true },
  };
  await page.route('**/api/data-resources/ddl-fixture/**', (route) => {
    const path = new URL(route.request().url()).pathname.split('/ddl-fixture')[1];
    if (path !== '/workspaces/fixture/execute') {
      return route.fulfill({ json: responses[path], status: responses[path] ? 200 : 404 });
    }
    const { sql } = route.request().postDataJSON();
    executeRequests.push(sql);
    if (sql === script) {
      return route.fulfill({
        status: 400,
        json: { code: 'SQL_MULTIPLE_STATEMENTS', error: '本次包含多条语句', txState: 'none' },
      });
    }
    if (sql !== ddl) {
      return route.fulfill({ status: 400, json: { error: '请求包含意外的 SQL 文本' } });
    }
    return route.fulfill({ json: { statementType: 'DDL', durationMs: 3, txState: 'none' } });
  });

  await page.goto('/');
  await page.locator('input[autocomplete="username"]').fill('admin');
  await page.locator('input[type="password"]').fill('1qaz@WSX');
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await page.getByRole('button', { name: '数据资源', exact: true }).click();
  await page.getByRole('row').filter({ hasText: resource.name }).getByRole('button', { name: '进入' }).click();

  const editor = page.locator('.cm-content');
  await editor.click();
  await page.keyboard.insertText(script);
  await editor.press('ControlOrMeta+a');
  const execute = page.getByRole('button', { name: '执行', exact: true });
  await execute.click();
  await page.getByRole('button', { name: '选中一条语句' }).click();
  expect(executeRequests).toEqual([script]);
  await execute.click();
  await expect(page.getByText('DDL 执行成功 · 3ms')).toBeVisible();
  expect(executeRequests).toEqual([script, ddl]);

  await editor.click();
  await editor.press('ControlOrMeta+a');
  await page.keyboard.insertText('select 1,2');
  await page.getByRole('button', { name: '格式化', exact: true }).click();
  await expect(editor.locator('.cm-line').nth(1)).toContainText('1,');
  expect(executeRequests).toEqual([script, ddl]);
});
