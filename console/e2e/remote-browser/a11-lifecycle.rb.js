import fs from 'node:fs';
import { spawn, execFileSync } from 'node:child_process';
import { test, expect } from '@playwright/test';
import {
  endWorkspaceSession,
  login,
  originHeaders,
  requireHarnessEnv,
  startWorkspaceSession,
  waitCanvasReady,
} from './helpers.js';

test.beforeEach(() => requireHarnessEnv());

function processRows() {
  const out = execFileSync('ps', ['-axo', 'pid=,pgid=,command='], { encoding: 'utf8' });
  return out.split('\n').map((line) => {
    const m = line.trim().match(/^(\d+)\s+(\d+)\s+(.*)$/);
    return m ? { pid: Number(m[1]), pgid: Number(m[2]), command: m[3] } : null;
  }).filter(Boolean);
}

function browserPgids(workDir) {
  return [...new Set(processRows()
    .filter((row) => row.command.includes(workDir))
    .map((row) => row.pgid))];
}

function rowsInPgids(pgids) {
  const wanted = new Set(pgids);
  return processRows().filter((row) => wanted.has(row.pgid));
}

function killPgids(pgids) {
  for (const pgid of pgids) {
    try { process.kill(-pgid, 'SIGKILL'); } catch (_) {}
  }
}

function restartWorker() {
  const bin = process.env.RB_E2E_WORKER_BIN;
  const config = process.env.RB_E2E_WORKER_CONFIG;
  const pidFile = process.env.RB_E2E_WORKER_PID_FILE;
  const logPath = process.env.RB_E2E_WORKER_LOG;
  const fd = fs.openSync(logPath, 'a');
  const child = spawn(bin, ['--config', config], { stdio: ['ignore', fd, fd] });
  fs.closeSync(fd);
  fs.writeFileSync(pidFile, `${child.pid}\n`);
  child.unref();
  return child.pid;
}

async function currentStatus(page) {
  const res = await page.request.get('/api/remote-browser/sessions/current?siteId=oa');
  return res.status();
}

test('A11: 活动会话阻止自更新、排空失败恢复准入，Worker 异常退出不遗留也不可认领', async ({ page }) => {
  test.setTimeout(65000);
  const root = process.env.RB_E2E_ROOT;
  const workDir = `${root}/browser-work`;
  const workerPid = Number(fs.readFileSync(process.env.RB_E2E_WORKER_PID_FILE, 'utf8').trim());
  let crashedPgids = [];
  let workerKilled = false;
  let restartedWorkerPid = null;

  try {
    await login(page);
    await startWorkspaceSession(page, 'oa');

    // 活动会话下自更新必须先返回 409；即使请求 body 本身不是有效升级包，
    // 也必须在远程浏览器排空检查处被拒绝，不能走到替换/重启路径。
    const activeUpdate = await page.request.post('/api/console/self-update', { headers: originHeaders(page) });
    expect(activeUpdate.status()).toBe(409);
    expect(await activeUpdate.text()).toContain('远程浏览器');

    // 结束会话后再次发起无效升级包：允许进入后续既有校验并失败（当前 macOS/无 multipart 均为 400），
    // 关键是 EndDrain 必须恢复准入，随后可以真实创建新会话。
    await endWorkspaceSession(page);
    const emptyUpdate = await page.request.post('/api/console/self-update', { headers: originHeaders(page) });
    expect(emptyUpdate.status()).toBe(400);
    expect(await emptyUpdate.text()).not.toContain('存在活动远程浏览器会话');
    await page.getByRole('button', { name: '启动新会话' }).click();
    await waitCanvasReady(page);

    // 硬杀 Worker，模拟管理面进程崩溃。Console 事件订阅必须最终关闭会话，
    // 旧 sessionId 不能跨 Worker 重启被认领。
    crashedPgids = browserPgids(workDir);
    expect(crashedPgids.length, 'expected live Chromium process group before worker crash').toBeGreaterThan(0);
    process.kill(workerPid, 'SIGKILL');
    workerKilled = true;
    await expect.poll(() => currentStatus(page), { timeout: 9000, intervals: [250, 500, 1000] }).toBe(204);

    // Chromium 私有控制管道随 Worker 消亡后，会话进程组不得成为孤儿残留。
    // 若该断言失败，先在 finally 中精确清理本测试进程组，避免污染后续测试。
    await expect.poll(() => rowsInPgids(crashedPgids).length, { timeout: 8000, intervals: [250, 500, 1000] }).toBe(0);

    // 重启 Worker 后新管理连接恢复；工作台只能启动新会话，不能恢复已消亡的旧会话。
    restartedWorkerPid = restartWorker();
    await expect.poll(async () => {
      const res = await page.request.get('/api/remote-browser/status');
      if (!res.ok()) return false;
      const oa = ((await res.json()).sites || []).find((s) => s.siteId === 'oa');
      return !!(oa && oa.connected);
    }, { timeout: 12000, intervals: [250, 500, 1000] }).toBe(true);
    // 传输层断开本身不会伪装成可恢复会话；用户显式重新探测后只看到新会话入口。
    await expect(page.getByRole('button', { name: '重新连接' })).toBeVisible();
    await page.getByRole('button', { name: '重新连接' }).click();
    await expect(page.getByRole('button', { name: '启动会话' })).toBeVisible({ timeout: 10000 });

    await page.getByRole('button', { name: '启动会话' }).click();
    await waitCanvasReady(page);
    await endWorkspaceSession(page);

    // Worker 启动清扫 + 正常结束后，workDir 不得遗留任何 ws_* 临时目录（A11）。
    const leftoverDirs = fs.readdirSync(workDir).filter((name) => name.startsWith('ws_'));
    expect(leftoverDirs, `unexpected leftover session dirs in ${workDir}: ${leftoverDirs.join(',')}`).toEqual([]);
  } finally {
    if (crashedPgids.length) killPgids(crashedPgids);
    if (workerKilled && !restartedWorkerPid) {
      restartedWorkerPid = restartWorker();
    }
  }
});
