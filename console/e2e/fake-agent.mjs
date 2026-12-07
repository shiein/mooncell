// 极简假 Agent:供 E2E 让 Console 有「真实」能力清单与可控错误态。
// 校验与 E2E Console 配置一致的 token,覆盖 ping/capabilities/system/backups/deploy 几个端点。
import http from 'node:http';

const PORT = Number(process.env.FAKE_AGENT_PORT || 9111);
const json = (res, code, obj) => { res.writeHead(code, { 'content-type': 'application/json' }); res.end(JSON.stringify(obj)); };
const backupCounts = new Map([['e2e-refresh', 1]]);
let metricAppPID = 0;

const backupsOf = (id) => Array.from({ length: backupCounts.get(id) || 0 }, (_, i) => ({
  dir: `20260722_08000${i}.000000001`, version: i === 0 ? 'v-old' : 'v-new',
  time: 1784678400000 + i * 1000, size: 1024 + i,
}));

const srv = http.createServer(async (req, res) => {
  const { pathname: p, searchParams } = new URL(req.url, 'http://x');
  if (req.headers.authorization !== 'Bearer tok') return json(res, 401, { error: 'token 校验失败' });
  if (p === '/api/ping') return json(res, 200, { ok: true });
  if (p === '/api/capabilities') return json(res, 200, {
    capabilities: [
      { key: 'systemd', label: 'systemd', ok: true, ver: '255' },
      { key: 'pm2', label: 'pm2', ok: false, ver: '未检测到' },
      { key: 'java', label: 'Java', ok: false, ver: '未检测到' },
      { key: 'node', label: 'Node', ok: false, ver: '未检测到' },
      { key: 'python', label: 'Python', ok: true, ver: '3.12' },
      { key: 'nginx', label: 'nginx', ok: false, ver: '未检测到' },
      // 故意不含 tomcat:验证 UI 对「caps 已加载但缺该 key」的 fail-closed(置灰)处理。
    ],
  });
  if (p === '/api/system') return json(res, 200, { cpuPercent: 10, memPercent: 20, disk: { usedPercent: 30 } });
  if (p === '/api/precheck') return json(res, 200, { checks: [{ label: '目标目录可写', ok: true, detail: '/srv/apps' }] });
  if (p === '/api/apps/e2e-java-target/status') {
    if (searchParams.get('binPath') === '/old-area/app.jar') {
      return json(res, 400, { error: 'nohup 操作缺少合法 binPath' });
    }
    return json(res, 200, { active: false, state: 'stopped' });
  }
  if (p === '/api/apps/e2e-metrics-restart/status' || p === '/api/apps/e2e-metrics-restart/lifecycle') {
    if (req.method === 'POST') {
      const action = searchParams.get('action');
      if (action === 'stop') metricAppPID = 0;
      if (action === 'start') metricAppPID = 4321;
      if (action === 'restart') {
        if (metricAppPID === 5432) {
          metricAppPID = 0;
          return json(res, 500, { error: '模拟启动失败，原进程已停止' });
        }
        metricAppPID = 5432;
      }
    }
    return json(res, 200, {
      active: metricAppPID > 0, pid: String(metricAppPID),
      state: metricAppPID ? 'active' : 'stopped', cpu: metricAppPID ? '200.0%' : '—',
      cpuHost: metricAppPID ? '50.0%' : '', mem: metricAppPID ? '184 MB' : '—',
    });
  }
  if (req.method === 'POST' && p.endsWith('/start-java')) {
    const chunks = [];
    for await (const part of req) chunks.push(part);
    const cfg = JSON.parse(Buffer.concat(chunks).toString());
    if (cfg.binPath === '/home/java/e2e-gateway/gateway.jar') {
      return json(res, 409, { error: '找不到可用的 JAR 制品，请检查制品路径或先部署' });
    }
    return json(res, 404, { error: 'test fixture is missing' });
  }
  if (req.method === 'POST' && p.endsWith('/lifecycle')) {
    if (p === '/api/apps/e2e-legacy-start/lifecycle') {
      return json(res, 200, { active: false, state: 'stopped', pid: '' });
    }
    if (p === '/api/apps/e2e-app-lock/lifecycle') {
      const active = searchParams.get('action') === 'start';
      return json(res, 200, { active, state: active ? 'active' : 'stopped', pid: active ? '4321' : '' });
    }
  }
  if (req.method === 'DELETE' && p === '/api/apps/e2e-trash') return json(res, 200, { ok: true });
  if (p === '/api/apps/e2e-log-history/logs/stream') {
    res.writeHead(200, { 'content-type': 'text/event-stream' });
    res.end(`event: line\ndata: ${JSON.stringify({ ts: 1760000000000, level: 'info', text: '实时 fixture' })}\n\n`);
    return;
  }
  if (p === '/api/apps/e2e-log-history/logs/history/files') {
    return json(res, 200, { files: [
      { id: 'archive', name: 'app.log.1.gz', current: false, size: 100 },
      { id: 'current', name: 'app.log', current: true, size: 110 },
    ] });
  }
  if (p === '/api/apps/e2e-log-history/logs/history') {
    const snapshot = 'history-fixture';
    const row = { file: 'app.log', line: 3, text: 'ERROR history fixture', level: 'error', anchor: 'row-three' };
    if (searchParams.get('anchor') === row.anchor) {
      return json(res, 200, { snapshot, fileCount: 1, scanned: 3, items: [
        { file: row.file, line: 2, level: 'info', text: '上一行日志', target: false },
        { ...row, target: true, anchor: undefined },
        { file: row.file, line: 4, level: 'info', text: '下一行日志', target: false },
      ] });
    }
    if (searchParams.get('cursor') === 'page-two') {
      return json(res, 200, { snapshot, fileCount: 1, scanned: 1, items: [
        { file: row.file, line: 4, level: 'info', text: 'history fixture on page two' },
      ] });
    }
    return json(res, 200, { snapshot, fileCount: 1, scanned: 3, items: [row], next: 'page-two' });
  }
  // e2e-bak 故意 500 验证失败态；e2e-refresh 返回可变列表验证部署后的主动刷新。
  const backupMatch = p.match(/^\/api\/apps\/([^/]+)\/backups$/);
  if (backupMatch) {
    if (backupMatch[1] === 'e2e-bak') return json(res, 500, { error: 'fake backend error' });
    return json(res, 200, { backups: backupsOf(backupMatch[1]) });
  }
  // 部署流:消费完 body 后回 SSE done success
  if (/\/api\/apps\/.+\/deploy\/stream$/.test(p)) {
    const appId = p.split('/')[3];
    req.resume();
    req.on('end', () => {
      if (backupCounts.has(appId)) backupCounts.set(appId, (backupCounts.get(appId) || 0) + 1);
      res.writeHead(200, { 'content-type': 'text/event-stream' });
      if (appId === 'e2e-probe-flow') {
        const report = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
        const first = { name: '替换制品', ok: true, ts: 1760000000000 };
        const probe = { name: '健康检查', ok: true, ts: first.ts + 4000, logs: ['TCP 未通过，2s 后重试', 'TCP 通过(第 7 次)'] };
        report('step', first);
        report('step_progress', { name: probe.name, ts: first.ts + 2000, logs: [probe.logs[0]] });
        const timer = setTimeout(() => {
          report('step_progress', { name: probe.name, ts: probe.ts, logs: [probe.logs[1]] });
          report('step', probe);
          report('done', { result: 'success', version: 'v1', steps: [first, probe] });
          res.end();
        }, 2000);
        res.on('close', () => clearTimeout(timer));
        return;
      }
      if (appId === 'e2e-probe-rollback') {
        const report = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
        const step = { name: '回滚 · 还原备份', ok: true, ts: 1760000020000, logs: ['读取备份', '旧版本探活通过'] };
        report('step_progress', { name: step.name, ts: step.ts, logs: ['旧版本探活通过'] });
        report('step', step);
        report('done', { result: 'rolledback', version: 'v1', ts: step.ts, steps: [step] });
        res.end();
        return;
      }
      res.write('event: step\ndata: {"name":"替换制品","ok":true}\n\n');
      res.write('event: done\ndata: {"result":"success","version":"v1","steps":[{"name":"替换制品","ok":true}]}\n\n');
      res.end();
    });
    return;
  }
  json(res, 404, { error: 'not found' });
});
srv.listen(PORT, '127.0.0.1', () => console.log('[fake-agent] on', PORT));
