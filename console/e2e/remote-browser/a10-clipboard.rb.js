import { test, expect } from '@playwright/test';
import {
  clickRemote,
  closeCurrentSessionApi,
  endWorkspaceSession,
  login,
  requireHarnessEnv,
  resetTelemetry,
  sendImeText,
  startWorkspaceSession,
  waitTelemetry,
} from './helpers.js';

test.use({ permissions: ['clipboard-read', 'clipboard-write'] });
test.beforeEach(() => requireHarnessEnv());

function observeClipboardControls(page) {
  const sent = [];
  page.on('websocket', (ws) => {
    if (!ws.url().includes('/api/remote-browser/')) return;
    ws.on('framesent', (frame) => {
      if (typeof frame.payload !== 'string') return;
      try {
        const msg = JSON.parse(frame.payload);
        if (msg && (msg.type === 'clipboardCopy' || msg.type === 'clipboardPaste')) sent.push(msg.type);
      } catch (_) {}
    });
  });
  return sent;
}

async function readLocalClipboard(page) {
  return page.evaluate(async () => {
    try { return await navigator.clipboard.readText(); } catch (_) { return ''; }
  });
}

test('M2.1/A10-clipboard: 按站点开关的复制粘贴只传用户触发纯文本且不后台同步', async ({ page }) => {
  test.setTimeout(35000);
  const sent = observeClipboardControls(page);
  try {
    await resetTelemetry(page);
    await login(page);
    await startWorkspaceSession(page, 'oacap');
    await waitTelemetry(page, 'page-loaded');

  // 在远端 textarea 用真实键盘路径输入并全选；复制结果必须经 Worker 固定探针
  // 回到本地剪贴板，而不是前端读取远端 DOM 或后台同步。
  await clickRemote(page, 56, 17);
  await sendImeText(page, '远程复制文本');
  await clickRemote(page, 56, 17);
  await page.keyboard.press('ControlOrMeta+A');
  await expect.poll(() => sent.filter((t) => t === 'clipboardCopy').length).toBe(0);
  await page.locator('button[title*="复制远端选区"]').click();
  await expect.poll(() => readLocalClipboard(page), { timeout: 5000 }).toBe('远程复制文本');
  expect(sent.filter((t) => t === 'clipboardCopy')).toHaveLength(1);

  // 快捷键路径也必须被工作台显式接管，而不是落入本地浏览器或后台同步。
  await clickRemote(page, 56, 17);
  await page.keyboard.press('ControlOrMeta+A');
  await page.keyboard.press('ControlOrMeta+C');
  await expect.poll(() => readLocalClipboard(page), { timeout: 5000 }).toBe('远程复制文本');
  expect(sent.filter((t) => t === 'clipboardCopy')).toHaveLength(2);

  // 粘贴只在用户主动按 Ctrl/⌘+V 后读取本地剪贴板并发送一次；远端 OA 服务端遥测确认真实焦点值。
  await page.evaluate(() => navigator.clipboard.writeText('粘贴甲子'));
  await clickRemote(page, 18, 16);
  await page.keyboard.press('ControlOrMeta+V');
  await waitTelemetry(page, 'name-input', (ev) => ev.value === '粘贴甲子', 4000);
  expect(sent.filter((t) => t === 'clipboardPaste')).toHaveLength(1);

  // 前端先在本地拒绝超限文本，且不会产生第二次后台 clipboardPaste 消息；
  // Console/Worker 的 16 KiB 硬边界由 Go 协议测试覆盖。
  await page.evaluate(() => navigator.clipboard.writeText('x'.repeat(16 * 1024 + 1)));
  await page.locator('button[title*="粘贴本地纯文本"]').click();
  await expect(page.getByText('粘贴内容超过 16 KiB 纯文本上限')).toBeVisible({ timeout: 3000 });
  await page.waitForTimeout(300);
  expect(sent.filter((t) => t === 'clipboardPaste')).toHaveLength(1);

  await endWorkspaceSession(page);
  } finally {
    await closeCurrentSessionApi(page, 'oacap').catch(() => {});
  }
});
