// Mooncell — 轻量远程浏览器独立全屏工作台骨架（§5.4 / §7 / §8）
//
// 关键约束（请勿破坏）：
//   1. 挂载/刷新只调用 GET /sessions/current；返回 204 展示「启动会话」，绝不隐式创建进程（§7.1 / A08）。
//   2. 挂载期间 App.jsx 已跳过全局 touchSession 与 5s 应用轮询，仅由服务端可信交互节流续期（§5.4 / A09）。
//   3. 图像经 createImageBitmap 异步解码并在绘制前复核 (epoch, seq)，绘制后立即 bitmap.close()（§7.2）。
//   4. 任何受限能力（上传/下载/剪贴板）未开启时必须禁用入口并给出清晰提示（§8）。
import React from 'react';
import { Btn, Badge, Icon, Spinner, toast, confirmDialog } from '../components/primitives.jsx';
import {
  RB_WS_SUBPROTOCOL,
  listRemoteBrowserSites,
  getCurrentRemoteBrowserSession,
  createRemoteBrowserSession,
  deleteRemoteBrowserSession,
  remoteBrowserWsUrl,
  remoteBrowserDownloadUrl,
  parseBinaryFrame,
  generateRequestId,
  friendlyRemoteBrowserError,
} from '../lib/remotebrowser-api.js';
import '../styles/remote-browser.css';

/**
 * 将 Canvas 上的客户端坐标换算到远端视口 CSS 像素，扣除留白且不重复乘 DPR（§7.3）。
 */
export function canvasPointToRemoteCSS(clientX, clientY, canvasEl, remoteViewport) {
  if (!canvasEl || !remoteViewport || !remoteViewport.width || !remoteViewport.height) {
    return null;
  }
  const rect = canvasEl.getBoundingClientRect();
  if (rect.width <= 0 || rect.height <= 0) return null;
  const rx = (clientX - rect.left) / rect.width;
  const ry = (clientY - rect.top) / rect.height;
  if (rx < 0 || rx > 1 || ry < 0 || ry > 1) return null;
  return {
    x: Math.round(rx * remoteViewport.width),
    y: Math.round(ry * remoteViewport.height),
  };
}

export function BrowserWorkspacePage({ siteId, user, theme, onTheme }) {
  const [siteMeta, setSiteMeta] = React.useState(null);
  // phase: checking | idle-ready | starting | connecting | active | conflict | detached | ended | error
  const [phase, setPhase] = React.useState('checking');
  const [phaseError, setPhaseError] = React.useState('');
  const [sessionId, setSessionId] = React.useState(null);
  const [pendingRequestId, setPendingRequestId] = React.useState(null);

  // 远端浏览器状态
  const [tabs, setTabs] = React.useState([]);
  const [activeTabId, setActiveTabId] = React.useState('');
  const [urlDraft, setUrlDraft] = React.useState('');
  const [editingUrl, setEditingUrl] = React.useState(false);
  const [zoom, setZoom] = React.useState(100);
  const [limits, setLimits] = React.useState({ maxTabs: 3, capabilities: {} });

  // 办公增强与交互辅助状态
  const [showImeBar, setShowImeBar] = React.useState(false);
  const [imeBarText, setImeBarText] = React.useState('');
  const [imePos, setImePos] = React.useState(null); // {x, y} 最近一次页内点击位置
  const [idleWarning, setIdleWarning] = React.useState(null); // {deadlineUnixMs, remainingSec}
  const [dialog, setDialog] = React.useState(null); // {dialogId, tabId, kind, origin, message, defaultPrompt}
  const [dialogPrompt, setDialogPrompt] = React.useState('');
  const [transfers, setTransfers] = React.useState([]);
  const [drawerOpen, setDrawerOpen] = React.useState(false);

  const stageRef = React.useRef(null);
  const canvasRef = React.useRef(null);
  const imeFloatRef = React.useRef(null);
  const wsRef = React.useRef(null);
  const epochRef = React.useRef(0);
  const lastSeqRef = React.useRef(0);
  const viewportRef = React.useRef({ width: 1366, height: 768 });
  const composingRef = React.useRef(false);

  const supportsBitmap = typeof window !== 'undefined' && typeof window.createImageBitmap === 'function';
  const activeTab = tabs.find((t) => t.tabId === activeTabId) || tabs[0] || null;
  const caps = (limits && limits.capabilities) || (siteMeta && siteMeta.capabilities) || {};

  // 同步未编辑态地址栏（始终由服务端已提交导航事件更新，§7.1）
  React.useEffect(() => {
    if (!editingUrl && activeTab) {
      setUrlDraft(activeTab.displayUrl || '');
    }
  }, [activeTab, editingUrl]);

  const measureViewport = React.useCallback(() => {
    const el = stageRef.current;
    if (!el) return { width: 1366, height: 768 };
    const w = Math.max(320, Math.min(1920, Math.floor(el.clientWidth || 1366)));
    const h = Math.max(240, Math.min(1080, Math.floor(el.clientHeight || 768)));
    viewportRef.current = { width: w, height: h };
    return { width: w, height: h };
  }, []);

  const clearCanvas = React.useCallback(() => {
    const c = canvasRef.current;
    if (!c) return;
    const ctx = c.getContext('2d');
    if (ctx) ctx.clearRect(0, 0, c.width, c.height);
  }, []);

  const sendControl = React.useCallback((payload) => {
    const ws = wsRef.current;
    if (!ws || ws.readyState !== WebSocket.OPEN) return false;
    // 空闲提醒期间仅允许发送 continue 或停止，禁止转发普通输入（§5.4）
    if (idleWarning && payload.type !== 'continue' && payload.type !== 'frameAck') {
      return false;
    }
    ws.send(JSON.stringify(payload));
    return true;
  }, [idleWarning]);

  const attachStream = React.useCallback((sid) => {
    if (wsRef.current) {
      try { wsRef.current.close(); } catch (_) {}
      wsRef.current = null;
    }
    setPhase('connecting');
    const ws = new WebSocket(remoteBrowserWsUrl(sid), [RB_WS_SUBPROTOCOL]);
    ws.binaryType = 'arraybuffer';
    wsRef.current = ws;

    ws.onopen = () => {
      setPhase('active');
      setPhaseError('');
    };

    ws.onmessage = async (ev) => {
      if (ev.data instanceof ArrayBuffer) {
        if (!supportsBitmap) return;
        try {
          const { header, blob } = parseBinaryFrame(ev.data);
          if (header.epoch < epochRef.current) return;
          if (header.epoch === epochRef.current && header.seq <= lastSeqRef.current) return;
          const bmp = await window.createImageBitmap(blob);
          try {
            // 异步解码后复核代次与序号，防旧帧覆盖新标签（§7.2 / A07）
            if (header.epoch < epochRef.current || (header.epoch === epochRef.current && header.seq <= lastSeqRef.current)) {
              return;
            }
            epochRef.current = header.epoch;
            lastSeqRef.current = header.seq;
            const canvas = canvasRef.current;
            if (canvas) {
              if (canvas.width !== header.width || canvas.height !== header.height) {
                canvas.width = header.width;
                canvas.height = header.height;
              }
              const ctx = canvas.getContext('2d');
              if (ctx) ctx.drawImage(bmp, 0, 0);
            }
            if (ws.readyState === WebSocket.OPEN) {
              ws.send(JSON.stringify({
                type: 'frameAck',
                tabId: header.tabId,
                epoch: header.epoch,
                seq: header.seq,
              }));
            }
          } finally {
            if (typeof bmp.close === 'function') bmp.close();
          }
        } catch (err) {
          console.warn('[remote-browser] drop invalid frame:', err);
        }
        return;
      }

      if (typeof ev.data === 'string') {
        let msg;
        try { msg = JSON.parse(ev.data); } catch (_) { return; }
        switch (msg.type) {
          case 'ready':
            epochRef.current = msg.epoch || 1;
            lastSeqRef.current = 0;
            if (msg.viewport) viewportRef.current = msg.viewport;
            if (msg.capabilities) setLimits((prev) => ({ ...prev, capabilities: msg.capabilities }));
            if (Array.isArray(msg.tabs)) setTabs(msg.tabs);
            if (msg.activeTabId) setActiveTabId(msg.activeTabId);
            break;
          case 'tabs':
            if (msg.epoch) {
              epochRef.current = Math.max(epochRef.current, msg.epoch);
              lastSeqRef.current = 0;
            }
            if (Array.isArray(msg.tabs)) setTabs(msg.tabs);
            if (msg.activeTabId) setActiveTabId(msg.activeTabId);
            break;
          case 'dialog':
            setDialog(msg.dialog || null);
            setDialogPrompt((msg.dialog && msg.dialog.defaultPrompt) || '');
            break;
          case 'idleWarning':
            setIdleWarning(msg.idleWarning || null);
            break;
          case 'transfer':
            if (msg.transfer) {
              setTransfers((prev) => {
                const rest = prev.filter((x) => x.transferId !== msg.transfer.transferId);
                return [msg.transfer, ...rest];
              });
              setDrawerOpen(true);
            }
            break;
          case 'error':
            if (msg.error) toast(friendlyRemoteBrowserError(msg.error), { tone: 'error', icon: 'alert' });
            break;
          case 'closed':
            clearCanvas();
            setIdleWarning(null);
            setDialog(null);
            setSessionId(null);
            setPhase('ended');
            setPhaseError(msg.reason || '远程浏览器会话已结束');
            break;
          default:
            break;
        }
      }
    };

    ws.onclose = () => {
      if (wsRef.current === ws) wsRef.current = null;
      setPhase((cur) => (cur === 'ended' || cur === 'error' ? cur : 'detached'));
    };
  }, [clearCanvas, supportsBitmap]);

  // 挂载、刷新或切换站点时仅只读探测可恢复会话，绝不隐式创建（§7.1 / A08）
  const probeCurrent = React.useCallback(async () => {
    setPhase('checking');
    setPhaseError('');
    try {
      const [sitesRes, current] = await Promise.all([
        listRemoteBrowserSites().catch(() => ({ sites: [] })),
        getCurrentRemoteBrowserSession(siteId),
      ]);
      const meta = (sitesRes.sites || []).find((s) => s.id === siteId) || null;
      setSiteMeta(meta);
      if (!current) {
        setSessionId(null);
        setPhase('idle-ready');
        return;
      }
      setSessionId(current.sessionId);
      if (current.hasController) {
        setPhase('conflict');
        return;
      }
      if (current.recoverable) {
        attachStream(current.sessionId);
        return;
      }
      setPhase('idle-ready');
    } catch (e) {
      setPhase('error');
      setPhaseError(friendlyRemoteBrowserError(e));
    }
  }, [siteId, attachStream]);

  React.useEffect(() => {
    probeCurrent();
    return () => {
      if (wsRef.current) {
        try { wsRef.current.close(); } catch (_) {}
        wsRef.current = null;
      }
    };
  }, [probeCurrent]);

  // 用户显式点击「启动会话」才生成 requestId 并调用 POST /sessions（§7.1）
  const handleStartSession = async () => {
    if (phase === 'starting') return;
    if (!supportsBitmap) {
      toast('当前浏览器不支持 createImageBitmap，无法渲染远程画面', { tone: 'error', icon: 'alert' });
      return;
    }
    const reqId = pendingRequestId || generateRequestId();
    setPendingRequestId(reqId);
    setPhase('starting');
    setPhaseError('');
    try {
      const vp = measureViewport();
      const created = await createRemoteBrowserSession({
        siteId,
        requestId: reqId,
        viewport: vp,
      });
      setPendingRequestId(null);
      setSessionId(created.sessionId);
      if (created.limits) setLimits(created.limits);
      attachStream(created.sessionId);
    } catch (e) {
      setPhase('error');
      setPhaseError(friendlyRemoteBrowserError(e));
      if (e && e.status === 409) setPendingRequestId(null);
    }
  };

  const handleEndSession = async () => {
    if (!sessionId) return;
    const ok = await confirmDialog({
      title: '结束远程浏览器会话',
      message: '结束后将立即关闭远端浏览器进程，未保存的表单和临时文件都会丢失。确认结束？',
      tone: 'danger',
      confirmText: '结束会话',
    });
    if (!ok) return;
    try {
      await deleteRemoteBrowserSession(sessionId);
    } catch (e) {
      toast(friendlyRemoteBrowserError(e), { tone: 'error' });
    }
    if (wsRef.current) {
      try { wsRef.current.close(); } catch (_) {}
      wsRef.current = null;
    }
    clearCanvas();
    setIdleWarning(null);
    setDialog(null);
    setSessionId(null);
    setTabs([]);
    setPhase('ended');
    setPhaseError('会话已由用户主动结束');
  };

  // TODO(devin)[M0/M1]:
  //   - Add ResizeObserver on stageRef (debounced) sending {type:'resize', viewport} and pausing stream when document.hidden (§7.2).
  //   - Wire full pointer/wheel/keyboard/IME compositionend/beforeinput deduplication & focus-release listeners (§7.3).
  //   - Wire M2 upload file chooser dialog, download progress/cancel, and user-triggered plain-text clipboard copy/paste (§8).

  const handleCanvasPointer = (action) => (e) => {
    if (phase !== 'active' || idleWarning) return;
    const pt = canvasPointToRemoteCSS(e.clientX, e.clientY, canvasRef.current, viewportRef.current);
    if (!pt) return;
    if (action === 'down') {
      const stageRect = stageRef.current && stageRef.current.getBoundingClientRect();
      if (stageRect) {
        setImePos({ x: e.clientX - stageRect.left, y: e.clientY - stageRect.top });
      }
      if (imeFloatRef.current) imeFloatRef.current.focus();
    }
    sendControl({
      type: 'pointer',
      tabId: activeTabId,
      epoch: epochRef.current,
      action,
      button: e.button || 0,
      buttons: e.buttons || 0,
      x: pt.x,
      y: pt.y,
    });
  };

  const handleNavigateSubmit = (e) => {
    e.preventDefault();
    setEditingUrl(false);
    if (!urlDraft.trim()) return;
    sendControl({
      type: 'navigate',
      tabId: activeTabId,
      epoch: epochRef.current,
      action: 'go',
      url: urlDraft.trim(),
    });
  };

  const handleImeBarSend = (e) => {
    e.preventDefault();
    if (!imeBarText) return;
    if (sendControl({ type: 'ime', tabId: activeTabId, epoch: epochRef.current, text: imeBarText })) {
      setImeBarText('');
    }
  };

  const toggleFullscreen = () => {
    if (!document.fullscreenElement) {
      document.documentElement.requestFullscreen?.().catch(() => {});
    } else {
      document.exitFullscreen?.().catch(() => {});
    }
  };

  const statusBadge =
    phase === 'active' ? { tone: 'success', text: '远程会话 · 已连接' } :
    phase === 'connecting' || phase === 'starting' ? { tone: 'info', text: '远程会话 · 连接中' } :
    phase === 'detached' ? { tone: 'warn', text: '远程会话 · 已断开' } :
    phase === 'conflict' ? { tone: 'warn', text: '远程会话 · 已占用' } :
    phase === 'ended' ? { tone: 'outline', text: '远程会话 · 已结束' } :
    { tone: 'outline', text: '远程会话 · 未启动' };

  return (
    <div className="rb-shell" data-screen-label="远程浏览器工作台">
      {/* 顶部远程标签栏 */}
      <header className="rb-tabbar">
        <div className="rb-tabs-scroll" role="tablist" aria-label="远程浏览器标签页">
          {tabs.length > 0 ? tabs.map((tab) => (
            <div
              key={tab.tabId}
              role="tab"
              aria-selected={tab.tabId === activeTabId}
              className="rb-tab"
              data-active={tab.tabId === activeTabId ? 'true' : 'false'}
              onClick={() => sendControl({ type: 'tab', tabId: tab.tabId, epoch: epochRef.current, action: 'activate' })}
            >
              <span className="rb-tab-title" title={tab.displayUrl}>{tab.title || '加载中…'}</span>
              <button
                type="button"
                className="rb-tab-close"
                aria-label="关闭标签"
                onClick={(e) => {
                  e.stopPropagation();
                  sendControl({ type: 'tab', tabId: tab.tabId, epoch: epochRef.current, action: 'close' });
                }}
              >
                <Icon name="x" size={12} />
              </button>
            </div>
          )) : (
            <div className="rb-tab" data-active="true">
              <Icon name="globe" size={13} />
              <span className="rb-tab-title">{(siteMeta && siteMeta.name) || siteId}</span>
            </div>
          )}
          <button
            type="button"
            className="rb-tab-add"
            title={`新建标签（上限 ${limits.maxTabs || 3}）`}
            disabled={phase !== 'active' || tabs.length >= (limits.maxTabs || 3)}
            onClick={() => sendControl({ type: 'tab', epoch: epochRef.current, action: 'new' })}
          >
            <Icon name="plus" size={14} />
          </button>
        </div>

        <div className="rb-tabbar-right">
          <Badge tone={statusBadge.tone}>
            <span className="dot" />
            {statusBadge.text}
          </Badge>
          <span style={{ fontSize: 12, color: 'var(--muted-fg)' }}>{user}</span>
          {onTheme ? (
            <Btn size="sm" variant="ghost" icon={theme === 'dark' ? 'sun' : 'moon'} title="切换主题" onClick={onTheme} />
          ) : null}
        </div>
      </header>

      {/* 导航与地址工具栏 */}
      <div className="rb-toolbar">
        <div className="rb-nav-group">
          <Btn
            size="sm"
            variant="ghost"
            icon="chevronL"
            title="后退"
            disabled={phase !== 'active' || !(activeTab && activeTab.canBack)}
            onClick={() => sendControl({ type: 'navigate', tabId: activeTabId, epoch: epochRef.current, action: 'back' })}
          />
          <Btn
            size="sm"
            variant="ghost"
            icon="chevronR"
            title="前进"
            disabled={phase !== 'active' || !(activeTab && activeTab.canForward)}
            onClick={() => sendControl({ type: 'navigate', tabId: activeTabId, epoch: epochRef.current, action: 'forward' })}
          />
          <Btn
            size="sm"
            variant="ghost"
            icon={activeTab && activeTab.loading ? 'x' : 'refresh'}
            title={activeTab && activeTab.loading ? '停止' : '刷新'}
            disabled={phase !== 'active'}
            onClick={() => sendControl({
              type: 'navigate',
              tabId: activeTabId,
              epoch: epochRef.current,
              action: activeTab && activeTab.loading ? 'stop' : 'reload',
            })}
          />
          <Btn
            size="sm"
            variant="ghost"
            title="首页"
            disabled={phase !== 'active'}
            onClick={() => sendControl({ type: 'navigate', tabId: activeTabId, epoch: epochRef.current, action: 'home' })}
          >首页</Btn>
        </div>

        <form className="rb-url-form" onSubmit={handleNavigateSubmit}>
          <span
            className="rb-url-scheme"
            data-plain={activeTab && activeTab.isPlainHTTP ? 'true' : 'false'}
            title={activeTab && activeTab.isPlainHTTP ? '该业务站点为运维显式放行的 HTTP 明文站' : 'HTTPS 加密连接'}
          >
            <Icon name={activeTab && activeTab.isPlainHTTP ? 'alert' : 'lock'} size={13} />
            {activeTab && activeTab.isPlainHTTP ? 'HTTP' : ''}
          </span>
          <input
            className="rb-url-input"
            type="text"
            aria-label="站点内地址栏"
            value={urlDraft}
            disabled={phase !== 'active'}
            placeholder={(siteMeta && siteMeta.homeUrl) || '仅限当前站点允许来源或站内路径'}
            onFocus={() => setEditingUrl(true)}
            onBlur={() => setEditingUrl(false)}
            onChange={(e) => setUrlDraft(e.target.value)}
          />
        </form>

        <div className="rb-tools-right">
          <Btn
            size="sm"
            variant={showImeBar ? 'primary' : 'outline'}
            title="固定中文输入条（Tab 切焦点或无法定位光标时使用）"
            disabled={phase !== 'active'}
            onClick={() => setShowImeBar((v) => !v)}
          >输入条</Btn>
          <select
            className="rb-zoom-select"
            aria-label="页面缩放"
            value={zoom}
            disabled={phase !== 'active'}
            onChange={(e) => {
              const next = Number(e.target.value) || 100;
              setZoom(next);
              sendControl({ type: 'resize', epoch: epochRef.current, zoom: next / 100, viewport: viewportRef.current });
            }}
          >
            {[75, 90, 100, 110, 125, 150].map((v) => (
              <option key={v} value={v}>{v}%</option>
            ))}
          </select>
          <Btn
            size="sm"
            variant="outline"
            icon="copy"
            title={caps.allowClipboard ? '复制远端选区纯文本（≤16KiB）' : '该站点未启用剪贴板能力'}
            disabled={phase !== 'active' || !caps.allowClipboard}
            onClick={() => sendControl({ type: 'clipboardCopy', tabId: activeTabId, epoch: epochRef.current })}
          />
          <Btn size="sm" variant="ghost" icon="maximize" title="全屏" onClick={toggleFullscreen} />
        </div>
      </div>

      {/* 主交互舞台 */}
      <main className="rb-stage" ref={stageRef}>
        {phase === 'active' ? (
          <React.Fragment>
            <canvas
              ref={canvasRef}
              className="rb-canvas"
              tabIndex={0}
              onPointerDown={handleCanvasPointer('down')}
              onPointerUp={handleCanvasPointer('up')}
              onContextMenu={(e) => e.preventDefault()}
            />
            <textarea
              ref={imeFloatRef}
              className="rb-ime-float"
              aria-label="中文输入法桥接"
              style={imePos ? { left: imePos.x, top: imePos.y } : { left: 8, top: 8 }}
              onCompositionStart={() => { composingRef.current = true; }}
              onCompositionEnd={(e) => {
                composingRef.current = false;
                const text = e.data || e.currentTarget.value;
                e.currentTarget.value = '';
                if (text) {
                  sendControl({ type: 'ime', tabId: activeTabId, epoch: epochRef.current, text });
                }
              }}
            />
            {showImeBar ? (
              <form className="rb-ime-bar" onSubmit={handleImeBarSend}>
                <input
                  type="text"
                  value={imeBarText}
                  onChange={(e) => setImeBarText(e.target.value)}
                  placeholder="在此输入中文或文本，回车发送到远端当前焦点"
                />
                <Btn size="sm" variant="primary" type="submit">发送</Btn>
                <Btn size="sm" variant="ghost" icon="x" type="button" onClick={() => setShowImeBar(false)} />
              </form>
            ) : null}
          </React.Fragment>
        ) : null}

        {phase === 'checking' || phase === 'starting' || phase === 'connecting' ? (
          <div className="rb-state-card">
            <div className="rb-state-icon"><Spinner size={20} /></div>
            <div className="rb-state-title">
              {phase === 'checking' ? '正在检查当前会话…' :
               phase === 'starting' ? '正在启动隔离浏览器会话…' :
               '正在建立加密画面通道…'}
            </div>
            <div className="rb-state-desc">站点：{(siteMeta && siteMeta.name) || siteId}</div>
          </div>
        ) : null}

        {phase === 'idle-ready' ? (
          <div className="rb-state-card">
            <div className="rb-state-icon"><Icon name="globe" size={22} /></div>
            <div className="rb-state-title">{(siteMeta && siteMeta.name) || siteId}</div>
            <div className="rb-state-desc">
              当前无活动远程浏览会话。点击下方按钮将在服务器侧启动隔离的 Chromium 进程并打开该站点首页；刷新本页不会自动重复创建。
            </div>
            <div className="rb-state-actions">
              <Btn variant="primary" icon="play" onClick={handleStartSession}>启动会话</Btn>
            </div>
          </div>
        ) : null}

        {phase === 'conflict' ? (
          <div className="rb-state-card">
            <div className="rb-state-icon" data-tone="warn"><Icon name="alert" size={22} /></div>
            <div className="rb-state-title">会话已在其他窗口使用</div>
            <div className="rb-state-desc">
              每个远程浏览器会话仅允许一个活动控制端，不支持自动抢占。请返回原窗口继续操作，或关闭原窗口后重新检查。
            </div>
            <div className="rb-state-actions">
              <Btn variant="outline" icon="refresh" onClick={probeCurrent}>重新检查</Btn>
            </div>
          </div>
        ) : null}

        {phase === 'detached' ? (
          <div className="rb-state-card">
            <div className="rb-state-icon" data-tone="warn"><Icon name="clock" size={22} /></div>
            <div className="rb-state-title">连接已断开</div>
            <div className="rb-state-desc">
              远端会话将在断线保留窗口内暂停画面与输入，重连后不会自动重放之前的点击或提交操作。
            </div>
            <div className="rb-state-actions">
              <Btn variant="primary" icon="refresh" onClick={probeCurrent}>重新连接</Btn>
              {sessionId ? <Btn variant="destructive-outline" onClick={handleEndSession}>结束会话</Btn> : null}
            </div>
          </div>
        ) : null}

        {phase === 'ended' || phase === 'error' ? (
          <div className="rb-state-card">
            <div className="rb-state-icon" data-tone={phase === 'error' ? 'error' : 'warn'}>
              <Icon name={phase === 'error' ? 'alert' : 'stop'} size={22} />
            </div>
            <div className="rb-state-title">{phase === 'error' ? '无法打开远程浏览器' : '远程会话已结束'}</div>
            <div className="rb-state-desc">{phaseError || '可点击下方按钮重新启动新会话。'}</div>
            <div className="rb-state-actions">
              <Btn variant="primary" icon="play" onClick={handleStartSession}>启动新会话</Btn>
              <Btn variant="outline" icon="refresh" onClick={probeCurrent}>重新检查</Btn>
            </div>
          </div>
        ) : null}

        {/* 空闲即将到期阻断提醒（§5.4 / A09） */}
        {idleWarning ? (
          <div className="rb-overlay" role="dialog" aria-modal="true" aria-label="会话即将空闲到期">
            <div className="rb-modal">
              <div style={{ fontWeight: 600, fontSize: 15 }}>远程浏览器会话即将空闲到期</div>
              <div className="rb-modal-body">
                为释放服务器浏览器资源，若不继续操作，会话将在约 {idleWarning.remainingSec || 60} 秒后自动关闭并清理临时数据。当前已暂停转发页面输入。
              </div>
              <div className="rb-modal-foot">
                <Btn variant="destructive-outline" onClick={handleEndSession}>结束会话</Btn>
                <Btn variant="primary" icon="check" onClick={() => {
                  sendControl({ type: 'continue', epoch: epochRef.current });
                  setIdleWarning(null);
                }}>继续会话</Btn>
              </div>
            </div>
          </div>
        ) : null}

        {/* 远端网页 JS 对话框（§7.1） */}
        {dialog ? (
          <div className="rb-overlay" role="dialog" aria-modal="true" aria-label="远端网页提示">
            <div className="rb-modal">
              <div style={{ fontWeight: 600, fontSize: 15 }}>远端页面对话框（{dialog.kind}）</div>
              <div className="rb-modal-origin">来源：{dialog.origin || '当前站点'}</div>
              <div className="rb-modal-body">{dialog.message}</div>
              {dialog.kind === 'prompt' ? (
                <input
                  className="input"
                  type="text"
                  value={dialogPrompt}
                  onChange={(e) => setDialogPrompt(e.target.value)}
                />
              ) : null}
              <div className="rb-modal-foot">
                {dialog.kind !== 'alert' ? (
                  <Btn variant="outline" onClick={() => {
                    sendControl({ type: 'dialogResponse', dialogId: dialog.dialogId, tabId: dialog.tabId, accept: false });
                    setDialog(null);
                  }}>取消</Btn>
                ) : null}
                <Btn variant="primary" onClick={() => {
                  sendControl({
                    type: 'dialogResponse',
                    dialogId: dialog.dialogId,
                    tabId: dialog.tabId,
                    accept: true,
                    promptText: dialog.kind === 'prompt' ? dialogPrompt : undefined,
                  });
                  setDialog(null);
                }}>确定</Btn>
              </div>
            </div>
          </div>
        ) : null}

        {/* 受控文件传输抽屉（M2） */}
        {drawerOpen ? (
          <div className="rb-transfer-drawer">
            <div className="rb-transfer-head">
              <span>受控文件传输</span>
              <Btn size="sm" variant="ghost" icon="x" onClick={() => setDrawerOpen(false)} />
            </div>
            <div className="rb-transfer-list">
              {transfers.length === 0 ? (
                <div style={{ color: 'var(--muted-fg)', padding: '12px 0', textAlign: 'center' }}>
                  暂无文件传输记录
                </div>
              ) : transfers.map((tr) => (
                <div className="rb-transfer-row" key={tr.transferId}>
                  <div style={{ display: 'flex', justifyContent: 'space-between', gap: 6 }}>
                    <strong style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{tr.filename}</strong>
                    <Badge tone={tr.stage === 'ready' || tr.stage === 'delivered' ? 'success' : 'info'}>{tr.stage}</Badge>
                  </div>
                  <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', color: 'var(--muted-fg)' }}>
                    <span>{tr.bytesTotal ? `${tr.bytesDone} / ${tr.bytesTotal} B` : `${tr.bytesDone} B`}</span>
                    {tr.direction === 'download' && tr.stage === 'ready' && sessionId ? (
                      <a href={remoteBrowserDownloadUrl(sessionId, tr.transferId)} download={tr.filename}>保存到本地</a>
                    ) : null}
                    {(tr.stage === 'uploading' || tr.stage === 'downloading') ? (
                      <Btn size="sm" variant="ghost" onClick={() => sendControl({ type: 'cancelTransfer', transferId: tr.transferId })}>取消</Btn>
                    ) : null}
                  </div>
                </div>
              ))}
            </div>
          </div>
        ) : null}
      </main>

      {/* 底部状态与控制栏 */}
      <footer className="rb-statusbar">
        <div className="rb-statusbar-left">
          <Badge tone="primary">站点范围 · {(siteMeta && siteMeta.name) || siteId}</Badge>
          {caps.allowUpload || caps.allowDownload ? (
            <Btn size="sm" variant="ghost" icon="download" onClick={() => setDrawerOpen((v) => !v)}>
              文件传输{transfers.length ? ` (${transfers.length})` : ''}
            </Btn>
          ) : (
            <span style={{ color: 'var(--muted-fg)' }}>文件传输已禁用</span>
          )}
        </div>
        <div className="rb-statusbar-right">
          <Btn
            size="sm"
            variant="destructive-outline"
            icon="stop"
            disabled={!sessionId}
            onClick={handleEndSession}
          >结束会话</Btn>
        </div>
      </footer>
    </div>
  );
}
