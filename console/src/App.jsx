// Mooncell — 根组件:全局 Store + 路由 + 主题
import React from 'react';
import { useTweaks } from './lib/tweaks.js';
import {
  MCStore, INITIAL_APPS, INITIAL_RELEASES, INITIAL_BACKUPS, INITIAL_CABINET, INITIAL_AUDIT,
  tsDir, MC_DAY, fmtBytes,
} from './lib/data.js';
import { ToastHost, ConfirmHost, toast } from './components/primitives.jsx';
import { AppAgentRecoveryDialog, AppUnlockDialog } from './components/AppUnlockDialog.jsx';
import { Shell } from './components/Shell.jsx';
import { LoginPage } from './pages/Login.jsx';
import { OverviewPage, CabinetPage, AuditPage } from './pages/Overview.jsx';
import { AppsPage } from './pages/Apps.jsx';
import { AppDetailPage } from './pages/AppDetail.jsx';
const UsersPage = React.lazy(() => import('./pages/Users.jsx').then((m) => ({ default: m.UsersPage })));
const AgentsPage = React.lazy(() => import('./pages/Agents.jsx').then((m) => ({ default: m.AgentsPage })));
const SystemPage = React.lazy(() => import('./pages/System.jsx').then((m) => ({ default: m.SystemPage })));
import { DataResourcesPage } from './pages/DataResources.jsx';
const DataWorkspacePage = React.lazy(() => import('./pages/DataWorkspace.jsx').then((m) => ({ default: m.DataWorkspacePage })));
import { ServerResourcesPage } from './pages/ServerResources.jsx';
const ServerWorkspacePage = React.lazy(() => import('./pages/ServerWorkspace.jsx').then((m) => ({ default: m.ServerWorkspacePage })));
// 数据集成按需加载：画布库只在进入该模块时下载
const EtlModule = React.lazy(() => import('./etl/EtlModule.jsx').then((m) => ({ default: m.EtlModule })));
// 轻量远程浏览器按需加载：站点列表与独立全屏工作台
const RemoteBrowserPage = React.lazy(() => import('./pages/RemoteBrowser.jsx').then((m) => ({ default: m.RemoteBrowserPage })));
const BrowserWorkspacePage = React.lazy(() => import('./pages/BrowserWorkspace.jsx').then((m) => ({ default: m.BrowserWorkspacePage })));
import { logout as apiLogout, getSession, touchSession, hydrateData, putEntity, saveAppConfig, saveAppTags, deleteEntity, appDelete, appTrashRestore, appOperationLock, listAppConfigs, setUnauthorizedHandler, removeCabinetFile, setCabinetFilePublic, setAppLifecycle } from './lib/api.js';

const TWEAK_DEFAULTS = {
  "dark": false,
  "logFs": 12,
};

// 初始化与导航使用显式的会话权限，路由规则本身与组件状态无关。
function clampRoute(route, role, features) {
  if (!route) return { page: "apps" };
  if (route.page === "server-operations" && !features.serverOperations) {
    return { page: role === "admin" ? "overview" : "apps" };
  }
  if (route.page === "remote-browser" && !features.remoteBrowser) {
    return { page: role === "admin" ? "overview" : "apps" };
  }
  const etlRoute = ["etl", "etl-designer", "etl-run"].includes(route.page);
  if (etlRoute && !features.etl) {
    return { page: role === "admin" ? "overview" : "apps" };
  }
  if (role && role !== "admin" && !etlRoute &&
      !["apps", "app-detail", "data-resources", "data-workspace", "server-operations", "remote-browser"].includes(route.page)) {
    return { page: "apps" };
  }
  return route;
}

function App() {
  const [t, setTweak] = useTweaks(TWEAK_DEFAULTS);
  React.useEffect(() => {
    document.documentElement.setAttribute("data-theme", t.dark ? "dark" : "light");
    document.documentElement.style.setProperty("--console-fs", t.logFs + "px");
  }, [t.dark, t.logFs]);

  // ---- session & view ----
  // 会话由后端 httpOnly cookie 维持;挂载时向 /api/session 查询当前登录态。
  const [session, setSession] = React.useState(null);
  const [role, setRole] = React.useState("admin");
  const [view, setView] = React.useState("login");
  const sessionRestore = React.useRef(null);
  const [unlockRequest, setUnlockRequest] = React.useState(null);
  const unlockPending = React.useRef(null);
  const finishUnlock = (ok) => {
    const request = unlockPending.current;
    unlockPending.current = null;
    setUnlockRequest(null);
    if (request && ok) patchAppLocal(request.app.id, { operationUnlocked: true });
    request?.resolve(ok);
  };
  React.useEffect(() => {
    if (!session && unlockPending.current) finishUnlock(false);
  }, [session]);
  // features 来自 /api/session 与 /api/login；开关未加载前 fail-closed
  const [features, setFeatures] = React.useState({ serverOperations: false });
  const user = session || "admin";

  // 独立工作台 hash：/#/server-operations/{id} 与 /#/remote-browser/{siteId} — 不写入 mc_route
  const parseWorkspaceHash = () => {
    const h = (typeof location !== "undefined" && location.hash) || "";
    const sm = h.match(/^#\/server-operations\/([^/?#]+)/);
    const bm = h.match(/^#\/remote-browser\/([^/?#]+)/);
    const safeDecode = (raw) => {
      try { return decodeURIComponent(raw); } catch (_) { return null; }
    };
    return {
      serverId: sm ? safeDecode(sm[1]) : null,
      browserSiteId: bm ? safeDecode(bm[1]) : null,
    };
  };
  const [workspaceResourceId, setWorkspaceResourceId] = React.useState(() => parseWorkspaceHash().serverId);
  const [remoteBrowserSiteId, setRemoteBrowserSiteId] = React.useState(() => parseWorkspaceHash().browserSiteId);
  React.useEffect(() => {
    const sync = () => {
      const next = parseWorkspaceHash();
      setWorkspaceResourceId(next.serverId);
      setRemoteBrowserSiteId(next.browserSiteId);
    };
    window.addEventListener("hashchange", sync);
    sync();
    return () => window.removeEventListener("hashchange", sync);
  }, []);

  // ---- route ----
  const [route, setRoute] = React.useState(() => {
    try { return JSON.parse(localStorage.getItem("mc_route")) || { page: "overview" }; }
    catch (e) { return { page: "overview" }; }
  });
  const nav = (page, opts = {}) => {
    const r = clampRoute({
      page,
      appId: opts.appId,
      tab: opts.tab || (page === "app-detail" ? (opts.tab || "overview") : undefined),
      resourceId: opts.resourceId,
      resource: opts.resource,
      workspace: opts.workspace,
      defId: opts.defId,
      node: opts.node,
      runId: opts.runId,
    }, role, features);
    setRoute(r);
    try {
      // 不把完整 resource 对象写入 localStorage（含敏感配置）
      // 服务器工作台使用独立 hash，不写 mc_route
      const persist = { ...r };
      delete persist.resource;
      delete persist.workspace;
      localStorage.setItem("mc_route", JSON.stringify(persist));
    } catch (e) {}
  };
  const resetSessionRoute = React.useCallback(() => {
    const next = { page: "apps" };
    setRoute(next);
    try { localStorage.setItem("mc_route", JSON.stringify(next)); } catch (e) {}
  }, []);

  React.useEffect(() => {
    const request = new AbortController();
    sessionRestore.current = request;
    getSession(request.signal).then((s) => {
      if (!request.signal.aborted && s) {
        const r = s.role || "viewer";
        const feat = s.features || { serverOperations: false };
        setSession(s.user);
        setRole(r);
        setFeatures(feat);
        setRoute((cur) => clampRoute(cur, r, feat));
        setView("console");
      }
    });
    return () => { request.abort(); };
  }, []);

  // 会话失效统一回登录页:任何请求 401(闲置 1h 超时 / 关浏览器后 cookie 失效)→ 清状态并提示重新登录。
  // 角色数据必须同步清空,否则同一浏览器切换账号时会短暂看到上一账号的应用/审计等缓存。
  React.useEffect(() => {
    setUnauthorizedHandler(() => {
      setSession((cur) => {
        if (cur) {
          setApps([]); setReleases([]); setBackups([]); setCabinet([]); setAudit([]);
          setBackupRevision({});
          setRole("viewer");
          setFeatures({ serverOperations: false });
          resetSessionRoute();
          setView("login");
          toast("会话已过期,请重新登录", { tone: "warn", icon: "alert" });
        }
        return null;
      });
    });
  }, [resetSessionRoute]);

  // 只让真实交互滑动续期；5 秒数据轮询、状态查询和其它后台请求只校验会话。
  // 远程浏览器独立工作台挂载时跳过此全局监听，改由服务端可信交互节流续期（§5.4 / A09）。
  React.useEffect(() => {
    if (!session || remoteBrowserSiteId) return;
    let lastTouch = 0;
    const onActivity = () => {
      const now = Date.now();
      if (now - lastTouch < 60_000) return;
      lastTouch = now;
      touchSession();
    };
    const events = ['pointerdown', 'keydown', 'wheel', 'touchstart'];
    for (const event of events) window.addEventListener(event, onActivity, { capture: true, passive: true });
    return () => {
      for (const event of events) window.removeEventListener(event, onActivity, { capture: true });
    };
  }, [session, remoteBrowserSiteId]);

  // 会话/角色就绪后同步钳制(含 localStorage 里的 admin-only 旧路由)。
  React.useEffect(() => {
    if (!session) return;
    setRoute((cur) => {
      const next = clampRoute(cur, role, features);
      if (next === cur || (next.page === cur.page && next.appId === cur.appId)) return cur;
      try { localStorage.setItem("mc_route", JSON.stringify(next)); } catch (e) {}
      return next;
    });
  }, [session, role, features]);

  // ---- domain state ----
  // 角色作用域数据默认空,登录后从后端权威水合。INITIAL_* 只作为 demo seed 发给后端,
  // 绝不在认证/ACL 数据尚未返回时直接渲染,避免账号切换时暴露上一账号或演示数据。
  const [apps, setApps] = React.useState([]);
  const [releases, setReleases] = React.useState([]);
  const [backups, setBackups] = React.useState([]);
  const [cabinet, setCabinet] = React.useState([]);
  const [audit, setAudit] = React.useState([]);
  const [backupRevision, setBackupRevision] = React.useState({});
  React.useEffect(() => {
    if (!session || remoteBrowserSiteId) return;
    let alive = true;
    // 每次会话身份/角色变化先 fail-closed 清空,再加载该身份可见的数据。
    setApps([]); setReleases([]); setBackups([]); setCabinet([]); setAudit([]);
    hydrateData({
      apps: INITIAL_APPS, releases: INITIAL_RELEASES, backups: INITIAL_BACKUPS,
      cabinet: INITIAL_CABINET, audit: INITIAL_AUDIT,
    }).then((data) => {
      if (!alive || !data) return;
      const byTimeDesc = (arr) => [...(arr || [])].sort((a, b) => (b.time || 0) - (a.time || 0));
      // 后端可达即以库为准(即便为空):空库必须清空 mock,否则生产环境会一直显示演示应用。
      setApps(data.apps || []); // apps 保持插入顺序
      setReleases(byTimeDesc(data.releases));
      setBackups(byTimeDesc(data.backups));
      setCabinet(byTimeDesc(data.cabinet));
      setAudit(byTimeDesc(data.audit));
    });
    return () => { alive = false; };
  }, [session, role, remoteBrowserSiteId]);

  // 周期性重拉应用列表:后台巡检更新的 status/pid、其他用户的增改删都会反映,不必重新登录。
  // 只覆盖 apps(不动 releases/audit 等视图,避免打断浏览);AppDetail 编辑用独立 draft,不受影响。
  // 落库均为"await 服务端确认后才更新本地",故此刷新读到的已是含本次改动的权威态,不会回退。
  React.useEffect(() => {
    if (!session || remoteBrowserSiteId) return;
    const request = new AbortController();
    let inFlight = false;
    const pollApps = async () => {
      if (document.hidden || inFlight) return;
      inFlight = true;
      try {
        const apps = await listAppConfigs(request.signal);
        if (!request.signal.aborted) setApps(apps);
      } catch (err) {
        if (!request.signal.aborted) console.warn("[apps] " + err.message);
      } finally {
        inFlight = false;
      }
    };
    const iv = setInterval(pollApps, 5000);
    document.addEventListener("visibilitychange", pollApps);
    return () => {
      clearInterval(iv);
      document.removeEventListener("visibilitychange", pollApps);
      request.abort();
    };
  }, [session, role, remoteBrowserSiteId]);

  // 镜像写:乐观更新已在前端完成,这里把结果落库(失败仅 console 告警,不打断 UI)。
  // app 走类型化校验入口(saveAppConfig),其余走通用 putEntity。
  const persist = (kind, obj) => {
    if (kind === "app") {
      return saveAppConfig(obj).then((res) => {
        if (res && res.error) { console.error("[persist] app", res.error); toast("配置落库被拒:" + res.error, { tone: "error", icon: "alert" }); }
        return res;
      });
    }
    return putEntity(kind, obj);
  };
  const remove = (kind, id) => deleteEntity(kind, id);

  // 审计为服务端只追加(真实操作经 Agent 时由 Console 权威 appendAudit;后端已禁止前端写 kind=audit)。
  // 前端 addAudit 只做乐观显示,不落库——演示/模拟操作的审计仅当次可见,刷新后以服务端权威记录为准。
  const addAudit = (action, target, result) => {
    const a = { id: "a" + Date.now() + Math.random(), time: Date.now(), user, action, target, result, ip: "192.168.10.2" };
    setAudit((s) => [a, ...s]);
  };
  const patchApp = (id, patch) => setApps((s) => s.map((a) => {
    if (a.id !== id) return a;
    const next = { ...a, ...patch };
    persist("app", next);
    return next;
  }));
  // patchAppLocal:仅更新本地显示,不落库。真机操作(部署/还原/启停)的 version/status 由 Console
  // 服务端权威落库(applyAppRuntimeState),前端不再重复 persist——刷新后以服务端记录为准。
  const patchAppLocal = (id, patch) => setApps((s) => s.map((a) => (a.id === id ? { ...a, ...patch } : a)));
  const applyAppLifecycle = (id, status) => patchAppLocal(id, {
    status: status.active ? "running" : "stopped",
    pid: status.active && status.pid && status.pid !== "0" ? (Number(status.pid) || status.pid) : null,
    uptime: status.active ? "刚刚" : "—",
    cpu: status.active && status.cpu ? status.cpu : "—",
    cpuHost: status.active && status.cpuHost ? status.cpuHost : "—",
    mem: status.active && status.mem ? status.mem : "—",
    lastCheck: Date.now(), lastCheckActive: status.active,
    ...(typeof status.javaLaunchApplied === "boolean" ? { javaLaunchApplied: status.javaLaunchApplied } : {}),
  });

  async function ensureAppUnlocked(app, action) {
    try {
      const status = await appOperationLock(app.id);
      patchAppLocal(app.id, { operationLocked: status.locked, operationUnlocked: status.unlocked,
        operationLockUnavailable: !!status.recoveryRequired });
      if (!status.locked || status.unlocked) return true;
      if (status.recoveryRequired && role !== "admin") {
        toast("当前 Agent 无法用于解锁，请联系管理员重新关联", { tone: "error", icon: "alert" });
        return false;
      }
      return new Promise((resolve) => {
        unlockPending.current?.resolve(false);
        const request = { app, action, resolve, recover: !!status.recoveryRequired };
        unlockPending.current = request;
        setUnlockRequest(request);
      });
    } catch (err) {
      toast(err.message, { tone: "error", icon: "alert" });
      return false;
    }
  }

  const store = {
    user, role, nav, route,
    apps, releases, backups, cabinet, audit, backupRevision,
    ensureAppUnlocked,
    async updateAppTags(id, tags) {
      patchAppLocal(id, { tags: await saveAppTags(id, tags) });
    },
    async lockApp(app) {
      try {
        const status = await appOperationLock(app.id, "lock", { method: "POST" });
        patchAppLocal(app.id, { operationLocked: status.locked, operationUnlocked: status.unlocked });
        if (status.locked) toast(`「${app.name}」已锁定`, { icon: "lock" });
      } catch (err) {
        toast(err.message, { tone: "error", icon: "alert" });
      }
    },
    async changeAppLock(app, disable) {
      try {
        const status = await appOperationLock(app.id, disable ? "lock" : "relock", { method: disable ? "DELETE" : "POST" });
        patchAppLocal(app.id, { operationLocked: status.locked, operationUnlocked: false });
        toast(disable ? "已取消应用锁定" : "当前会话已重新锁定", { icon: disable ? "lockOpen" : "lock" });
        return true;
      } catch (err) {
        toast(err.message, { tone: "error", icon: "alert" });
        return false;
      }
    },
    // 权限:
    // - admin/manage: 仅管理员(用户/Agent/系统/新建删除/改配置)
    // - write: 任意已登录(部署/还原/启停);细粒度应用 ACL 由服务端强制
    can: (perm) => {
      if (perm === "admin" || perm === "manage") return role === "admin";
      if (perm === "write") return !!role;
      return true;
    },

    // real:经 Agent 的真机部署。其审计由 Console 服务端权威落库;前端 addAudit 只乐观显示不落库。
    // 三态:success / rolledback(失败已回滚到旧版本)/ failed(失败且未能回滚)——不坍缩。
    finishDeploy(app, { version, size, result, real }) {
      const now = Date.now();
      const backup = { id: "b" + now, appId: app.id, version: app.version, time: now, size: size || "—", auto: true, operator: user, dir: tsDir(now), note: "" };
      const release = { id: "r" + now, appId: app.id, version, status: result, time: now, operator: user, duration: (30 + Math.random() * 45 | 0) + "s", size: size || "—" };
      // 真实部署:release 由 Console 服务端权威落库、backup 在 Agent 真实生成;前端只乐观显示不落库。
      if (!real) { setBackups((s) => [backup, ...s]); persist("backup", backup); }
      setReleases((s) => [release, ...s]); // release 服务端权威,前端不落库(刷新读服务端记录)
      // 真机操作:status/version 由 Console 服务端权威落库,前端仅本地即时显示(patchAppLocal,不 persist)。
      const setState = real ? patchAppLocal : patchApp;
      if (result === "success") {
        setState(app.id, {
          version, lastDeploy: now,
          status: app.type === "static-nginx" ? "static" : "running",
          // 真实部署:运行态(pid/cpu/mem/uptime)由 Agent status 查询,前端不伪造随机值;模拟部署才填演示值。
          ...(real
            ? { pid: null, uptime: "—", cpu: "—", cpuHost: "—", mem: "—" }
            : { pid: app.type === "static-nginx" ? null : 20000 + (Math.random() * 9000 | 0), uptime: "刚刚", cpu: "1.0%", mem: app.mem === "—" ? "320 MB" : app.mem }),
        });
        addAudit("部署", `${app.name} ${version}`, "成功");
        toast(`${app.name} · ${version} 部署成功`);
      } else if (result === "rolledback") {
        setState(app.id, { status: app.type === "static-nginx" ? "static" : "running", lastDeploy: now, cpuHost: "—" });
        if (real) {
          addAudit("部署", `${app.name} ${version}`, "失败·已回滚");
        } else {
          addAudit("部署", `${app.name} ${version}`, "失败");
          addAudit("回滚", `${app.name} → ${app.version}(自动)`, "成功");
        }
        toast(`部署失败 · 已自动回滚至 ${app.version}`, { tone: "warn", icon: "rotate" });
      } else {
        // failed:既没成功也没能回滚(如首次部署失败),应用进入异常态。
        setState(app.id, { status: "failed", lastDeploy: now, pid: null });
        addAudit("部署", `${app.name} ${version}`, "失败");
        toast(`${app.name} · ${version} 部署失败,未能回滚`, { tone: "error", icon: "alert" });
      }
    },

    finishRestore(app, backup, { real } = {}) {
      const now = Date.now();
      const bak = { id: "b" + now, appId: app.id, version: app.version, time: now, size: backup.size, auto: true, operator: user, dir: tsDir(now), note: "还原前自动备份" };
      // 真实还原:还原前备份在 Agent 真实生成、release 由服务端落库;前端只乐观显示。
      if (!real) { setBackups((s) => [bak, ...s]); persist("backup", bak); }
      // 真机还原:status/version 由 Console 服务端权威落库,前端仅本地即时显示。
      (real ? patchAppLocal : patchApp)(app.id, {
        version: backup.version, lastDeploy: now,
        status: app.type === "static-nginx" ? "static" : "running",
        // 真实还原:运行态由 Agent status 查询,不前端伪造。
        ...(real
          ? { pid: null, uptime: "—", cpu: "—", cpuHost: "—", mem: "—" }
          : { pid: app.type === "static-nginx" ? null : 20000 + (Math.random() * 9000 | 0), uptime: "刚刚" }),
      });
      addAudit("还原", `${app.name} → 备份 ${backup.dir}(${backup.version})`, "成功");
      toast(`${app.name} 已还原至 ${backup.version}`);
    },

    async runAppLifecycle(app, action) {
      const verb = { start: "启动", stop: "停止", restart: "重启" }[action];
      if (!await ensureAppUnlocked(app, verb)) return;
      const { status, error } = await setAppLifecycle(app.id, action);
      if (error) {
        if (status) applyAppLifecycle(app.id, status);
        toast(`${app.name} ${verb}失败。 ${error}`, { tone: "error", icon: "alert", dur: 10000 });
        return;
      }
      applyAppLifecycle(app.id, status);
      addAudit(verb + "服务", app.name, "成功"); // 服务端 lifecycle 已权威落审计,这里仅乐观显示
      toast(`${app.name} 已${verb}`);
    },

    // 批量启停:逐个走真机 lifecycle(权威状态回填,不伪造),汇总成一条 toast。
    // 仅对进程类应用有意义;调用方应已筛选。失败的应用如实计入,不打断其余。
    async bulkToggle(targets, on) {
      const verb = on ? "启动" : "停止";
      let ok = 0, fail = 0;
      let firstError = "";
      for (const app of targets) {
        if (!await ensureAppUnlocked(app, verb)) {
          fail++;
          firstError ||= `${app.name} · 未通过解锁检查，已跳过`;
          continue;
        }
        const { status: st, error } = await setAppLifecycle(app.id, on ? "start" : "stop");
        if (error) {
          fail++;
          firstError ||= `${app.name} · ${error}`;
          continue;
        }
        applyAppLifecycle(app.id, st);
        addAudit(on ? "启动服务" : "停止服务", app.name, "成功");
        ok++;
      }
      const summary = `批量${verb} · 成功 ${ok}`;
      toast(fail ? `${summary} · 失败 ${fail}。 ${firstError}` : summary, fail ? { tone: "warn", icon: "alert", dur: 10000 } : undefined);
    },

    // 创建应用:**先 await 落库,成功后才更新本地状态并跳转**——与 updateApp/deleteApp 同口径,
    // 不再乐观骗「已创建」。落库被拒(persist 内已 toast 具体原因)则不插入本地、不跳转,避免「假建、刷新消失」。
    async addApp(app) {
      const res = await persist("app", app);
      if (res && res.error) return res;
      setApps((s) => [...s, app]);
      addAudit("创建应用", app.name, "成功");
      toast(`应用「${app.name}」创建成功,预检通过`);
      nav("app-detail", { appId: app.id });
      return { ok: true };
    },

    // 改配置:先归一化数值类型(服务端 Port int / BackupKeep float64,字符串会反序列化失败 400),
    // 再 await 落库;**落库成功后才更新本地状态并提示**——失败如实报错、保留旧值,不再乐观骗"已保存"。
    async updateApp(id, patch, confirmUnverifiedJavaTarget = false) {
      const norm = { ...patch };
      if (norm.port !== undefined) norm.port = Number(norm.port) || 0;
      if (norm.backupKeep !== undefined) norm.backupKeep = 10;
      const a0 = apps.find((x) => x.id === id) || {};
      if (!await ensureAppUnlocked(a0, "保存配置")) return { error: "配置未保存" };
      const next = { ...a0, ...norm };
      const res = await saveAppConfig(confirmUnverifiedJavaTarget ? { ...next, confirmUnverifiedJavaTarget: true } : next);
      if (res && res.error) {
        if (res.code !== "JAVA_TARGET_UNVERIFIED") toast("保存失败:" + res.error, { tone: "error", icon: "alert" });
        return res;
      }
      const updated = res.app
        ? { ...res.app, agentName: res.app.agentName ?? next.agentName, operationUnlocked: next.operationUnlocked }
        : next;
      if (updated.type === "java-jar") updated.javaLaunchApplied = res.app?.javaLaunchApplied ?? res.javaLaunchApplied;
      if ((updated.agentId || "default") !== (a0.agentId || "default")) {
        updated.operationUnlocked = false;
        delete updated.agentName;
      }
      setApps((s) => s.map((x) => (x.id === id ? { ...updated, tags: x.tags ?? updated.tags } : x)));
      addAudit("修改配置", a0.name || id, "成功");
      toast("配置已保存");
      return { ok: true };
    },

    // 删除应用:走服务端权威删除(下线 + 删元数据 + 审计,后端原子完成)。
    // 失败(如 Agent 不可达)则不动本地状态、据实报错——杜绝"前端假删、刷新复现"。
    async deleteApp(app, key) {
      await appDelete(app.id, key);
      setApps((s) => s.filter((x) => x.id !== app.id));
      addAudit("删除应用", app.name, "成功");
      toast(`应用「${app.name}」已移入回收站`, { icon: "trash" });
      return { ok: true };
    },

    async restoreDeletedApp(id, agentId) {
      const app = await appTrashRestore(id, agentId);
      setApps((current) => [...current.filter((item) => item.id !== id), app]);
      toast(`已还原应用「${app.name}」`, { icon: "check" });
      return app;
    },

    addManualBackup(app) {
      const now = Date.now();
      const bak = { id: "b" + now, appId: app.id, version: app.version, time: now, size: "≈ " + (10 + Math.random() * 40 | 0) + " MB", auto: false, operator: user, dir: tsDir(now), note: "手动备份" };
      setBackups((s) => [bak, ...s]); persist("backup", bak);
      addAudit("手动备份", app.name, "成功");
      toast(`已创建手动备份 backups/${app.id}/${tsDir(now)}/`);
    },

    deleteBackup(app, b) {
      setBackups((s) => s.filter((x) => x.id !== b.id)); remove("backup", b.id);
      addAudit("删除备份", `${app.name} · ${b.dir}`, "成功");
      toast("备份已删除", { icon: "trash" });
    },

    // 真机部署/还原结束后递增应用备份版本号,驱动 BackupsTab 重新读取 Agent 权威列表。
    refreshBackups(appId) {
      setBackupRevision((s) => ({ ...s, [appId]: (s[appId] || 0) + 1 }));
    },

    // 真实上传:后端已落盘 + 写元数据,这里把返回条目插入前端状态(size 转人类可读)。
    pushCabinetFile(meta, anon) {
      const f = { ...meta, size: fmtBytes(meta.size), downloads: meta.downloads || 0 };
      setCabinet((s) => [f, ...s]);
      if (!anon) addAudit("上传文件", "文件柜 · " + f.name, "成功");
      const expiryText = f.expires === 0
        ? "永久存储"
        : `${Math.max(1, Math.ceil((f.expires - Date.now()) / MC_DAY))} 天后过期`;
      toast(`上传成功 · 提取码 ${f.code}（${expiryText}）`);
    },

    async deleteCabinetFile(f) {
      try { await removeCabinetFile(f.id); }
      catch (e) { toast(e.message || "删除失败", { tone: "error" }); return; }
      setCabinet((s) => s.filter((x) => x.id !== f.id));
      addAudit("删除文件", "文件柜 · " + f.name, "成功");
      toast("文件已删除", { icon: "trash" });
    },

    async toggleCabinetPublic(f, forcePublic) {
      const isPublic = typeof forcePublic === "boolean" ? forcePublic : !f.public;
      try {
        const saved = await setCabinetFilePublic(f.id, isPublic);
        const next = { ...f, ...saved, public: isPublic };
        setCabinet((s) => s.map((x) => (x.id === f.id ? next : x)));
        toast(isPublic ? `「${f.name}」已公开,匿名可访问` : `「${f.name}」已设为私有`);
        return next;
      } catch (e) {
        toast(e.message || "更新分享状态失败", { tone: "error" });
        return null;
      }
    },

  };

  // ---- auth handlers ----
  // cookie 已由 /api/login 在登录成功时种下,这里只更新前端状态。
  // 只接受后端登录返回的 {user, role};不再有任何前端绕过入口(演示向导已移除)。
  const login = (res) => {
    if (!res || !res.user) return; // 防御:无后端返回不进入主壳
    sessionRestore.current?.abort();
    const r = res.role || "viewer";
    const feat = res.features || { serverOperations: false };
    // 先清空上一会话的角色数据,再切换身份；同一批 React 更新不会渲染旧账号数据。
    setApps([]); setReleases([]); setBackups([]); setCabinet([]); setAudit([]);
    setBackupRevision({});
    setSession(res.user);
    setRole(r);
    setFeatures(feat);
    resetSessionRoute(); // 认证边界不继承上一账号的数据资源/应用详情对象
    setView("console");
    toast(`欢迎回来,${res.user}`);
  };
  const logout = async () => {
    await apiLogout();
    setApps([]); setReleases([]); setBackups([]); setCabinet([]); setAudit([]);
    setBackupRevision({});
    resetSessionRoute();
    setSession(null); setRole("viewer"); setFeatures({ serverOperations: false }); setView("login");
  };

  // ---- crumbs ----
  const detailApp = route.page === "app-detail" ? apps.find((a) => a.id === route.appId) : null;
  const crumbs =
    route.page === "overview" ? [{ label: "总览" }] :
    route.page === "apps" ? [{ label: "应用" }] :
    route.page === "app-detail" ? [{ label: "应用", onClick: () => nav("apps") }, { label: detailApp ? detailApp.name : "详情" }] :
    route.page === "data-resources" ? [{ label: "数据资源" }] :
    route.page === "data-workspace" ? [{ label: "数据资源", onClick: () => nav("data-resources") }, { label: route.resource?.name || "工作台" }] :
    route.page === "server-operations" ? [{ label: "服务器运维" }] :
    route.page === "remote-browser" ? [{ label: "远程浏览器" }] :
    route.page === "etl" ? [{ label: "数据集成" }] :
    route.page === "etl-run" ? [{ label: "数据集成", onClick: () => nav("etl", { tab: "runs" }) }, { label: "运行详情" }] :
    route.page === "etl-designer" ? [{ label: "数据集成", onClick: () => nav("etl") }, { label: "设计器" }] :
    route.page === "cabinet" ? [{ label: "文件柜" }] :
    route.page === "users" ? [{ label: "用户管理" }] :
    route.page === "agents" ? [{ label: "Agent 管理" }] :
    route.page === "system" ? [{ label: "系统" }] :
    [{ label: "审计日志" }];

  const screenLabel =
    view !== "console" ? (view === "login" ? "登录" : "初始化向导") :
    route.page === "app-detail" ? `应用详情 · ${detailApp ? detailApp.name : ""}` :
    route.page === "data-workspace" ? `数据工作台 · ${route.resource?.name || ""}` :
    route.page === "server-operations" ? "服务器运维" :
    route.page === "remote-browser" ? "远程浏览器" :
    route.page === "etl" || route.page === "etl-designer" || route.page === "etl-run" ? "数据集成" :
    ({ overview: "总览", apps: "应用列表", "data-resources": "数据资源", cabinet: "文件柜", audit: "审计日志", users: "用户管理", agents: "Agent 管理", system: "系统" })[route.page] || route.page;

  // 远程浏览器独立全屏工作台（已登录 + hash 匹配）；功能关闭或无权限时 fail-closed。
  if (view === "console" && remoteBrowserSiteId) {
    if (!(features && features.remoteBrowser)) {
      return (
        <MCStore.Provider value={store}>
          <div data-screen-label="远程浏览器工作台" style={{ height: "100%", display: "flex", alignItems: "center", justifyContent: "center" }}>
            <div style={{ textAlign: "center", color: "var(--muted-fg)", maxWidth: 380 }}>
              <div style={{ fontWeight: 600, color: "var(--fg)", marginBottom: 8 }}>远程浏览器未启用或无站点权限</div>
              <div style={{ fontSize: 13 }}>请确认管理员已在 config.toml 开启 remote_browser.enabled=true 并授予该站点权限。</div>
            </div>
          </div>
          <ToastHost />
          <ConfirmHost />
        </MCStore.Provider>
      );
    }
    return (
      <MCStore.Provider value={store}>
        <div data-screen-label="远程浏览器工作台" style={{ height: "100%" }}>
          <React.Suspense fallback={<div className="card-pad" role="status">正在加载远程浏览器工作台…</div>}>
            <BrowserWorkspacePage
              key={remoteBrowserSiteId}
              siteId={remoteBrowserSiteId}
              user={user}
              theme={t.dark ? "dark" : "light"}
              onTheme={() => setTweak("dark", !t.dark)}
            />
          </React.Suspense>
        </div>
        <ToastHost />
        <ConfirmHost />
      </MCStore.Provider>
    );
  }

  // 工作台独立全页（已登录 + hash 匹配）；功能关闭时 fail-closed 并给出明确提示。
  if (view === "console" && workspaceResourceId) {
    if (!(features && features.serverOperations)) {
      return (
        <MCStore.Provider value={store}>
          <div data-screen-label="服务器工作台" style={{ height: "100%", display: "flex", alignItems: "center", justifyContent: "center" }}>
            <div style={{ textAlign: "center", color: "var(--muted-fg)", maxWidth: 360 }}>
              <div style={{ fontWeight: 600, color: "var(--fg)", marginBottom: 8 }}>服务器运维未启用</div>
              <div style={{ fontSize: 13 }}>请管理员在 config.toml 中设置 server_operations.enabled=true 并重启 Console。</div>
            </div>
          </div>
          <ToastHost />
          <ConfirmHost />
        </MCStore.Provider>
      );
    }
    return (
      <MCStore.Provider value={store}>
        <div data-screen-label="服务器工作台" style={{ height: "100%" }}>
          <React.Suspense fallback={<div className="card-pad" role="status">正在加载服务器工作台…</div>}>
          <ServerWorkspacePage
            resourceId={workspaceResourceId}
            user={user}
            theme={t.dark ? "dark" : "light"}
            onTheme={() => setTweak("dark", !t.dark)}
            onLogout={logout}
            zmodemMaxMB={Number(features.zmodemMaxTransferMB) > 0 ? Number(features.zmodemMaxTransferMB) : 512}
          />
          </React.Suspense>
        </div>
        <ToastHost />
        <ConfirmHost />
      </MCStore.Provider>
    );
  }

  return (
    <MCStore.Provider value={store}>
      <div data-screen-label={screenLabel} style={{ height: "100%" }}>
        {view === "login" ? <LoginPage onLogin={login} /> : null}
        {view === "console" ? (
          <Shell page={route.page} onNav={(p) => nav(p)} crumbs={crumbs}
            theme={t.dark ? "dark" : "light"} onTheme={() => setTweak("dark", !t.dark)}
            user={user} role={role} onLogout={logout} features={features}>
            {route.page === "overview" ? <OverviewPage /> : null}
            {route.page === "apps" ? <AppsPage /> : null}
            {route.page === "app-detail" ? (
              <AppDetailPage key={route.appId} appId={route.appId} tab={route.tab || "overview"}
                onTab={(tab) => nav("app-detail", { appId: route.appId, tab })} />
            ) : null}
            {route.page === "data-resources" ? (
              <DataResourcesPage onOpenWorkspace={(res, workspace) => nav("data-workspace", { resourceId: res.id, resource: res, workspace })} />
            ) : null}
            {route.page === "data-workspace" && route.resource ? (
              <React.Suspense fallback={<div className="card-pad" role="status">正在加载数据库工作台…</div>}>
                <DataWorkspacePage resource={route.resource} initialWorkspace={route.workspace} onBack={() => nav("data-resources")} />
              </React.Suspense>
            ) : null}
            {route.page === "data-workspace" && !route.resource ? (
              <DataResourcesPage onOpenWorkspace={(res, workspace) => nav("data-workspace", { resourceId: res.id, resource: res, workspace })} />
            ) : null}
            {route.page === "server-operations" ? <ServerResourcesPage /> : null}
            {route.page === "remote-browser" ? (
              <React.Suspense fallback={<div className="card-pad" role="status">正在加载远程浏览器…</div>}>
                <RemoteBrowserPage />
              </React.Suspense>
            ) : null}
            {route.page === "etl" || route.page === "etl-designer" || route.page === "etl-run" ? (
              <React.Suspense fallback={<div style={{ padding: 60, textAlign: "center", color: "var(--muted-fg)" }}>正在加载数据集成…</div>}>
                <EtlModule route={route} nav={nav} role={role} />
              </React.Suspense>
            ) : null}
            {route.page === "cabinet" ? <CabinetPage /> : null}
            {route.page === "audit" ? <AuditPage /> : null}
            <React.Suspense fallback={<div className="card-pad" role="status">正在加载…</div>}>
              {route.page === "users" ? <UsersPage features={features} /> : null}
              {route.page === "agents" ? <AgentsPage /> : null}
              {route.page === "system" ? <SystemPage /> : null}
            </React.Suspense>
          </Shell>
        ) : null}
      </div>
      <ToastHost />
      <ConfirmHost />
      {unlockRequest && session ? (
        unlockRequest.recover ? <AppAgentRecoveryDialog name={unlockRequest.app.name} requireKey
          onClose={() => finishUnlock(false)} onSubmit={async (agentId, key) => {
            const id = unlockRequest.app.id;
            await appOperationLock(id, "lock/recover", {
              method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ agentId, key }),
            });
            patchAppLocal(id, { agentId, agentName: undefined, operationLocked: true, operationUnlocked: false, operationLockUnavailable: false });
            toast("已重新关联 Agent，应用保持锁定", { icon: "lock" });
            if (unlockPending.current === unlockRequest) finishUnlock(false);
          }} /> : <AppUnlockDialog key={unlockRequest.app.id} app={unlockRequest.app} action={unlockRequest.action}
          onDone={(ok) => { if (unlockPending.current === unlockRequest) finishUnlock(ok); }} />
      ) : null}
    </MCStore.Provider>
  );
}

export default App;
