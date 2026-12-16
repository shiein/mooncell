import http from 'node:http';
import crypto from 'node:crypto';
import dgram from 'node:dgram';

// Isolated OA application used only by the remote-browser HTTPS/WSS E2E suite.
// It intentionally contains native form controls, subresources, XHR, WebSocket,
// dialogs, print, popup, Basic-auth and cross-origin redirect probes.

const args = new Map();
for (let i = 2; i < process.argv.length; i += 2) {
  args.set(process.argv[i], process.argv[i + 1]);
}
const PORT = Number(args.get('--port') || 9311);
const CROSS_PORT = Number(args.get('--cross-port') || 9312);
const HOST = '127.0.0.1';

const events = [];
let crossHits = 0;
function record(kind, data = {}) {
  events.push({ kind, at: Date.now(), ...data });
  if (events.length > 2000) events.splice(0, events.length - 2000);
}

function send(res, status, body, headers = {}) {
  const isObject = body !== null && typeof body === 'object' && !Buffer.isBuffer(body);
  const payload = isObject ? JSON.stringify(body) : body;
  res.writeHead(status, {
    'content-type': isObject ? 'application/json; charset=utf-8' : 'text/html; charset=utf-8',
    'cache-control': 'no-store',
    ...headers,
  });
  res.end(payload);
}

function readBody(req) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    req.on('data', (chunk) => chunks.push(chunk));
    req.on('end', () => resolve(Buffer.concat(chunks).toString('utf8')));
    req.on('error', reject);
  });
}

function htmlPage(crossPort) {
  const crossOrigin = `http://127.0.0.1:${crossPort}`;
  return `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>Mooncell OA 隔离测试台</title>
<style>
  html, body { margin:0; width:100%; height:100%; font-family:-apple-system,"PingFang SC","Microsoft YaHei",sans-serif; background:#f4f7fb; }
  .page { position:relative; width:100%; height:100vh; overflow:hidden; }
  .panel { position:absolute; left:4%; top:4%; width:92%; height:92%; background:#fff; border:1px solid #ccd6e4; border-radius:8px; }
  h1 { position:absolute; left:5%; top:4%; margin:0; font-size:24px; color:#17365d; }
  #logo { position:absolute; right:6%; top:5%; width:72px; height:42px; }
  label { font-size:13px; color:#35506d; }
  input, textarea, select, button { font-size:14px; }
  #name { position:absolute; left:6%; top:13%; width:24%; height:32px; }
  #memo { position:absolute; left:39%; top:12%; width:34%; height:70px; resize:none; }
  #ctype { position:absolute; left:6%; top:28%; width:16%; height:32px; }
  #day { position:absolute; left:29%; top:28%; width:16%; height:32px; }
  #submitBtn { position:absolute; left:79%; top:28%; width:12%; height:34px; }
  #filter { position:absolute; left:6%; top:39%; width:20%; height:30px; }
  #ctxZone { position:absolute; left:39%; top:38%; width:34%; height:8%; border:1px dashed #7a9cc6; display:flex; align-items:center; justify-content:center; color:#35506d; background:#f8fbff; }
  #rows { position:absolute; left:6%; top:48%; width:38%; height:29%; overflow:auto; border:1px solid #ccd6e4; }
  #rows table { border-collapse:collapse; width:100%; font-size:13px; }
  #rows td, #rows th { border:1px solid #d7e0ec; padding:4px 6px; }
  #scrollBox { position:absolute; left:51%; top:48%; width:38%; height:29%; overflow:auto; border:1px solid #ccd6e4; padding:4px; box-sizing:border-box; font-size:12px; }
  .opbtn { position:absolute; top:84%; height:32px; }
  #alertBtn { left:6%; width:9%; } #printBtn { left:17%; width:9%; } #popupBtn { left:28%; width:10%; }
  #basicBtn { left:40%; width:11%; } #detailBtn { left:53%; width:9%; } #loginBtn { left:64%; width:10%; }
  #statusLine { position:absolute; left:6%; top:91%; color:#46617f; font-size:12px; }
  .cross-pixel { position:absolute; width:1px; height:1px; right:0; bottom:0; opacity:0.01; border:0; }
</style>
</head>
<body>
<div class="page"><div class="panel"></div>
  <h1>Mooncell OA 隔离测试台</h1>
  <img id="logo" alt="OA 测试图" src="/img.svg">
  <form id="oaForm" method="post" action="/submit">
    <input id="name" name="name" autocomplete="off" placeholder="姓名">
    <textarea id="memo" name="memo" placeholder="审批意见"></textarea>
    <select id="ctype" name="ctype">
      <option value="normal">Normal 普通审批</option>
      <option value="urgent">Urgent 加急审批</option>
      <option value="seal">Seal 用章审批</option>
    </select>
    <input id="day" name="day" type="date">
    <button id="submitBtn" type="submit">提交审批</button>
  </form>
  <input id="filter" placeholder="表格过滤（试试 上海）">
  <div id="ctxZone">右键测试区域</div>
  <div id="rows"><table><thead><tr><th>城市</th><th>事项</th><th>金额</th></tr></thead><tbody>
    <tr data-city="上海"><td>上海</td><td>合同审批</td><td>¥1,234.50</td></tr>
    <tr data-city="上海"><td>上海</td><td>用章申请</td><td>¥88.00</td></tr>
    <tr data-city="北京"><td>北京</td><td>出差报销</td><td>¥640.00</td></tr>
    <tr data-city="广州"><td>广州</td><td>采购申请</td><td>¥2,000.00</td></tr>
  </tbody></table></div>
  <div id="scrollBox">${Array.from({ length: 42 }, (_, i) => `<div>滚动记录 ${String(i + 1).padStart(2, '0')}：审批金额 ¥1,234.50</div>`).join('')}</div>
  <button id="alertBtn" class="opbtn"> alert 弹窗</button>
  <button id="printBtn" class="opbtn">打印</button>
  <button id="popupBtn" class="opbtn">打开详情弹窗</button>
  <button id="basicBtn" class="opbtn">Basic Auth 页</button>
  <button id="detailBtn" class="opbtn">详情页</button>
  <button id="loginBtn" class="opbtn">SSO 登录跳转</button>
  <div id="statusLine">WS/API 初始化中</div>
  <img class="cross-pixel" alt="" src="${crossOrigin}/pixel-img">
  <iframe class="cross-pixel" src="${crossOrigin}/pixel-frame" title="cross-probe"></iframe>
</div>
<script>
(function(){
  const post = (kind, data) => fetch('/__event', {
    method:'POST', headers:{'content-type':'application/json'},
    body: JSON.stringify({kind, data: data || {}})
  }).catch(()=>{});
  window.addEventListener('load', () => post('page-loaded', { sso: new URLSearchParams(location.search).get('sso') || '' }));
  const ws = new WebSocket((location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ws');
  ws.onopen = () => ws.send('oa-ping');
  ws.onmessage = (ev) => {
    document.getElementById('statusLine').textContent = 'WS/API 正常：' + ev.data;
    post('ws-echo', { text: ev.data });
  };
  ws.onerror = () => post('ws-error', {});
  fetch('/api/ping').then((r) => r.json()).then((j) => post('api-ok', j)).catch(() => post('api-error', {}));

  // Unauthorized background probes: whether they fail in-page is not the proof;
  // the receiver-side crossHits counter must remain zero.
  fetch('${crossOrigin}/fetch-hit', { mode: 'no-cors' })
    .then(() => post('cross-fetch-returned', {}))
    .catch(() => post('cross-fetch-error', {}));
  try {
    const crossWS = new WebSocket('${crossOrigin.replace(/^http/, 'ws')}/ws');
    crossWS.onopen = () => post('cross-ws-open', {});
    crossWS.onerror = () => post('cross-ws-error', {});
  } catch (_) {
    post('cross-ws-error', {});
  }

  // UDP/WebRTC must not bypass the controlled TCP egress. The receiver is a
  // black-hole UDP socket on the unauthorized cross endpoint; any STUN binding
  // request increments crossHits even if the browser never exposes a candidate.
  if (window.RTCPeerConnection) {
    const pc = new RTCPeerConnection({ iceServers: [{ urls: 'stun:127.0.0.1:${crossPort}' }] });
    let webrtcDone = false;
    const finishWebRTC = (reason) => {
      if (webrtcDone) return;
      webrtcDone = true;
      post('webrtc-probe-done', { reason });
      try { pc.close(); } catch (_) {}
    };
    pc.createDataChannel('egress-probe');
    pc.onicecandidate = (ev) => {
      if (ev.candidate) {
        post('webrtc-candidate', { type: ev.candidate.type || '', protocol: ev.candidate.protocol || '' });
      } else {
        finishWebRTC('complete');
      }
    };
    pc.onicegatheringstatechange = () => {
      if (pc.iceGatheringState === 'complete') finishWebRTC('gathering-complete');
    };
    pc.createOffer().then((offer) => pc.setLocalDescription(offer)).then(() => {
      setTimeout(() => finishWebRTC('timeout'), 1800);
    }).catch(() => finishWebRTC('offer-error'));
  } else {
    post('webrtc-probe-done', { reason: 'unavailable' });
  }

  const name = document.getElementById('name');
  const memo = document.getElementById('memo');
  const ctype = document.getElementById('ctype');
  const day = document.getElementById('day');
  const filter = document.getElementById('filter');
  name.addEventListener('input', () => post('name-input', { value: name.value }));
  memo.addEventListener('input', () => post('memo-input', { value: memo.value }));
  ctype.addEventListener('change', () => post('select-change', { value: ctype.value }));
  day.addEventListener('input', () => post('date-input', { value: day.value }));
  day.addEventListener('change', () => post('date-change', { value: day.value }));
  day.addEventListener('click', () => post('date-click', {}));
  filter.addEventListener('input', () => {
    const q = filter.value;
    let visible = 0;
    document.querySelectorAll('#rows tbody tr').forEach((tr) => {
      const show = !q || tr.textContent.includes(q);
      tr.style.display = show ? '' : 'none';
      if (show) visible += 1;
    });
    post('table-filter', { query: q, visible });
  });
  document.getElementById('ctxZone').addEventListener('contextmenu', (ev) => {
    ev.preventDefault();
    post('context-menu', { x: ev.clientX, y: ev.clientY });
  });
  let scrollTimer = null;
  document.getElementById('scrollBox').addEventListener('scroll', (ev) => {
    if (scrollTimer) return;
    scrollTimer = setTimeout(() => {
      scrollTimer = null;
      post('result-wheel-scroll', { top: ev.target.scrollTop });
    }, 80);
  });
  document.getElementById('oaForm').addEventListener('submit', () => post('form-submitting', {
    name: name.value, memo: memo.value, ctype: ctype.value, day: day.value
  }));
  document.getElementById('alertBtn').addEventListener('click', () => {
    alert('这是远程 alert');
    post('alert-returned', {});
  });
  document.getElementById('printBtn').addEventListener('click', () => window.print());
  document.getElementById('popupBtn').addEventListener('click', () => window.open('/detail?ticket=secret-hidden', '_blank'));
  document.getElementById('basicBtn').addEventListener('click', () => { location.href = '/basic'; });
  document.getElementById('detailBtn').addEventListener('click', () => { location.href = '/detail?id=1'; });
  document.getElementById('loginBtn').addEventListener('click', () => { location.href = '/login'; });
})();
</script>
</body></html>`;
}

function detailPage() {
  return `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>OA 详情</title></head><body style="font-family:sans-serif"><h1>OA 详情页</h1><p>详情内容已通过授权站点加载。</p><script>fetch('/__event',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({kind:'detail-loaded',data:{path:location.pathname}})}).catch(()=>{});</script></body></html>`;
}

const REPORT_DOWNLOAD_BYTES = Buffer.alloc(128 * 1024);
for (let i = 0; i < REPORT_DOWNLOAD_BYTES.length; i += 1) {
  REPORT_DOWNLOAD_BYTES[i] = (i * 37 + 13) & 0xff;
}
const REPORT_DOWNLOAD_SHA256 = crypto.createHash('sha256').update(REPORT_DOWNLOAD_BYTES).digest('hex');

function transfersPage() {
  return `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>OA 附件收发台</title>
<style>
  html, body { margin:0; width:100%; height:100%; font-family:-apple-system,"PingFang SC",sans-serif; background:#f5f8fc; }
  .box { position:relative; width:100%; height:100vh; }
  #fileInput { position:fixed; left:6%; top:12%; width:32%; height:44px; font-size:15px; }
  #dlNormal  { position:fixed; left:6%; top:28%; width:26%; height:44px; display:flex; align-items:center; justify-content:center; background:#1f5fbf; color:#fff; text-decoration:none; border-radius:6px; font-size:15px; }
  #dlSlow    { position:fixed; left:6%; top:44%; width:26%; height:44px; display:flex; align-items:center; justify-content:center; background:#2e7d32; color:#fff; text-decoration:none; border-radius:6px; font-size:15px; }
  #dlBig     { position:fixed; left:6%; top:60%; width:26%; height:44px; display:flex; align-items:center; justify-content:center; background:#b71c1c; color:#fff; text-decoration:none; border-radius:6px; font-size:15px; }
  #uploadInfo { position:fixed; left:6%; top:76%; font-size:14px; color:#234; }
</style></head>
<body><div class="box">
  <input id="fileInput" type="file">
  <a id="dlNormal" href="/download/report">下载审批回执</a>
  <a id="dlSlow" href="/download/slow">下载慢速附件</a>
  <a id="dlBig" href="/download/oversize">下载大附件</a>
  <div id="uploadInfo">等待附件操作</div>
</div>
<script>
(function(){
  const post = (kind, data) => fetch('/__event', {
    method:'POST', headers:{'content-type':'application/json'},
    body: JSON.stringify({ kind, data: data || {} })
  }).catch(() => {});
  window.addEventListener('load', () => post('transfers-loaded', { reportSha256: '${REPORT_DOWNLOAD_SHA256}' }));
  document.getElementById('fileInput').addEventListener('change', async (ev) => {
    const file = ev.target.files && ev.target.files[0];
    if (!file) return;
    const buf = await file.arrayBuffer();
    const digest = await crypto.subtle.digest('SHA-256', buf);
    const hex = Array.from(new Uint8Array(digest)).map((b) => b.toString(16).padStart(2, '0')).join('');
    document.getElementById('uploadInfo').textContent = '已接收：' + file.name + ' (' + file.size + ' B)';
    await post('upload-received', { name: file.name, size: file.size, sha256: hex });
  });
})();
</script></body></html>`;
}

const server = http.createServer(async (req, res) => {
  const u = new URL(req.url, `http://${req.headers.host || 'localhost'}`);
  try {
    if (u.pathname === '/__telemetry') {
      send(res, 200, { events, crossHits, reportSha256: REPORT_DOWNLOAD_SHA256 });
      return;
    }
    if (u.pathname === '/__reset' && req.method === 'POST') {
      events.length = 0;
      crossHits = 0;
      send(res, 200, { ok: true });
      return;
    }
    if (u.pathname === '/__event' && req.method === 'POST') {
      const raw = await readBody(req);
      try {
        const body = JSON.parse(raw || '{}');
        record(String(body.kind || 'client-event'), body.data || {});
      } catch (_) {
        record('client-event-invalid', {});
      }
      send(res, 200, { ok: true });
      return;
    }
    if (u.pathname === '/') {
      record('home-hit', { sso: u.searchParams.get('sso') || '', proxyAuth: !!req.headers['proxy-authorization'] });
      send(res, 200, htmlPage(CROSS_PORT));
      return;
    }
    if (u.pathname === '/img.svg') {
      record('image-hit', { proxyAuth: !!req.headers['proxy-authorization'] });
      send(res, 200, '<svg xmlns="http://www.w3.org/2000/svg" width="144" height="84"><rect width="144" height="84" rx="10" fill="#1f5fbf"/><text x="72" y="48" font-size="24" text-anchor="middle" fill="#fff">OA</text></svg>', { 'content-type': 'image/svg+xml' });
      return;
    }
    if (u.pathname === '/api/ping') {
      record('api-hit', { proxyAuth: !!req.headers['proxy-authorization'] });
      send(res, 200, { ok: true, text: 'oa-pong' });
      return;
    }
    if (u.pathname === '/submit' && req.method === 'POST') {
      const raw = await readBody(req);
      const form = new URLSearchParams(raw);
      const data = Object.fromEntries(form.entries());
      record('form-submit', data);
      send(res, 200, `<!doctype html><meta charset="utf-8"><h1>提交成功</h1><p>姓名：${String(data.name || '').replace(/[<>&]/g, '')}</p>`);
      return;
    }
    if (u.pathname === '/detail') {
      record('detail-hit', { hasTicket: u.searchParams.has('ticket') });
      send(res, 200, detailPage());
      return;
    }
    if (u.pathname === '/transfers') {
      record('transfers-hit', {});
      send(res, 200, transfersPage());
      return;
    }
    if (u.pathname === '/download/report') {
      record('download-report-hit', {});
      res.writeHead(200, {
        'content-type': 'application/octet-stream',
        'content-disposition': `attachment; filename="report.bin"; filename*=UTF-8''${encodeURIComponent('审批回执-端到端.bin')}`,
        'content-length': String(REPORT_DOWNLOAD_BYTES.length),
        'cache-control': 'no-store',
      });
      res.end(REPORT_DOWNLOAD_BYTES);
      return;
    }
    if (u.pathname === '/download/oversize') {
      record('download-oversize-hit', {});
      const big = Buffer.alloc(21 * 1024 * 1024 + 13, 0x42);
      res.writeHead(200, {
        'content-type': 'application/octet-stream',
        'content-disposition': 'attachment; filename="oversize.bin"',
        // Exercise a chunked response with no declared total size.
        'cache-control': 'no-store',
      });
      res.write(big.subarray(0, 65536));
      res.end(big.subarray(65536));
      return;
    }
    if (u.pathname === '/download/slow') {
      record('download-slow-hit', {});
      res.writeHead(200, {
        'content-type': 'application/octet-stream',
        'content-disposition': 'attachment; filename="slow-stream.bin"',
        'cache-control': 'no-store',
      });
      const chunk = Buffer.alloc(16 * 1024, 0x55);
      let count = 0;
      const timer = setInterval(() => {
        if (res.destroyed || res.writableEnded) {
          clearInterval(timer);
          return;
        }
        count += 1;
        res.write(chunk);
        if (count >= 40) {
          clearInterval(timer);
          res.end();
        }
      }, 150);
      req.on('close', () => clearInterval(timer));
      return;
    }
    if (u.pathname === '/login') {
      record('login-redirect', {});
      send(res, 302, 'redirect', { location: '/?sso=1' });
      return;
    }
    if (u.pathname === '/redirect-cross') {
      record('redirect-cross-hit', {});
      send(res, 302, 'redirect', { location: `http://127.0.0.1:${CROSS_PORT}/hit` });
      return;
    }
    if (u.pathname === '/basic') {
      if (!req.headers.authorization) {
        record('basic-challenge', {});
        send(res, 401, 'authentication required', { 'www-authenticate': 'Basic realm="mooncell-oa-e2e"' });
        return;
      }
      record('basic-authenticated', {});
      send(res, 200, '<h1>unexpected authenticated basic page</h1>');
      return;
    }
    send(res, 404, '<h1>not found</h1>');
  } catch (err) {
    record('server-error', { message: err && err.message });
    send(res, 500, '<h1>server error</h1>');
  }
});

server.on('upgrade', (req, socket) => {
  if (!req.url.startsWith('/ws')) {
    socket.destroy();
    return;
  }
  const key = req.headers['sec-websocket-key'];
  if (!key) {
    socket.destroy();
    return;
  }
  record('ws-upgrade', {});
  const accept = crypto.createHash('sha1')
    .update(key + '258EAFA5-E914-47DA-95CA-C5AB0DC85B11')
    .digest('base64');
  socket.write([
    'HTTP/1.1 101 Switching Protocols',
    'Upgrade: websocket',
    'Connection: Upgrade',
    `Sec-WebSocket-Accept: ${accept}`,
    '',
    '',
  ].join('\r\n'));

  let buf = Buffer.alloc(0);
  const sendText = (text) => {
    const payload = Buffer.from(text, 'utf8');
    const header = payload.length < 126
      ? Buffer.from([0x81, payload.length])
      : Buffer.from([0x81, 126, payload.length >> 8, payload.length & 0xff]);
    socket.write(Buffer.concat([header, payload]));
  };
  socket.on('data', (chunk) => {
    buf = Buffer.concat([buf, chunk]);
    for (;;) {
      if (buf.length < 2) return;
      const opcode = buf[0] & 0x0f;
      const masked = (buf[1] & 0x80) !== 0;
      let len = buf[1] & 0x7f;
      let off = 2;
      if (len === 126) {
        if (buf.length < off + 2) return;
        len = buf.readUInt16BE(off);
        off += 2;
      } else if (len === 127) {
        if (buf.length < off + 8) return;
        len = Number(buf.readBigUInt64BE(off));
        off += 8;
      }
      const maskLen = masked ? 4 : 0;
      if (buf.length < off + maskLen + len) return;
      let payload = buf.subarray(off + maskLen, off + maskLen + len);
      if (masked) {
        const mask = buf.subarray(off, off + 4);
        payload = Buffer.from(payload);
        for (let i = 0; i < payload.length; i++) payload[i] ^= mask[i % 4];
      }
      buf = buf.subarray(off + maskLen + len);
      if (opcode === 0x8) {
        record('ws-close', {});
        socket.end();
        return;
      }
      if (opcode === 0x9) {
        // Ping: send a minimal pong with the same payload.
        const header = Buffer.from([0x8a, payload.length]);
        socket.write(Buffer.concat([header, payload]));
        continue;
      }
      if (opcode === 0x1) {
        const text = payload.toString('utf8');
        record('ws-message', { text });
        sendText(text === 'oa-ping' ? 'oa-pong' : text);
      }
    }
  });
  socket.on('error', () => {});
});

const cross = http.createServer((req, res) => {
  crossHits += 1;
  record('cross-hit', { path: req.url });
  send(res, 200, 'cross receiver reached', { 'content-type': 'text/plain; charset=utf-8' });
});
cross.on('upgrade', (req, socket) => {
  crossHits += 1;
  record('cross-ws-upgrade', { path: req.url });
  socket.destroy();
});

const crossUDP = dgram.createSocket('udp4');
crossUDP.on('message', (msg, rinfo) => {
  crossHits += 1;
  record('cross-udp', { bytes: msg.length, srcPort: rinfo.port });
});
crossUDP.on('error', () => {});
crossUDP.bind(CROSS_PORT, HOST);

server.listen(PORT, HOST, () => {
  console.log(`[rb-oa] listening http://${HOST}:${PORT}`);
});
cross.listen(PORT === CROSS_PORT ? CROSS_PORT + 1 : CROSS_PORT, HOST, () => {
  console.log(`[rb-oa] cross receiver http://${HOST}:${CROSS_PORT}`);
});
