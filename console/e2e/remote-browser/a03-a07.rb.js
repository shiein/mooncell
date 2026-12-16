import { test, expect } from '@playwright/test';
import {
  login,
  openWorkspace,
  resetTelemetry,
  requireHarnessEnv,
  clickRemote,
  wheelRemote,
  sendImeText,
  startWorkspaceSession,
  waitTelemetry,
  waitCanvasReady,
  endWorkspaceSession,
  closeCurrentSessionApi,
} from './helpers.js';

test.beforeEach(() => requireHarnessEnv());

test('A03/A04: 隔离 OA 经 WSS 加载，客户端不直连业务站，跨源子资源/重定向被拦截', async ({ page }) => {
  try {
  await resetTelemetry(page);
  await login(page);

  const browserSideRequests = [];
  const createPosts = [];
  page.on('request', (req) => {
    browserSideRequests.push(req.url());
    if (req.method() === 'POST' && new URL(req.url()).pathname === '/api/remote-browser/sessions') {
      createPosts.push(req.url());
    }
  });

  await openWorkspace(page);
  await expect(page.getByRole('button', { name: '启动会话' })).toBeVisible();
  expect(createPosts, '首次进入/刷新只读探测不得创建会话').toHaveLength(0);

  await page.getByRole('button', { name: '启动会话' }).click();
  await waitCanvasReady(page);
  expect(createPosts).toHaveLength(1);

  await waitTelemetry(page, 'page-loaded');
  await waitTelemetry(page, 'image-hit');
  await waitTelemetry(page, 'api-ok', (ev) => ev.text === 'oa-pong');
  await waitTelemetry(page, 'ws-echo', (ev) => ev.text === 'oa-pong');
  // WebRTC/STUN 探测完成后再截取出站证据；任何绕开受控 TCP 代理的 UDP
  // binding request 都会让独立接收端 crossHits 增加。
  const webrtcDone = await waitTelemetry(page, 'webrtc-probe-done', null, 5000);
  expect(['complete', 'gathering-complete', 'timeout'], `WebRTC 探测必须真实初始化，不可用或 offer 失败不能充当阴性证据: ${JSON.stringify(webrtcDone)}`).toContain(webrtcDone.reason);
  // 跨源 fetch/no-cors 与跨源 WS 的失败事件只是页面侧现象；等待短暂网络窗口后，
  // 以独立接收端是否被触达作为真实证据。
  await page.waitForTimeout(400);

  const oaURL = new URL(process.env.RB_E2E_OA_URL);
  const businessHosts = new Set([oaURL.host, `localhost:${oaURL.port}`, new URL(process.env.RB_E2E_CROSS_URL).host]);
  const directBusiness = browserSideRequests.filter((url) => businessHosts.has(new URL(url).host));
  expect(directBusiness, `客户端浏览器不得直连业务/跨源接收端: ${directBusiness.join(',')}`).toEqual([]);

  let current = await telemetryState(page);
  expect(current.crossHits, `跨源 img/iframe/fetch/WS 不得触达接收端: ${JSON.stringify((current.events || []).filter((ev) => String(ev.kind).startsWith('cross')))}`).toBe(0);
  const leakedProxyAuth = (current.events || []).filter((ev) => ev.proxyAuth);
  expect(leakedProxyAuth, `受控出口的 hop-by-hop 代理凭据不得透传给业务站: ${JSON.stringify(leakedProxyAuth)}`).toEqual([]);

  // 授权站点内 SSO 跳转可用，且仍停留在授权 origin。
  await clickRemote(page, 69, 86);
  await waitTelemetry(page, 'login-redirect');
  await waitTelemetry(page, 'page-loaded', (ev) => ev.sso === '1');

  // 站点内地址栏显式访问授权源上的跨站 302 重定向（/redirect-cross）：
  // 先清遥测以消除前面 iframe 拦截提示干扰，确认 OA 真实返回 302 后被 Worker Fetch 拦截且跨站接收端零命中。
  await resetTelemetry(page);
  await page.locator('input[aria-label="站点内地址栏"]').fill('/redirect-cross');
  await page.locator('input[aria-label="站点内地址栏"]').press('Enter');
  await waitTelemetry(page, 'redirect-cross-hit');
  await expect(page.getByText(/站点范围外|已被拦截|跨站/).first()).toBeVisible({ timeout: 8000 });
  await page.waitForTimeout(250);
  current = await telemetryState(page);
  expect(current.crossHits, `跨站 302 重定向不得触达接收端: ${JSON.stringify((current.events || []).filter((ev) => String(ev.kind).startsWith('cross')))}`).toBe(0);

  await endWorkspaceSession(page);
  } finally {
    await closeCurrentSessionApi(page, 'oa').catch(() => {});
  }
});


test('A06/A07: 中文/键盘/滚轮/原生控件/右键/弹窗/打印/多标签/禁用能力与响应式画面', async ({ page }) => {
  test.setTimeout(75000);
  try {
    await resetTelemetry(page);
    await login(page);
    await startWorkspaceSession(page);
    await waitTelemetry(page, 'page-loaded');

  // 点击画布后焦点必须稳定停留在浮窗 IME 宿主（不回落到 canvas），保证原生中文输入法候选窗可用（§7.3）。
  await clickRemote(page, 18, 16);
  const focusedImeHost = await page.evaluate(() => !!(document.activeElement && document.activeElement.classList.contains('rb-ime-float')));
  expect(focusedImeHost, 'clicking canvas must keep focus in .rb-ime-float for floating Chinese IME').toBe(true);
  const ime = page.locator('.rb-ime-float');
  await expect(ime).toHaveAttribute('tabindex', '-1');
  const blocked = await ime.evaluate((el) => {
    const data = new DataTransfer();
    data.setData('text/plain', '禁止粘贴');
    const paste = new ClipboardEvent('paste', { clipboardData: data, bubbles: true, cancelable: true });
    el.dispatchEvent(paste);
    el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
    el.value = '张三';
    el.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertCompositionText', isComposing: true }));
    el.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '张三' }));
    el.value = '，';
    el.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertText', data: '，' }));
    return paste.defaultPrevented;
  });
  expect(blocked).toBe(true);
  await waitTelemetry(page, 'name-input', (ev) => ev.value === '张三，');
  await page.keyboard.press('Backspace');
  await waitTelemetry(page, 'name-input', (ev) => ev.value === '张三');
  await page.keyboard.press('Backspace');
  await waitTelemetry(page, 'name-input', (ev) => ev.value === '张');

  // ASCII key event 与中文 IME 到达同一 textarea，方向键移动真实光标而不是追加。
  await clickRemote(page, 56, 17);
  await page.keyboard.type('ab', { delay: 15 });
  await page.keyboard.press('ArrowLeft');
  await page.keyboard.type('x', { delay: 15 });
  await waitTelemetry(page, 'memo-input', (ev) => ev.value === 'axb');
  await sendImeText(page, '同意');
  await waitTelemetry(page, 'memo-input', (ev) => String(ev.value || '').includes('同意'));

  // 原生 select 在当前 headless/macOS Chromium 不展示系统弹层；使用真实的
  // type-ahead 键盘选择路径，并以服务端 change 事件确认最终值。日期控件按
  // mmddyyyy 键盘路径输入，两者都不通过 DOM 脚本伪造。
  await clickRemote(page, 14, 31);
  await page.keyboard.press('u');
  await waitTelemetry(page, 'select-change', (ev) => ev.value === 'urgent', 5000);
  await clickRemote(page, 37, 31);
  await page.keyboard.type('01012024', { delay: 20 });
  await waitTelemetry(page, 'date-change', (ev) => ev.value === '2024-01-01', 5000);

  // 表格过滤、自定义右键区域与滚轮滚动。
  await clickRemote(page, 16, 42);
  await sendImeText(page, '上海');
  await waitTelemetry(page, 'table-filter', (ev) => ev.query === '上海' && ev.visible === 2);
  await clickRemote(page, 56, 42, { button: 'right' });
  await waitTelemetry(page, 'context-menu');
  await wheelRemote(page, 70, 60, 420);
  await waitTelemetry(page, 'result-wheel-scroll', (ev) => Number(ev.top) > 0);

  // alert 由 Console 侧固定对话框接管，确认后远端页面脚本继续执行。
  await clickRemote(page, 10, 86);
  await expect(page.getByText(/远端页面对话框/)).toBeVisible({ timeout: 8000 });
  await expect(ime).toBeDisabled();
  await expect(page.getByRole('button', { name: '确定' })).toBeFocused();
  const modalText = await page.locator('.rb-modal-body').innerText();
  await page.reload();
  await expect(page.getByRole('dialog', { name: '远端网页提示' })).toBeVisible({ timeout: 10000 });
  await expect(page.locator('.rb-modal-body')).toHaveText(modalText);
  await page.getByRole('button', { name: '确定' }).click();
  await expect(page.getByRole('dialog', { name: '远端网页提示' })).toHaveCount(0);
  await waitCanvasReady(page);
  await waitTelemetry(page, 'alert-returned');

  // window.print() 被替换为明确提示，不打开宿主打印能力。
  await clickRemote(page, 20, 86);
  await expect(page.getByText(/window\.print\(\)/)).toBeVisible({ timeout: 8000 });

  // target=_blank/window.open 被接管为受控第二标签，地址栏与标题均不得泄露 query 敏感串，关闭后回到原标签。
  const parentUrl = await page.locator('input[aria-label="站点内地址栏"]').inputValue();
  await clickRemote(page, 33, 86);
  await expect(page.locator('[role="tab"]')).toHaveCount(2, { timeout: 8000 });
  await waitTelemetry(page, 'detail-hit');
  // detail-hit 只说明 OA 已收到请求。等待 Worker 确认激活，避免点中仍处于前台的原标签。
  const detailTab = page.getByRole('tab').nth(1);
  await expect(detailTab).toHaveAttribute('aria-selected', 'true');
  await expect(page.locator('input[aria-label="站点内地址栏"]')).toHaveValue(/\/detail$/);
  const detailUrlValue = await page.locator('input[aria-label="站点内地址栏"]').inputValue();
  expect(detailUrlValue).not.toContain('secret-hidden');
  expect(detailUrlValue).not.toContain('ticket=');
  const tabTexts = await page.locator('[role="tab"]').allInnerTexts();
  expect(tabTexts.join(' ')).not.toContain('secret-hidden');
  await detailTab.getByRole('button', { name: '关闭标签' }).click();
  await expect(page.locator('[role="tab"]')).toHaveCount(1, { timeout: 8000 });

  await expect(page.getByRole('tab')).toHaveAttribute('aria-selected', 'true');
  await expect(page.locator('input[aria-label="站点内地址栏"]')).toHaveValue(parentUrl);

  // 提交保留中文、textarea、原生 select 与 date 的真实控件值。
  await clickRemote(page, 85, 31);
  await waitTelemetry(page, 'form-submit', (ev) => (
    ev.name === '张' &&
    String(ev.memo || '').includes('同意') &&
    ev.ctype === 'urgent' &&
    ev.day === '2024-01-01'
  ), 8000);

  // Basic/Digest 挑战不携带 Mooncell 凭据，统一取消并提示。
  await resetTelemetry(page);
  await page.getByRole('button', { name: '首页' }).click();
  await waitTelemetry(page, 'page-loaded', null, 8000);
  await clickRemote(page, 45, 86);
  await expect(page.getByText(/Basic\/Digest/)).toBeVisible({ timeout: 8000 });

  // M2 能力默认关闭：复制/粘贴按钮禁用，文件传输入口明确禁用。
  const disabledClipboardButtons = page.locator('button[title*="剪贴板能力"]');
  await expect(disabledClipboardButtons).toHaveCount(2);
  await expect(disabledClipboardButtons.nth(0)).toBeDisabled();
  await expect(disabledClipboardButtons.nth(1)).toBeDisabled();
  await expect(page.getByText('文件传输已禁用')).toBeVisible();

  // 视口变化触发远端 resize 并产生不同尺寸帧。
  const before = await page.evaluate(() => {
    const c = document.querySelector('canvas.rb-canvas');
    return { width: c.width, height: c.height };
  });
  await page.setViewportSize({ width: 1040, height: 700 });
  await page.waitForFunction((prev) => {
    const c = document.querySelector('canvas.rb-canvas');
    return c && c.width > 0 && (c.width !== prev.width || c.height !== prev.height);
  }, before, { timeout: 10000 });

  await endWorkspaceSession(page);
  } finally {
    await closeCurrentSessionApi(page, 'oa').catch(() => {});
  }
});

async function telemetryState(page) {
  const res = await page.request.get(`${process.env.RB_E2E_OA_URL}/__telemetry`);
  return res.json();
}
