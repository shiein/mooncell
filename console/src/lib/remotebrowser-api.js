// 轻量远程浏览器 API 客户端与二进制帧解码工具（§6 / §7.2）。
// 兼容模块关闭时静态分发返回的纯文本 404 以及无正文的 204 No Content（A01 / A08）。

export const RB_WS_SUBPROTOCOL = 'mooncell.browser.v1';
export const RB_MAX_FRAME_HEADER_BYTES = 4 * 1024;
export const RB_MAX_FRAME_PAYLOAD_BYTES = 8 * 1024 * 1024;

async function rbFetch(url, opts = {}) {
  const res = await fetch(url, { credentials: 'same-origin', ...opts });
  if (res.status === 204) {
    return { status: 204, data: null };
  }
  const ct = (res.headers.get('content-type') || '').toLowerCase();
  const isJSON = ct.indexOf('application/json') !== -1;
  let body = null;
  if (isJSON) {
    body = await res.json().catch(() => null);
  } else {
    const text = await res.text().catch(() => '');
    body = text ? { rawText: text } : null;
  }

  if (!res.ok) {
    const err = new Error(
      (body && (body.message || body.error)) ||
        (res.status === 404 && !isJSON ? '远程浏览器模块未启用' : `HTTP ${res.status}`),
    );
    err.status = res.status;
    err.code = (body && body.code) || (res.status === 404 && !isJSON ? 'MODULE_DISABLED' : 'HTTP_ERROR');
    err.retryable = !!(body && body.retryable);
    err.body = body;
    throw err;
  }
  return { status: res.status, data: body };
}

export async function listRemoteBrowserSites() {
  const { data } = await rbFetch('/api/remote-browser/sites');
  return {
    sites: (data && Array.isArray(data.sites) ? data.sites : []),
    error: (data && data.error) || '',
  };
}

export async function getRemoteBrowserStatus() {
  const { data } = await rbFetch('/api/remote-browser/status');
  return (data && Array.isArray(data.sites)) ? data.sites : [];
}

/**
 * 只读查询当前登录会话下指定站点的可恢复会话（§6 / §7.1）。
 * 无会话返回 null（204）；绝不把错误吞成 null。
 */
export async function getCurrentRemoteBrowserSession(siteId) {
  const q = new URLSearchParams({ siteId });
  const { status, data } = await rbFetch(`/api/remote-browser/sessions/current?${q}`);
  if (status === 204 || !data) return null;
  return data;
}

export async function createRemoteBrowserSession({ siteId, requestId, viewport }) {
  const { data } = await rbFetch('/api/remote-browser/sessions', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ siteId, requestId, viewport }),
  });
  return data;
}

export async function deleteRemoteBrowserSession(sessionId) {
  await rbFetch(`/api/remote-browser/sessions/${encodeURIComponent(sessionId)}`, {
    method: 'DELETE',
  });
}

export function remoteBrowserWsUrl(sessionId) {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  return `${proto}//${location.host}/api/remote-browser/sessions/${encodeURIComponent(sessionId)}/stream`;
}

export function remoteBrowserDownloadUrl(sessionId, transferId) {
  return `/api/remote-browser/sessions/${encodeURIComponent(sessionId)}/downloads/${encodeURIComponent(transferId)}`;
}

/**
 * 单文件流式上传到受控 chooserId，使用 XHR 上报真实进度并支持随时中止（§8 / Chrome 92+）。
 */
export function uploadRemoteBrowserFile({ sessionId, chooserId, tabId, epoch, file, onProgress, onAbortHandle }) {
  return new Promise((resolve, reject) => {
    const q = new URLSearchParams();
    if (tabId) q.set('tabId', tabId);
    if (epoch) q.set('epoch', String(epoch));
    const url = `/api/remote-browser/sessions/${encodeURIComponent(sessionId)}/uploads/${encodeURIComponent(chooserId)}?${q}`;
    const xhr = new XMLHttpRequest();
    xhr.open('POST', url, true);
    xhr.withCredentials = true;
    if (typeof onAbortHandle === 'function') {
      onAbortHandle(() => {
        try { xhr.abort(); } catch (_) {}
      });
    }
    if (xhr.upload && typeof onProgress === 'function') {
      xhr.upload.onprogress = (ev) => {
        onProgress({
          loaded: ev.loaded || 0,
          total: ev.lengthComputable ? (ev.total || 0) : 0,
        });
      };
    }
    xhr.onerror = () => {
      const err = new Error('上传连接中断');
      err.code = 'TRANSFER_INTERRUPTED';
      reject(err);
    };
    xhr.onabort = () => {
      const err = new Error('上传已取消');
      err.code = 'TRANSFER_CANCELLED';
      err.aborted = true;
      reject(err);
    };
    xhr.onload = () => {
      let body = null;
      try { body = JSON.parse(xhr.responseText || 'null'); } catch (_) {}
      if (xhr.status >= 200 && xhr.status < 300) {
        resolve(body || {});
        return;
      }
      const err = new Error((body && (body.message || body.error)) || `HTTP ${xhr.status}`);
      err.status = xhr.status;
      err.code = (body && body.code) || 'HTTP_ERROR';
      err.body = body;
      reject(err);
    };
    const form = new FormData();
    form.append('file', file, file.name);
    xhr.send(form);
  });
}

/**
 * 解析 §7.2 二进制帧：[4 字节大端 JSON 头长度][UTF-8 JSON 头][图像字节]。
 */
export function parseBinaryFrame(buffer) {
  if (!(buffer instanceof ArrayBuffer) || buffer.byteLength < 5) {
    throw new Error('二进制帧长度不足');
  }
  const view = new DataView(buffer);
  const headerLen = view.getUint32(0, false);
  if (headerLen === 0 || headerLen > RB_MAX_FRAME_HEADER_BYTES) {
    throw new Error(`帧头长度异常: ${headerLen}`);
  }
  if (4 + headerLen >= buffer.byteLength) {
    throw new Error('二进制帧截断或缺少图像载荷');
  }
  const payloadLen = buffer.byteLength - 4 - headerLen;
  if (payloadLen > RB_MAX_FRAME_PAYLOAD_BYTES) {
    throw new Error(`图像载荷超限: ${payloadLen}`);
  }
  const headerText = new TextDecoder('utf-8').decode(new Uint8Array(buffer, 4, headerLen));
  const header = JSON.parse(headerText);
  if (!header || !header.tabId || (header.codec !== 'jpeg' && header.codec !== 'png')) {
    throw new Error('不支持的帧头或图像编码');
  }
  if (!header.width || !header.height || header.width <= 0 || header.height <= 0) {
    throw new Error('无效的帧尺寸');
  }
  const mime = header.codec === 'png' ? 'image/png' : 'image/jpeg';
  const blob = new Blob([new Uint8Array(buffer, 4 + headerLen)], { type: mime });
  return { header, blob, payloadLen };
}

export function generateRequestId() {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return 'req_' + crypto.randomUUID().replace(/-/g, '');
  }
  const bytes = new Uint8Array(16);
  if (typeof crypto !== 'undefined' && crypto.getRandomValues) {
    crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) bytes[i] = Math.floor(Math.random() * 256);
  }
  let hex = '';
  for (let i = 0; i < bytes.length; i++) {
    hex += bytes[i].toString(16).padStart(2, '0');
  }
  return 'req_' + hex;
}

export function friendlyRemoteBrowserError(err) {
  const code = err && err.code;
  const fallback = (err && err.message) || '远程浏览器操作失败';
  switch (code) {
    case 'MODULE_DISABLED':
      return '远程浏览器模块未启用，请联系管理员在 config.toml 开启。';
    case 'UNAUTHORIZED':
      return 'Mooncell 登录态已过期，请重新登录。';
    case 'FORBIDDEN':
      return '站点权限未授予或策略已更新，请联系管理员重新授权。';
    case 'ORIGIN_DENIED':
    case 'HTTPS_REQUIRED':
      return '当前访问来源不符合远程浏览器的 HTTPS 安全入口策略，请通过管理员指定的 HTTPS 地址打开。';
    case 'SITE_NOT_FOUND':
      return '未找到该站点或无权访问。';
    case 'SITE_UNAVAILABLE':
    case 'RUNTIME_UNAVAILABLE':
      return '该站点的浏览器服务暂不可用（请检查 Chromium 运行时与 Worker 服务）。';
    case 'PROTOCOL_MISMATCH':
      return '浏览器服务协议不匹配，请确认 Worker 和 Console 版本一致。';
    case 'TRANSFER_INTERRUPTED':
      return '上传连接中断，请检查网络和网页中的文件状态。';
    case 'POLICY_MISMATCH':
      return '站点策略摘要与 Worker 不一致，请联系管理员重启同步配置。';
    case 'PEER_CRED_MISMATCH':
      return '本机浏览器服务身份校验失败，请联系管理员检查运行账号配置。';
    case 'CONTROLLER_CONFLICT':
      return '该会话已在其他窗口使用，不能自动抢占；请关闭旧窗口后重新检查。';
    case 'SESSION_CONFLICT':
      return '会话已存在、正在启动或请求已失效，请重新检查当前会话状态。';
    case 'CONSOLE_UPDATING':
      return 'Console 正在自更新，请稍后再启动远程浏览器会话。';
    case 'QUOTA_EXCEEDED':
      return '远程浏览器并发会话名额已满，请等待其他会话结束。';
    case 'STORAGE_FULL':
      return '远端暂存空间不足，请清理后重试。';
    case 'CHOOSER_INVALID':
      return '文件选择动作已过期或页面已切换，请重新在网页中触发上传。';
    case 'TRANSFER_INVALID':
      return '文件传输记录不存在、尚未完成或已过期。';
    case 'TRANSFER_CANCELLED':
      return '文件传输已取消。';
    case 'CAPABILITY_DISABLED':
      return '当前站点未开启此能力。';
    default:
      return fallback;
  }
}
