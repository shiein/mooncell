// Mooncell — 轻量远程浏览器独立全屏工作台骨架（§5.4 / §7 / §8）
//
// 关键约束（请勿破坏）：
//   1. 挂载/刷新只调用 GET /sessions/current；返回 204 展示「启动会话」，绝不隐式创建进程（§7.1 / A08）。
//   2. 挂载期间 App.jsx 已跳过全局 touchSession 与 5s 应用轮询，仅由服务端可信交互节流续期（§5.4 / A09）。
//   3. 图像经 createImageBitmap 异步解码并在绘制前复核 (epoch, seq)，绘制后立即 bitmap.close()（§7.2）。
//   4. 任何受限能力（上传/下载/剪贴板）未开启时必须禁用入口并给出清晰提示（§8）。
import React from 'react';
import { Btn, Badge, Icon, Spinner, toast, confirmDialog, copyText } from '../components/primitives.jsx';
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

function remoteModifiersOf(e) {
  return (e.altKey ? 1 : 0) | (e.ctrlKey ? 2 : 0) | (e.metaKey ? 4 : 0) | (e.shiftKey ? 8 : 0);
}

function shouldUseLocalBrowserShortcut(e) {
  const key = String(e.key || '').toLowerCase();
  if ((e.ctrlKey || e.metaKey) && ['r', 't', 'w', 'l', 'n', 'q', 'p'].includes(key)) return true;
  if ((e.ctrlKey || e.metaKey) && e.shiftKey && ['i', 'j', 'c'].includes(key)) return true;
  return key === 'f5' || key === 'f11' || key === 'f12';
}

function keyboardTextFor(e) {
  const key = String(e.key || '');
  if (key === 'Enter') return '\r';
  if (key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey) return key;
  return '';
}

function clipboardByteLength(text) {
  return new TextEncoder().encode(String(text || '')).length;
}

function clipboardCopyReasonText(reason) {
  switch (reason) {
    case 'empty_selection': return '远端当前没有已选择的文本';
    case 'sensitive_input': return '密码框或隐藏输入不允许复制';
    case 'cross_frame_focus': return '焦点位于嵌入框架，无法确认安全选区';
    case 'unsupported_input': return '当前控件不支持受控复制';
    case 'too_large': return '选中内容超过 16 KiB 纯文本上限';
    case 'unfocused_document': return '远端文档焦点状态不明确，已拒绝复制';
    case 'document_changed': return '远端文档已切换，复制结果已作废';
    default: return '无法确认远端选区，已拒绝复制';
  }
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
  const [idleContinuePending, setIdleContinuePending] = React.useState(false);
  const [idleNow, setIdleNow] = React.useState(() => Date.now());
  const [dialog, setDialog] = React.useState(null); // {dialogId, tabId, kind, origin, message, defaultPrompt}
  const [dialogPrompt, setDialogPrompt] = React.useState('');
  const [transfers, setTransfers] = React.useState([]);
  const [drawerOpen, setDrawerOpen] = React.useState(false);
  const [pasteFallbackOpen, setPasteFallbackOpen] = React.useState(false);
  const [pasteFallbackText, setPasteFallbackText] = React.useState('');

  const stageRef = React.useRef(null);
  const canvasRef = React.useRef(null);
  const imeFloatRef = React.useRef(null);
  const wsRef = React.useRef(null);
  const epochRef = React.useRef(0);
  const lastSeqRef = React.useRef(0);
  const viewportRef = React.useRef({ width: 1366, height: 768 });
  const composingRef = React.useRef(false);
  const phaseRef = React.useRef(phase);
  const activeTabIdRef = React.useRef(activeTabId);
  const zoomRef = React.useRef(zoom);
  const sendControlRef = React.useRef(null);
  const pressedKeysRef = React.useRef(new Map());
  const pressedButtonsRef = React.useRef(0);
  const lastPointerRef = React.useRef(null);
  const moveStateRef = React.useRef({ timer: null, lastSentAt: 0, pending: null });
  const wheelStateRef = React.useRef({ timer: null, dx: 0, dy: 0, x: 0, y: 0, modifiers: 0, tabId: '', epoch: 0 });
  const imeDedupRef = React.useRef({ text: '', at: 0 });

  const supportsBitmap = typeof window !== 'undefined' && typeof window.createImageBitmap === 'function';
  const activeTab = tabs.find((t) => t.tabId === activeTabId) || tabs[0] || null;
  const caps = (limits && limits.capabilities) || (siteMeta && siteMeta.capabilities) || {};

  React.useEffect(() => { phaseRef.current = phase; }, [phase]);
  React.useEffect(() => { activeTabIdRef.current = activeTabId; }, [activeTabId]);
  React.useEffect(() => { zoomRef.current = zoom; }, [zoom]);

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
    const dsf = Math.max(1, Math.min(2, window.devicePixelRatio || 1));
    viewportRef.current = { width: w, height: h, deviceScaleFactor: dsf };
    return { width: w, height: h, deviceScaleFactor: dsf };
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

  React.useEffect(() => {
    sendControlRef.current = sendControl;
  }, [sendControl]);

  React.useEffect(() => {
    if (!idleWarning) return undefined;
    setIdleNow(Date.now());
    const timer = window.setInterval(() => setIdleNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [idleWarning]);

  const sendControlDirect = React.useCallback((payload) => {
    const fn = sendControlRef.current;
    return fn ? fn(payload) : false;
  }, []);

  const flushPointerMove = React.useCallback(() => {
    const st = moveStateRef.current;
    if (st.timer) {
      clearTimeout(st.timer);
      st.timer = null;
    }
    const pending = st.pending;
    st.pending = null;
    if (!pending) return;
    if (pending.epoch !== epochRef.current || pending.tabId !== activeTabIdRef.current) return;
    st.lastSentAt = performance.now();
    sendControlDirect({
      type: 'pointer',
      tabId: pending.tabId,
      epoch: pending.epoch,
      action: 'move',
      button: 0,
      buttons: pending.buttons,
      x: pending.x,
      y: pending.y,
      modifiers: pending.modifiers,
    });
  }, [sendControlDirect]);

  const sendPointerMoveThrottled = React.useCallback((sample) => {
    const st = moveStateRef.current;
    const now = performance.now();
    st.pending = sample;
    if (!st.timer && now - st.lastSentAt >= 33) {
      flushPointerMove();
      return;
    }
    if (!st.timer) {
      st.timer = setTimeout(flushPointerMove, Math.max(4, 33 - (now - st.lastSentAt)));
    }
  }, [flushPointerMove]);

  const flushWheel = React.useCallback(() => {
    const st = wheelStateRef.current;
    if (st.timer) {
      clearTimeout(st.timer);
      st.timer = null;
    }
    if (!st.dx && !st.dy) return;
    const dx = Math.max(-2400, Math.min(2400, st.dx));
    const dy = Math.max(-2400, Math.min(2400, st.dy));
    st.dx = 0;
    st.dy = 0;
    if (st.epoch !== epochRef.current || st.tabId !== activeTabIdRef.current) return;
    sendControlDirect({
      type: 'wheel',
      tabId: st.tabId,
      epoch: st.epoch,
      x: st.x,
      y: st.y,
      deltaX: dx,
      deltaY: dy,
      modifiers: st.modifiers,
    });
  }, [sendControlDirect]);

  const releaseAllInputs = React.useCallback(() => {
    if (phaseRef.current !== 'active') return;
    const tabId = activeTabIdRef.current;
    const epoch = epochRef.current;
    pressedKeysRef.current.forEach((item) => {
      sendControlDirect({
        type: 'key',
        tabId,
        epoch,
        action: 'up',
        key: item.key,
        code: item.code,
        windowsVirtualKeyCode: item.keyCode,
        modifiers: item.modifiers,
      });
    });
    pressedKeysRef.current.clear();

    let buttons = pressedButtonsRef.current;
    const pt = lastPointerRef.current || {
      x: Math.round((viewportRef.current.width || 1) / 2),
      y: Math.round((viewportRef.current.height || 1) / 2),
    };
    [
      [1, 0],
      [2, 2],
      [4, 1],
    ].forEach(([bit, button]) => {
      if ((buttons & bit) === 0) return;
      buttons &= ~bit;
      sendControlDirect({
        type: 'pointer',
        tabId,
        epoch,
        action: 'up',
        button,
        buttons,
        clickCount: 1,
        x: pt.x,
        y: pt.y,
      });
    });
    pressedButtonsRef.current = 0;
  }, [sendControlDirect]);

  const sendKeyEvent = React.useCallback((action, e) => {
    const native = e.nativeEvent || e;
    if (composingRef.current || native.isComposing) return false;
    if (shouldUseLocalBrowserShortcut(native)) return false;
    const key = String(native.key || '');
    if (!key) return false;
    const code = String(native.code || '');
    const keyCode = native.keyCode || 0;
    const modifiers = remoteModifiersOf(native);
    const pressedId = code || key;
    if (action === 'down') {
      pressedKeysRef.current.set(pressedId, { key, code, keyCode, modifiers });
      // Tab 后远端焦点位置不再能由最近一次点击可靠推断；展示固定输入条，
      // 让中文组合输入有一个始终可见且位置确定的本地桥接入口（§7.3）。
      if (key === 'Tab') setShowImeBar(true);
    } else {
      pressedKeysRef.current.delete(pressedId);
    }
    return sendControlDirect({
      type: 'key',
      tabId: activeTabIdRef.current,
      epoch: epochRef.current,
      action,
      key,
      code,
      text: action === 'down' ? keyboardTextFor(native) : '',
      windowsVirtualKeyCode: keyCode,
      autoRepeat: !!native.repeat,
      modifiers,
    });
  }, [sendControlDirect]);

  const commitIMEText = React.useCallback((text) => {
    const value = String(text || '');
    if (!value) return false;
    const now = performance.now();
    const last = imeDedupRef.current;
    if (last.text === value && now - last.at < 120) return false;
    imeDedupRef.current = { text: value, at: now };
    return sendControlDirect({
      type: 'ime',
      tabId: activeTabIdRef.current,
      epoch: epochRef.current,
      text: value,
    });
  }, [sendControlDirect]);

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
          case 'ready': {
            epochRef.current = msg.epoch || 1;
            lastSeqRef.current = 0;
            if (msg.viewport) viewportRef.current = msg.viewport;
            if (msg.capabilities) setLimits((prev) => ({ ...prev, capabilities: msg.capabilities }));
            if (Array.isArray(msg.tabs)) setTabs(msg.tabs);
            if (msg.activeTabId) setActiveTabId(msg.activeTabId);
            const measured = measureViewport();
            const remote = msg.viewport || {};
            if (measured.width !== remote.width || measured.height !== remote.height ||
                Math.abs((measured.deviceScaleFactor || 1) - (remote.deviceScaleFactor || 1)) > 0.01) {
              setTimeout(() => {
                sendControlDirect({
                  type: 'resize',
                  epoch: epochRef.current,
                  zoom: zoomRef.current / 100,
                  viewport: measured,
                });
              }, 0);
            }
            break;
          }
          case 'tabs':
            if (msg.epoch && msg.epoch > epochRef.current) {
              epochRef.current = msg.epoch;
              lastSeqRef.current = 0;
              clearCanvas();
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
            setIdleContinuePending(false);
            break;
          case 'idleContinue':
            setIdleContinuePending(false);
            setIdleWarning(null);
            break;
          case 'clipboard': {
            if (msg.epoch && msg.epoch !== epochRef.current) break;
            if (msg.activeTabId && msg.activeTabId !== activeTabIdRef.current) break;
            if (msg.text) {
              copyText(msg.text).then((ok) => {
                if (ok) {
                  toast('已复制远端选区纯文本', { tone: 'success', icon: 'copy' });
                } else {
                  toast('浏览器拒绝写入本地剪贴板；远端内容不会被自动保留', { tone: 'error', icon: 'alert' });
                }
              }).catch(() => {
                toast('浏览器拒绝写入本地剪贴板；远端内容不会被自动保留', { tone: 'error', icon: 'alert' });
              });
            } else {
              toast(clipboardCopyReasonText(msg.reason), { tone: 'info', icon: 'copy' });
            }
            break;
          }
          case 'notice':
            if (msg.text) {
              toast(msg.text, { tone: 'info', icon: 'alert' });
            }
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
            setIdleContinuePending(false);
            if (msg.error && msg.error.code !== 'STALE_EPOCH') {
              toast(friendlyRemoteBrowserError(msg.error), { tone: 'error', icon: 'alert' });
            }
            break;
          case 'closed':
            clearCanvas();
            setIdleWarning(null);
            setIdleContinuePending(false);
            setDialog(null);
            setSessionId(null);
            pressedKeysRef.current.clear();
            pressedButtonsRef.current = 0;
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
      pressedKeysRef.current.clear();
      pressedButtonsRef.current = 0;
      setPhase((cur) => (cur === 'ended' || cur === 'error' ? cur : 'detached'));
    };
  }, [clearCanvas, measureViewport, sendControlDirect, supportsBitmap]);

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
      const moveState = moveStateRef.current;
      if (moveState.timer) clearTimeout(moveState.timer);
      const wheelState = wheelStateRef.current;
      if (wheelState.timer) clearTimeout(wheelState.timer);
      if (wsRef.current) {
        try { wsRef.current.close(); } catch (_) {}
        wsRef.current = null;
      }
    };
  }, [probeCurrent]);

  React.useEffect(() => {
    const el = stageRef.current;
    if (!el || typeof ResizeObserver === 'undefined') return undefined;
    let timer = null;
    const notify = () => {
      timer = null;
      if (phaseRef.current !== 'active' || document.hidden) return;
      const prev = viewportRef.current || {};
      const vp = measureViewport();
      if (vp.width === prev.width && vp.height === prev.height &&
          Math.abs((vp.deviceScaleFactor || 1) - (prev.deviceScaleFactor || 1)) < 0.01) {
        return;
      }
      sendControlDirect({
        type: 'resize',
        epoch: epochRef.current,
        zoom: zoomRef.current / 100,
        viewport: vp,
      });
    };
    const observer = new ResizeObserver(() => {
      if (timer) clearTimeout(timer);
      timer = setTimeout(notify, 160);
    });
    observer.observe(el);
    return () => {
      if (timer) clearTimeout(timer);
      observer.disconnect();
    };
  }, [measureViewport, sendControlDirect]);

  React.useEffect(() => {
    let resumeTimer = null;
    const sendStreamControl = (action) => {
      sendControlDirect({
        type: 'tab',
        tabId: activeTabIdRef.current,
        epoch: epochRef.current,
        action,
      });
    };
    const onVisibility = () => {
      if (phaseRef.current !== 'active') return;
      if (document.hidden) {
        releaseAllInputs();
        sendStreamControl('pauseStream');
        return;
      }
      sendStreamControl('resumeStream');
      if (resumeTimer) clearTimeout(resumeTimer);
      resumeTimer = setTimeout(() => {
        if (phaseRef.current !== 'active') return;
        const prev = { ...(viewportRef.current || {}) };
        const measured = measureViewport();
        if (measured.width === prev.width && measured.height === prev.height &&
            Math.abs((measured.deviceScaleFactor || 1) - (prev.deviceScaleFactor || 1)) < 0.01) {
          return;
        }
        sendControlDirect({
          type: 'resize',
          epoch: epochRef.current,
          zoom: zoomRef.current / 100,
          viewport: measured,
        });
      }, 120);
    };
    const onWindowBlur = () => {
      releaseAllInputs();
    };
    document.addEventListener('visibilitychange', onVisibility);
    window.addEventListener('blur', onWindowBlur);
    return () => {
      if (resumeTimer) clearTimeout(resumeTimer);
      document.removeEventListener('visibilitychange', onVisibility);
      window.removeEventListener('blur', onWindowBlur);
    };
  }, [measureViewport, releaseAllInputs, sendControlDirect]);

  React.useEffect(() => {
    const timer = setInterval(() => {
      if (phaseRef.current === 'active' && !document.hidden) {
        sendControlDirect({ type: 'ping', epoch: epochRef.current });
      }
    }, 15000);
    return () => clearInterval(timer);
  }, [sendControlDirect]);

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
      // DELETE 失败时保留本地连接状态，让用户可以重试或重新检查；
      // 不能把仍存在的服务端会话伪装成已经结束。
      return;
    }
    if (wsRef.current) {
      try { wsRef.current.close(); } catch (_) {}
      wsRef.current = null;
    }
    clearCanvas();
    setIdleWarning(null);
    setIdleContinuePending(false);
    setDialog(null);
    setSessionId(null);
    setTabs([]);
    setPhase('ended');
    setPhaseError('会话已由用户主动结束');
  };

  const handleRemoteCopy = React.useCallback(() => {
    if (phaseRef.current !== 'active' || !caps.allowClipboard) return false;
    const ok = sendControlDirect({
      type: 'clipboardCopy',
      tabId: activeTabIdRef.current,
      epoch: epochRef.current,
    });
    if (!ok) toast('远程连接不可用，无法复制远端选区', { tone: 'error', icon: 'alert' });
    return ok;
  }, [caps.allowClipboard, sendControlDirect]);

  const sendPlainTextPaste = React.useCallback((text) => {
    const value = String(text || '');
    if (!value) {
      toast('本地剪贴板为空，没有可粘贴文本', { tone: 'info', icon: 'paste' });
      return false;
    }
    if (clipboardByteLength(value) > 16 * 1024) {
      toast('粘贴内容超过 16 KiB 纯文本上限，未发送到远端', { tone: 'error', icon: 'alert' });
      return false;
    }
    const ok = sendControlDirect({
      type: 'clipboardPaste',
      tabId: activeTabIdRef.current,
      epoch: epochRef.current,
      text: value,
    });
    if (!ok) {
      toast('远程连接不可用，粘贴未发送', { tone: 'error', icon: 'alert' });
      return false;
    }
    setPasteFallbackOpen(false);
    setPasteFallbackText('');
    toast('粘贴文本已发送到远端当前焦点', { tone: 'success', icon: 'paste' });
    return true;
  }, [sendControlDirect]);

  const handleRemotePaste = React.useCallback(async () => {
    if (phaseRef.current !== 'active' || !caps.allowClipboard) return;
    if (navigator.clipboard && typeof navigator.clipboard.readText === 'function') {
      try {
        const text = await navigator.clipboard.readText();
        sendPlainTextPaste(text);
        return;
      } catch (_) {
        // 浏览器拒绝 direct clipboard-read 时，不后台重试；退到用户显式粘贴/输入确认框。
      }
    }
    setPasteFallbackText('');
    setPasteFallbackOpen(true);
  }, [caps.allowClipboard, sendPlainTextPaste]);

  // TODO(devin)[M2.2]: wire upload file chooser, download progress/cancel (§8).

  const handleCanvasPointer = (action) => (e) => {
    if (phase !== 'active' || idleWarning) return;
    const pt = canvasPointToRemoteCSS(e.clientX, e.clientY, canvasRef.current, viewportRef.current);
    if (!pt) return;
    lastPointerRef.current = pt;
    const modifiers = remoteModifiersOf(e.nativeEvent || e);

    if (action === 'move') {
      sendPointerMoveThrottled({
        tabId: activeTabId,
        epoch: epochRef.current,
        x: pt.x,
        y: pt.y,
        buttons: e.buttons || 0,
        modifiers,
      });
      return;
    }

    flushPointerMove();
    if (action === 'down') {
      const stageRect = stageRef.current && stageRef.current.getBoundingClientRect();
      if (stageRect) {
        setImePos({ x: e.clientX - stageRect.left, y: e.clientY - stageRect.top });
      }
      if (imeFloatRef.current) imeFloatRef.current.focus();
      if (e.currentTarget && e.currentTarget.setPointerCapture) {
        try { e.currentTarget.setPointerCapture(e.pointerId); } catch (_) {}
      }
    }
    if (action === 'up' && e.currentTarget && e.currentTarget.releasePointerCapture) {
      try { e.currentTarget.releasePointerCapture(e.pointerId); } catch (_) {}
    }
    pressedButtonsRef.current = e.buttons || 0;
    sendControl({
      type: 'pointer',
      tabId: activeTabId,
      epoch: epochRef.current,
      action,
      button: e.button || 0,
      buttons: e.buttons || 0,
      clickCount: e.detail || 1,
      x: pt.x,
      y: pt.y,
      modifiers,
    });
  };

  const handleCanvasPointerCancel = () => {
    releaseAllInputs();
  };

  const handleCanvasWheel = (e) => {
    if (phase !== 'active' || idleWarning) return;
    e.preventDefault();
    const pt = canvasPointToRemoteCSS(e.clientX, e.clientY, canvasRef.current, viewportRef.current);
    if (!pt) return;
    flushPointerMove();
    lastPointerRef.current = pt;
    let scale = 1;
    if (e.deltaMode === 1) scale = 32;
    if (e.deltaMode === 2) scale = Math.max(viewportRef.current.width || 800, viewportRef.current.height || 600);
    const st = wheelStateRef.current;
    st.dx += (e.deltaX || 0) * scale;
    st.dy += (e.deltaY || 0) * scale;
    st.x = pt.x;
    st.y = pt.y;
    st.modifiers = remoteModifiersOf(e.nativeEvent || e);
    st.tabId = activeTabIdRef.current;
    st.epoch = epochRef.current;
    if (!st.timer) {
      st.timer = setTimeout(flushWheel, 40);
    }
  };

  const handleKeyAction = (action) => (e) => {
    if (phase !== 'active' || idleWarning) return;
    const native = e.nativeEvent || e;
    const lowerKey = String(native.key || '').toLowerCase();
    if (action === 'down' && (native.ctrlKey || native.metaKey) && !native.altKey && !native.shiftKey) {
      if (lowerKey === 'c' && caps.allowClipboard) {
        e.preventDefault();
        handleRemoteCopy();
        return;
      }
      if (lowerKey === 'v' && caps.allowClipboard) {
        e.preventDefault();
        handleRemotePaste();
        return;
      }
    }
    if (sendKeyEvent(action, e)) {
      e.preventDefault();
    }
  };

  const handleIMECompositionEnd = (e) => {
    composingRef.current = false;
    const text = e.data || e.currentTarget.value;
    e.currentTarget.value = '';
    commitIMEText(text);
  };

  const handleIMEInput = (e) => {
    if (composingRef.current) return;
    const text = e.currentTarget.value;
    if (!text) return;
    e.currentTarget.value = '';
    commitIMEText(text);
  };

  const handleIMEBeforeInput = (e) => {
    const native = e.nativeEvent || e;
    if (native.inputType === 'insertCompositionText' && !composingRef.current && native.data) {
      commitIMEText(native.data);
    }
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

  const idleRemainingSec = idleWarning
    ? Math.max(0, Math.ceil((idleWarning.deadlineUnixMs - idleNow) / 1000))
    : 0;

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
            data-plain={activeTab && activeTab.isPlainHttp ? 'true' : 'false'}
            title={activeTab && activeTab.isPlainHttp ? '该业务站点为运维显式放行的 HTTP 明文站' : 'HTTPS 加密连接'}
          >
            <Icon name={activeTab && activeTab.isPlainHttp ? 'alert' : 'lock'} size={13} />
            {activeTab && activeTab.isPlainHttp ? 'HTTP' : ''}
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
            title={caps.allowClipboard ? '复制远端选区纯文本（≤16KiB，Ctrl/⌘+C）' : '该站点未启用剪贴板能力'}
            disabled={phase !== 'active' || !caps.allowClipboard}
            onClick={handleRemoteCopy}
          />
          <Btn
            size="sm"
            variant="outline"
            icon="paste"
            title={caps.allowClipboard ? '粘贴本地纯文本到远端焦点（≤16KiB，Ctrl/⌘+V）' : '该站点未启用剪贴板能力'}
            disabled={phase !== 'active' || !caps.allowClipboard}
            onClick={handleRemotePaste}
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
              onPointerMove={handleCanvasPointer('move')}
              onPointerLeave={(e) => { if (e.buttons) releaseAllInputs(); }}
              onPointerCancel={handleCanvasPointerCancel}
              onWheel={handleCanvasWheel}
              onKeyDown={handleKeyAction('down')}
              onKeyUp={handleKeyAction('up')}
              onContextMenu={(e) => e.preventDefault()}
            />
            <textarea
              ref={imeFloatRef}
              className="rb-ime-float"
              aria-label="中文输入法桥接"
              style={imePos ? { left: imePos.x, top: imePos.y } : { left: 8, top: 8 }}
              onKeyDown={handleKeyAction('down')}
              onKeyUp={handleKeyAction('up')}
              onBeforeInput={handleIMEBeforeInput}
              onInput={handleIMEInput}
              onCompositionStart={() => { composingRef.current = true; }}
              onCompositionEnd={handleIMECompositionEnd}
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
                为释放服务器浏览器资源，若不继续操作，会话将在约 {idleRemainingSec} 秒后自动关闭并清理临时数据。当前已暂停转发页面输入。
              </div>
              <div className="rb-modal-foot">
                <Btn variant="destructive-outline" onClick={handleEndSession}>结束会话</Btn>
                <Btn
                  variant="primary"
                  icon="check"
                  disabled={idleContinuePending}
                  onClick={() => {
                    if (sendControl({ type: 'continue', epoch: epochRef.current })) {
                      setIdleContinuePending(true);
                    }
                  }}
                >{idleContinuePending ? '确认中…' : '继续会话'}</Btn>
              </div>
            </div>
          </div>
        ) : null}

        {/* 本地剪贴板读取被拒绝时的显式手工粘贴确认框；不做后台同步（§8） */}
        {pasteFallbackOpen ? (
          <div className="rb-overlay" role="dialog" aria-modal="true" aria-label="确认粘贴纯文本">
            <div className="rb-modal">
              <div style={{ fontWeight: 600, fontSize: 15 }}>粘贴本地纯文本到远端</div>
              <div className="rb-modal-body">
                浏览器未授权直接读取本地剪贴板。请把要发送的纯文本显式粘贴到下面输入框；内容仅在你点击“粘贴到远端”后发送一次，不会后台同步。
              </div>
              <textarea
                className="rb-paste-textarea"
                value={pasteFallbackText}
                autoFocus
                onChange={(e) => setPasteFallbackText(e.target.value)}
                placeholder="在此粘贴或输入纯文本（≤16KiB）"
              />
              <div className="rb-modal-foot">
                <Btn variant="outline" onClick={() => { setPasteFallbackOpen(false); setPasteFallbackText(''); }}>取消</Btn>
                <Btn
                  variant="primary"
                  icon="paste"
                  disabled={!pasteFallbackText || clipboardByteLength(pasteFallbackText) > 16 * 1024}
                  onClick={() => sendPlainTextPaste(pasteFallbackText)}
                >粘贴到远端</Btn>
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
