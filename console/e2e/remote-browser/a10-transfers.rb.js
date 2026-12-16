import crypto from 'node:crypto';
import fs from 'node:fs';
import { test, expect } from '@playwright/test';
import {
  ADMIN,
  MAIN_URL,
  clickRemote,
  closeCurrentSessionApi,
  endWorkspaceSession,
  login,
  originHeaders,
  requireHarnessEnv,
  resetTelemetry,
  startWorkspaceSession,
  telemetry,
  waitTelemetry,
  waitCanvasReady,
} from './helpers.js';

test.beforeEach(() => requireHarnessEnv());

async function navigateInWorkspace(page, path) {
  const urlBar = page.locator('input[aria-label="站点内地址栏"]');
  await urlBar.fill(path);
  await urlBar.press('Enter');
}

test('M2.2/A10-transfers: 关闭能力默认阻断；开启后单文件上传/下载哈希一致、中文文件名、大文件、取消与跨登录隔离', async ({ page, browser }) => {
  test.setTimeout(60000);
  const root = process.env.RB_E2E_ROOT;
  let otherContext = null;

  try {
    // 1. oa 站点默认禁用上传/下载：文件选择框被拦截，不弹选择器；接口直接返回 403 CAPABILITY_DISABLED。
    await resetTelemetry(page);
    await login(page);
    await startWorkspaceSession(page, 'oa');
    await waitTelemetry(page, 'page-loaded');

    const oaCur = await page.request.get('/api/remote-browser/sessions/current?siteId=oa');
    expect(oaCur.ok()).toBeTruthy();
    const oaSession = await oaCur.json();

    const disUp = await page.request.post(`/api/remote-browser/sessions/${encodeURIComponent(oaSession.sessionId)}/uploads/chs_fake`, {
      headers: originHeaders(page),
      multipart: { file: { name: 'a.txt', mimeType: 'text/plain', buffer: Buffer.from('hello') } },
    });
    expect(disUp.status()).toBe(403);
    expect(await disUp.text()).toContain('CAPABILITY_DISABLED');

    const disDl = await page.request.get(`/api/remote-browser/sessions/${encodeURIComponent(oaSession.sessionId)}/downloads/trf_fake`);
    expect(disDl.status()).toBe(403);
    expect(await disDl.text()).toContain('CAPABILITY_DISABLED');

    await navigateInWorkspace(page, '/transfers');
    await waitTelemetry(page, 'transfers-loaded');
    await clickRemote(page, 18, 16);
    await expect(page.getByText(/未开启受控文件上传/)).toBeVisible({ timeout: 6000 });
    await expect(page.getByRole('dialog', { name: '受控单文件上传' })).toHaveCount(0);
    await endWorkspaceSession(page);

    // 2. oacap 站点开启上传/下载（兼容旧配置 max_file_mib = 1）：完整双向哈希一致 + 中文文件名 + 大文件 + 取消 + 跨登录拒绝。
    await resetTelemetry(page);
    await startWorkspaceSession(page, 'oacap');
    await waitTelemetry(page, 'page-loaded');
    await navigateInWorkspace(page, '/transfers');
    await waitTelemetry(page, 'transfers-loaded');

    const capCur = await page.request.get('/api/remote-browser/sessions/current?siteId=oacap');
    expect(capCur.ok()).toBeTruthy();
    const capSession = await capCur.json();

    // 2a. 单文件受控上传（中文文件名 + SHA-256 双向核对）。
    const uploadBytes = Buffer.from('Mooncell 受控单文件上传测试数据-甲子2026\n'.repeat(3000), 'utf8');
    const wantUploadHash = crypto.createHash('sha256').update(uploadBytes).digest('hex');

    await clickRemote(page, 18, 16);
    const chooserModal = page.getByRole('dialog', { name: '受控单文件上传' });
    await expect(chooserModal).toBeVisible({ timeout: 6000 });
    const [fileChooser] = await Promise.all([
      page.waitForEvent('filechooser'),
      chooserModal.getByRole('button', { name: '选择本地文件' }).click(),
    ]);
    await fileChooser.setFiles({
      name: '审批附件-端到端.txt',
      mimeType: 'text/plain',
      buffer: uploadBytes,
    });
    await expect(page.locator('.rb-transfer-drawer').getByText('已交给网页', { exact: true })).toBeVisible({ timeout: 10000 });
    await waitTelemetry(page, 'upload-received', (ev) => (
      ev.name === '审批附件-端到端.txt' &&
      ev.size === uploadBytes.length &&
      ev.sha256 === wantUploadHash
    ), 8000);

    // 2b. 超过原来 20 MiB 默认值的文件经 HTTPS 交付，核对摘要。
    await clickRemote(page, 18, 16);
    await expect(chooserModal).toBeVisible({ timeout: 6000 });
    const [bigChooser] = await Promise.all([
      page.waitForEvent('filechooser'),
      chooserModal.getByRole('button', { name: '选择本地文件' }).click(),
    ]);
    const bigBytes = Buffer.alloc(21 * 1024 * 1024 + 7, 0x41);
    await bigChooser.setFiles({
      name: '大文件.bin',
      mimeType: 'application/octet-stream',
      buffer: bigBytes,
    });
    const hash = crypto.createHash('sha256').update(bigBytes).digest('hex');
    await waitTelemetry(page, 'upload-received', (ev) => (
      ev.name === '大文件.bin' && ev.size === bigBytes.length && ev.sha256 === hash
    ), 20000);

    // 2c. 正常下载：完成态可保存，附件头/防缓存/防嗅探/UTF-8 中文名与 SHA-256 全部一致。
    await clickRemote(page, 18, 32);
    const saveLink = page.locator('.rb-transfer-drawer a', { hasText: '保存到本地' }).first();
    await expect(saveLink).toBeVisible({ timeout: 10000 });
    await expect(page.locator('.rb-transfer-drawer').getByText('审批回执-端到端.bin')).toBeVisible();
    const downloadHref = await saveLink.getAttribute('href');
    expect(downloadHref).toContain(`/api/remote-browser/sessions/${capSession.sessionId}/downloads/`);

    await page.reload();
    await waitCanvasReady(page);
    await expect(page.locator('.rb-transfer-drawer')).toHaveCount(0);
    await page.getByRole('button', { name: /^文件传输 \(/ }).click();
    await expect(saveLink).toHaveAttribute('href', downloadHref);
    await expect(page.locator('.rb-transfer-row', { hasText: '大文件.bin' })).toHaveCount(1);
    const dlRes = await page.request.get(await saveLink.getAttribute('href'));
    expect(dlRes.status()).toBe(200);
    const cd = dlRes.headers()['content-disposition'] || '';
    expect(cd).toContain('attachment;');
    expect(cd).toContain("filename*=UTF-8''");
    expect(cd).toContain(encodeURIComponent('审批回执-端到端.bin'));
    expect(dlRes.headers()['cache-control']).toBe('no-store');
    expect(dlRes.headers()['x-content-type-options']).toBe('nosniff');
    const dlBuf = await dlRes.body();
    const gotDlHash = crypto.createHash('sha256').update(dlBuf).digest('hex');
    const tel = await telemetry(page);
    expect(gotDlHash).toBe(tel.reportSha256);

    // 2d. 跨登录隔离：同账号另一个独立登录会话请求同一 download URL 必须 404。
    otherContext = await browser.newContext({ baseURL: MAIN_URL, ignoreHTTPSErrors: true });
    const otherPage = await otherContext.newPage();
    await login(otherPage, ADMIN);
    const crossDl = await otherPage.request.get(downloadHref);
    expect(crossDl.status()).toBe(404);
    await otherContext.close();
    otherContext = null;

    // 2e. 慢速下载中途取消：状态转为已取消。
    await clickRemote(page, 18, 48);
    const slowRow = page.locator('.rb-transfer-row', { hasText: 'slow-stream.bin' });
    await expect(slowRow).toBeVisible({ timeout: 8000 });
    await expect(slowRow.getByText('远端下载中', { exact: true })).toBeVisible({ timeout: 5000 });
    await slowRow.getByRole('button', { name: '取消' }).click();
    await expect(slowRow.getByText('已取消', { exact: true })).toBeVisible({ timeout: 8000 });

    await page.reload();
    await waitCanvasReady(page);
    await expect(page.locator('.rb-transfer-drawer')).toHaveCount(0);
    await page.getByRole('button', { name: /^文件传输 \(/ }).click();
    await expect(slowRow.getByText('已取消', { exact: true })).toBeVisible();
    await expect(slowRow.getByRole('link')).toHaveCount(0);
    await expect(saveLink).toHaveAttribute('href', downloadHref);

    // 2f. 大于旧配置值的下载仍可保存。
    await clickRemote(page, 18, 64);
    const bigRow = page.locator('.rb-transfer-row', { hasText: 'oversize.bin' });
    await expect(bigRow).toBeVisible({ timeout: 8000 });
    const bigLink = bigRow.getByRole('link', { name: '保存到本地' });
    await expect(bigLink).toBeVisible({ timeout: 10000 });
    const bigDownload = await page.request.get(await bigLink.getAttribute('href'));
    expect(bigDownload.status()).toBe(200);
    expect((await bigDownload.body()).equals(Buffer.alloc(21 * 1024 * 1024 + 13, 0x42))).toBeTruthy();

    await bigRow.getByRole('button', { name: '移除暂存文件' }).click();
    await page.getByRole('dialog').getByRole('button', { name: '移除', exact: true }).click();
    await expect(bigRow).toContainText('已移除暂存文件');
    await page.reload();
    await waitCanvasReady(page);
    await page.getByRole('button', { name: /^文件传输 \(/ }).click();
    await expect(bigRow).toContainText('已移除暂存文件');
    await expect(bigRow.getByRole('link')).toHaveCount(0);
    await endWorkspaceSession(page);
    await expect(page.locator('.rb-transfer-drawer')).toHaveCount(0);
    await page.getByRole('button', { name: '启动新会话' }).click();
    await waitCanvasReady(page);
    await page.getByRole('button', { name: '文件传输', exact: true }).click();
    await expect(page.getByText('暂无文件传输记录')).toBeVisible();
    await endWorkspaceSession(page);

    // 结束后校验 browser-work-cap 零残留暂存目录。
    const capWorkDir = `${root}/browser-work-cap`;
    const leftover = fs.readdirSync(capWorkDir).filter((name) => name.startsWith('ws_'));
    expect(leftover, `unexpected leftover transfer dirs in ${capWorkDir}: ${leftover.join(',')}`).toEqual([]);
  } finally {
    if (otherContext) await otherContext.close().catch(() => {});
    await closeCurrentSessionApi(page, 'oa').catch(() => {});
    await closeCurrentSessionApi(page, 'oacap').catch(() => {});
  }
});
