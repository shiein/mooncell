// Mooncell — 应用详情:概览 / 部署记录 / 备份还原 / 实时日志 / 配置
import React from 'react';
import { useMC, DEPLOY_TYPES, isProcessType, isRealType, REL_STATUS, STAGES, stageOf, fmtTime, timeAgo, genLogLine, tsDir } from '../lib/data.js';
import { Icon, Btn, Badge, StatusBadge, TypeBadge, Field, Select, Seg, Switch, Tabs, EmptyState, Spinner, toast, confirmDialog } from '../components/primitives.jsx';
import { Console, DeployDialog, RestoreDialog } from '../components/pipeline.jsx';
import { HistoryLogViewer } from '../components/HistoryLogViewer.jsx';
import { JavaLaunchPreview } from '../components/JavaLaunchPreview.jsx';
import { listAgentBackups, listAgentNodes, listAppReleases, streamAppLogs, getAppStatus, getAgentCapabilities, precheckApp } from '../lib/api.js';

function InfoRow({ label, children, mono }) {
  return (
    <React.Fragment>
      <span style={{ color: "var(--muted-fg)", fontSize: 12.5 }}>{label}</span>
      <span className={mono ? "mono" : ""} style={{ fontSize: mono ? 12 : 13, wordBreak: "break-all" }}>{children}</span>
    </React.Fragment>
  );
}

function OverviewTab({ app, releases }) {
  const recent = releases.filter((r) => r.appId === app.id).slice(0, 3);
  const grid = { display: "grid", gridTemplateColumns: "auto 1fr", gap: "9px 18px", alignItems: "baseline" };
  // 真实进程类应用:向 Agent 拉取实时托管状态(systemd/pm2),每 10s 刷新一次。
  // 非真实/静态类沿用 mock 字段。live=null 表示尚未拉到或 Agent 离线。
  const real = isRealType(app.type) && isProcessType(app.type);
  // live 三态:null=首次加载中 / 对象=成功 / "error"=拉取失败(不回退 stored running 伪装实时)
  const [live, setLive] = React.useState(null);
  const [liveErr, setLiveErr] = React.useState(false);
  React.useEffect(() => {
    setLive(null);
    setLiveErr(false);
    if (!real) return;
    let alive = true;
    const tick = () => getAppStatus(app.id).then((s) => {
      if (!alive) return;
      if (s) { setLive(s); setLiveErr(false); }
      else { setLiveErr(true); } // 失败:保留上次成功 live(若有)作 stale,不回退 stored running
    });
    tick();
    const iv = setInterval(tick, 10000);
    return () => { alive = false; clearInterval(iv); };
  }, [app.id, app.pid, app.status, real]);
  // 容器/软链托管(tomcat/tongweb/static):真实类型但平台不托管进程,不能显示「未运行」误导。
  const nonProcessReal = isRealType(app.type) && !isProcessType(app.type);
  // 真实进程类的进程行优先用 live;失败时显式标"状态未知",不伪装。
  const procRow = real
    ? (liveErr && !live ? "状态未知 · 连接失败"
      : live ? (live.active ? `pid ${live.pid || "?"} · ${live.state}` : `未运行 · ${live.state || "inactive"}`)
      : "查询中…")
    : nonProcessReal
      ? (app.type === "tomcat-war" ? "Tomcat 容器托管 · 无平台进程"
        : app.type === "tongweb-war" ? "TongWeb 自动部署 · 无平台进程"
        : "nginx 软链托管 · 无平台进程")
      : (app.pid ? `pid ${app.pid} · 运行 ${app.uptime}` : "未运行");
  return (
    <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 14 }}>
      <div className="card card-pad">
        <h4 style={{ fontSize: 13.5, marginBottom: 14, display: "flex", alignItems: "center", gap: 7 }}><Icon name="zap" size={14} style={{ color: "var(--primary)" }} />运行状态{real ? <Badge tone="info" style={{ marginLeft: 4 }}>实时</Badge> : null}</h4>
        <div style={grid}>
          <InfoRow label="状态">{real
            ? (liveErr && !live
              ? <Badge tone="warn" dot>状态未知</Badge>
              : live ? <StatusBadge status={live.active ? "running" : "stopped"} /> : <Badge tone="warn" dot>查询中</Badge>)
            : <StatusBadge status={app.status} />}</InfoRow>
          <InfoRow label="进程" mono>{procRow}</InfoRow>
          <InfoRow label="资源" mono>{real
            ? (live && live.active ? `整机 CPU 占比 ${live.cpuHost || "—"} · 内存 ${live.mem || "—"}` : "—")
            : nonProcessReal ? "—(容器/软链托管,平台不采集)"
            : (app.pid ? `CPU ${app.cpu} · 内存 ${app.mem}` : "—")}</InfoRow>
          <InfoRow label="Runner"><span className="code-chip">{app.runner}</span></InfoRow>
        </div>
        {app.status === "failed" ? (
          <div style={{ marginTop: 14, display: "flex", gap: 8, padding: "9px 12px", borderRadius: 8, background: "var(--error-soft)", color: "var(--error)", fontSize: 12.5 }}>
            <Icon name="alert" size={14} style={{ flex: "none", marginTop: 1 }} />
            <span>{app.type === "tongweb-war"
              ? "最近一次 TongWeb 部署未通过健康检查；有旧 WAR 时已尝试自动回滚，请查看部署记录确认结果。"
              : "最近一次部署健康检查失败,已自动回滚;当前进程异常退出。建议查看实时日志定位后重新部署。"}</span>
          </div>
        ) : null}
      </div>

      <div className="card card-pad">
        <h4 style={{ fontSize: 13.5, marginBottom: 14, display: "flex", alignItems: "center", gap: 7 }}><Icon name="layers" size={14} style={{ color: "var(--primary)" }} />部署信息</h4>
        <div style={grid}>
          <InfoRow label="当前版本" mono>{app.version}</InfoRow>
          <InfoRow label="最近部署">{app.lastDeploy ? `${fmtTime(app.lastDeploy)}(${timeAgo(app.lastDeploy)})` : "从未部署"}</InfoRow>
          <InfoRow label="制品路径" mono>{app.path}</InfoRow>
          <InfoRow label="备份策略">滚动保留 10 份 · 部署前自动备份</InfoRow>
        </div>
      </div>

      <div className="card card-pad">
        <h4 style={{ fontSize: 13.5, marginBottom: 14, display: "flex", alignItems: "center", gap: 7 }}><Icon name="shield" size={14} style={{ color: "var(--primary)" }} />健康检查</h4>
        <div style={grid}>
          <InfoRow label="方式">{app.healthType}</InfoRow>
          <InfoRow label="目标" mono>{app.health}</InfoRow>
          <InfoRow label="探活基准">{app.status === "running" || app.status === "static" ? <Badge tone="success" dot>部署时探活通过</Badge> : app.status === "failed" ? <Badge tone="error" dot>部署时探活失败</Badge> : <Badge>未运行</Badge>}</InfoRow>
        </div>
      </div>

      <div className="card card-pad">
        <h4 style={{ fontSize: 13.5, marginBottom: 14, display: "flex", alignItems: "center", gap: 7 }}><Icon name="terminal" size={14} style={{ color: "var(--primary)" }} />日志路径</h4>
        <div style={{ display: "flex", flexDirection: "column", gap: 7 }}>
          {(app.logPaths || []).map((p) => (
            <div key={p} className="mono" style={{ fontSize: 12, background: "var(--muted)", borderRadius: 6, padding: "6px 10px", color: "var(--fg-secondary)" }}>{p}</div>
          ))}
        </div>
        <div style={{ fontSize: 11.5, color: "var(--muted-fg)", marginTop: 10 }}>Agent 仅允许读取已声明路径,路径规范化后须落在白名单目录内(防穿越)。</div>
      </div>

      {recent.length > 0 ? (
        <div className="card" style={{ gridColumn: "1 / -1", overflow: "hidden" }}>
          <div style={{ padding: "13px 20px 0", fontSize: 13.5, fontWeight: 600 }}>最近部署</div>
          <table className="table">
            <tbody>
              {recent.map((r) => (
                <tr key={r.id}>
                  <td style={{ width: 110 }}><span className="mono" style={{ fontSize: 12, fontWeight: 600 }}>{r.version}</span></td>
                  <td style={{ width: 130 }}><StatusBadge status={r.status} map={REL_STATUS} pulse={false} /></td>
                  <td><span style={{ fontSize: 12.5, color: "var(--fg-secondary)" }}>{r.operator}</span></td>
                  <td><span className="mono" style={{ fontSize: 12, color: "var(--muted-fg)" }}>{r.size}</span></td>
                  <td><span className="mono" style={{ fontSize: 12, color: "var(--muted-fg)" }}>耗时 {r.duration}</span></td>
                  <td style={{ textAlign: "right" }}><span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>{fmtTime(r.time)}</span></td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
    </div>
  );
}

function ReleasesTab({ page, error, offset, onOffset, onRetry }) {
  if (error) return <EmptyState icon="alert" title={error} action={<Btn onClick={onRetry}>重试</Btn>} />;
  if (!page) return <Spinner />;
  const list = page.items;
  return (
    <div className="card" style={{ overflow: "hidden" }}>
      <table className="table">
        <thead><tr><th>Release</th><th>状态</th><th>制品大小</th><th>操作人</th><th>耗时</th><th>时间</th></tr></thead>
        <tbody>
          {list.map((r) => (
            <tr key={r.id}>
              <td><span className="mono" style={{ fontSize: 12.5, fontWeight: 600 }}>{r.version}</span></td>
              <td><StatusBadge status={r.status} map={REL_STATUS} pulse={false} /></td>
              <td><span className="mono" style={{ fontSize: 12 }}>{r.size}</span></td>
              <td style={{ fontSize: 12.5 }}>{r.operator}</td>
              <td><span className="mono" style={{ fontSize: 12, color: "var(--muted-fg)" }}>{r.duration}</span></td>
              <td><span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>{fmtTime(r.time)}({timeAgo(r.time)})</span></td>
            </tr>
          ))}
        </tbody>
      </table>
      {list.length === 0 ? <EmptyState icon="layers" title="还没有部署记录" desc="点击右上角「部署」上传第一个制品" /> : null}
      {offset > 0 || page.total > list.length ? (
        <div className="card-pad" style={{ display: "flex", justifyContent: "flex-end", gap: 8 }}>
          <Btn size="sm" disabled={!offset} onClick={() => onOffset(Math.max(0, offset - 25))}>上一页</Btn>
          <Btn size="sm" disabled={offset + list.length >= page.total} onClick={() => onOffset(offset + 25)}>下一页</Btn>
        </div>
      ) : null}
    </div>
  );
}

// 把 Agent 真实备份({dir,version,sha256,time,size:字节})归一到列表展示形状,并标记 real。
function normAgentBackup(b, appId) {
  const mb = b.size ? (b.size / 1048576).toFixed(1) + " MB" : "—";
  return {
    id: "ab-" + b.dir, appId, dir: b.dir, version: b.version || "—", size: mb,
    time: b.time || 0, auto: true, operator: "agent", note: "Agent 真实备份", real: true,
  };
}

function BackupsTab({ app, onRestore, onCount }) {
  const store = useMC();
  const realBackups = isRealType(app.type);
  const backupRevision = (store.backupRevision && store.backupRevision[app.id]) || 0;
  // 真实应用的备份来源只能是 Agent;接口失败也不能回退到 mock,否则会暴露假还原入口。
  const [realBaks, setRealBaks] = React.useState(realBackups ? [] : null);
  const [backupState, setBackupState] = React.useState(realBackups ? "loading" : "mock");
  React.useEffect(() => {
    let alive = true;
    if (realBackups) {
      setRealBaks([]);
      setBackupState("loading");
      listAgentBackups(app.id, app.agentId).then((arr) => {
        if (!alive) return;
        if (arr) {
          setRealBaks(arr.map((b) => normAgentBackup(b, app.id)));
          setBackupState("ready");
        } else {
          setRealBaks([]);
          setBackupState("error");
        }
      });
    } else {
      setRealBaks(null);
      setBackupState("mock");
    }
    return () => { alive = false; };
  }, [app.id, app.type, app.agentId, realBackups, backupRevision]);
  const list = realBackups ? (realBaks || []) : store.backups.filter((b) => b.appId === app.id);
  // 把列表真实条数回传给 Tab 角标:此前角标读 store.backups(mock/库),列表读 Agent,二者不一致。
  React.useEffect(() => {
    if (onCount) onCount(list.length);
  }, [list.length, onCount]);
  const currentBackupState = realBackups && backupState === "mock" ? "loading" : backupState;
  const backupHint = realBackups
    ? (currentBackupState === "error" ? " · Agent 备份列表不可用" : currentBackupState === "loading" ? " · 正在读取 Agent 真实备份" : " · 来自 Agent 真实备份")
    : " · 当前占用 " + (list.length > 0 ? "约 " + list.length * 30 + " MB" : "0");
  const emptyTitle = currentBackupState === "loading" ? "正在读取备份" : currentBackupState === "error" ? "无法读取真实备份" : "暂无备份";
  const emptyDesc = currentBackupState === "error" ? "Agent 不可达或备份接口失败,请稍后重试" : "首次部署时会自动创建备份";
  const [backing, setBacking] = React.useState(false);
  const manualBackup = () => {
    setBacking(true);
    setTimeout(() => { setBacking(false); store.addManualBackup(app); }, 1600);
  };
  return (
    <div>
      <div style={{ display: "flex", alignItems: "center", gap: 12, marginBottom: 12 }}>
        <div style={{ fontSize: 12.5, color: "var(--muted-fg)", flex: 1 }}>
          每次部署/还原前自动备份至 <span className="code-chip">backups/{app.id}/</span> · 滚动保留 10 份{backupHint}
        </div>
        {store.can("write") ? (
          <Btn size="sm" icon={backing ? undefined : "archive"} disabled={backing || realBackups} title={realBackups ? "真实备份在部署/还原时自动生成" : undefined} onClick={manualBackup}>
            {backing ? <React.Fragment><Spinner size={12} /> 备份中…</React.Fragment> : "手动备份"}
          </Btn>
        ) : null}
      </div>
      <div className="card" style={{ overflow: "hidden" }}>
        <table className="table">
          <thead><tr><th>备份目录</th><th>版本</th><th>大小</th><th>来源</th><th>时间</th><th>操作人</th><th style={{ width: 150 }}></th></tr></thead>
          <tbody>
            {list.map((b) => (
              <tr key={b.id}>
                <td><span className="mono" style={{ fontSize: 12 }}>{b.dir}/</span>{b.note ? <div style={{ fontSize: 11.5, color: "var(--muted-fg)", marginTop: 2 }}>{b.note}</div> : null}</td>
                <td><span className="mono" style={{ fontSize: 12.5, fontWeight: 600 }}>{b.version}</span></td>
                <td><span className="mono" style={{ fontSize: 12 }}>{b.size}</span></td>
                <td><Badge tone={b.auto ? "default" : "info"}>{b.auto ? "自动" : "手动"}</Badge></td>
                <td><span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>{fmtTime(b.time)}</span></td>
                <td style={{ fontSize: 12.5 }}>{b.operator}</td>
                <td>
                  <div style={{ display: "flex", gap: 6, justifyContent: "flex-end" }}>
                    {store.can("write") ? <Btn size="sm" variant="primary" icon="rotate" onClick={() => onRestore(b)}>还原</Btn> : <span style={{ fontSize: 12, color: "var(--muted-fg)" }}>只读</span>}
                    {store.can("write") && !b.real ? <Btn size="sm" variant="ghost" icon="trash" title="删除备份" onClick={() => store.deleteBackup(app, b)}></Btn> : null}
                  </div>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        {list.length === 0 ? <EmptyState icon="archive" title={emptyTitle} desc={emptyDesc} /> : null}
      </div>
    </div>
  );
}

// isConcreteLogPath:可真实 tail 的日志路径——不含 glob(* ? [)、不以 ~ 开头(Agent/Console 都不展开)。
const isConcreteLogPath = (p) => p && !/[*?[]/.test(p) && !p.startsWith("~");

function LogViewer({ app }) {
  const [mode, setMode] = React.useState("live");
  const [expanded, setExpanded] = React.useState(false);
  React.useEffect(() => {
    if (!expanded) return;
    document.body.classList.add("app-logs-expanded");
    const close = (event) => {
      if (event.key === "Escape" && !document.querySelector('[aria-modal="true"]')) setExpanded(false);
    };
    window.addEventListener("keydown", close);
    return () => {
      document.body.classList.remove("app-logs-expanded");
      window.removeEventListener("keydown", close);
    };
  }, [expanded]);
  const modeSwitch = (
    <div className="app-log-mode">
      <Seg value={mode} onChange={setMode} options={[
        { value: "live", label: "实时" },
        { value: "history", label: "历史" },
      ]} />
      <Btn size="sm" variant="ghost" icon={expanded ? "x" : "maximize"}
        title={expanded ? "退出全屏" : "全屏查看日志"} aria-label={expanded ? "退出全屏" : "全屏查看日志"}
        aria-pressed={expanded} onClick={() => setExpanded((v) => !v)} />
    </div>
  );
  return <section className="app-log-view" data-expanded={expanded ? "true" : undefined} aria-label="应用日志">
    {mode === "live" ? <LiveLogViewer app={app} modeSwitch={modeSwitch} />
      : <HistoryLogViewer app={app} modeSwitch={modeSwitch} />}
  </section>;
}

// ---------- 实时日志 ----------
function LiveLogViewer({ app, modeSwitch }) {
  const store = useMC();
  const genActive = app.status === "running" || app.status === "static" || app.status === "failed";
  const isReal = isRealType(app.type); // 生产应用类型:日志只走真实 Agent,失败不伪造
  const [realFailed, setRealFailed] = React.useState(false);

  const [lines, setLines] = React.useState([]);
  const [follow, setFollow] = React.useState(true);
  const [filter, setFilter] = React.useState("");
  const [onlyMatch, setOnlyMatch] = React.useState(false);
  const [tail, setTail] = React.useState(200);
  // 日志源:__journal__ 跟随进程 journal/pm2(仅进程类有 unit);具体文件为声明的可 tail 日志路径
  // (排除 glob/tilde——Agent tail 与 Console 精确授权都不展开)。static/tomcat 无 journal,只列文件。
  const JOURNAL = "__journal__";
  const canJournal = isProcessType(app.type);
  const fileOpts = (app.logPaths || []).filter(isConcreteLogPath);
  const journalLabel = app.runner === "pm2" ? "进程日志 · pm2" : app.runner === "nohup" ? "进程日志 · nohup log" : "进程日志 · journal";
  const logOptions = [
    ...(canJournal ? [{ value: JOURNAL, label: journalLabel }] : []),
    ...fileOpts.map((p) => ({ value: p, label: p })),
  ];
  const [logSrc, setLogSrc] = React.useState(canJournal ? JOURNAL : (fileOpts[0] || ""));
  const followingFile = logSrc !== JOURNAL && logSrc !== "";
  // 可走真实 Agent 流:进程类的 journal,或任意类型选中的具体日志文件。
  const useReal = !realFailed && ((canJournal && logSrc === JOURNAL) || followingFile);

  const append = (line) => setLines((s) => [...s, line].slice(-tail));

  // 真实日志:订阅 Agent SSE。logSrc=journal 跟随进程日志;否则跟随选中的声明日志文件。
  // 暂停/切源/离开时 abort;真实应用流失败标记 realFailed → 显示错误态 + 重试(不伪造模拟)。
  React.useEffect(() => {
    if (!useReal || !follow) return;
    const ac = new AbortController();
    let cancelled = false;
    let frame = 0;
    let batch = [];
    const flush = () => {
      frame = 0;
      const received = batch;
      batch = [];
      if (!cancelled && received.length) {
        setLines((previous) => [...previous, ...received].slice(-tail));
      }
    };
    setLines([]); // 重新拉取 tail,避免暂停后重复
    streamAppLogs(app.id, {
      tail, signal: ac.signal, agentId: app.agentId, runner: app.runner,
      path: followingFile ? logSrc : undefined,
      onLine: (line) => {
        if (cancelled) return;
        batch.push(line);
        if (batch.length >= 2 * tail) batch = batch.slice(-tail);
        if (!frame) frame = requestAnimationFrame(flush);
      },
    }).then((res) => { if (res && res.error && !cancelled) setRealFailed(true); });
    return () => { cancelled = true; cancelAnimationFrame(frame); ac.abort(); };
  }, [useReal, follow, app.id, app.agentId, app.runner, app.status, logSrc, tail]);

  // 真实应用日志流失败:显示错误态 + 重试,绝不伪造模拟行(日志是排障核心,假日志会误导)。
  const realStreamFailed = isReal && realFailed;
  // 真实应用但无任何可跟随的日志源(无 journal/pm2、未声明具体日志文件):显示空态,而非「演示」态。
  const noRealSource = isReal && logOptions.length === 0;

  // 模拟日志:仅非真实类型(演示数据)使用;真实应用永不模拟。
  React.useEffect(() => {
    if (useReal || isReal) return;
    setLines(() => {
      const arr = []; let t = Date.now() - 1000 * 60 * 3;
      const n = app.status === "stopped" ? 14 : 28;
      for (let i = 0; i < n; i++) {
        const l = genLogLine(app);
        arr.push({ ts: t, level: l.level, text: l.text });
        t += 2000 + Math.random() * 8000;
      }
      return arr;
    });
    if (!follow || !genActive) return;
    const iv = setInterval(() => {
      const l = genLogLine(app);
      append({ ts: Date.now(), level: l.level, text: l.text });
    }, app.status === "failed" ? 2400 : 850);
    return () => clearInterval(iv);
  }, [useReal, follow, app.id, app.status, tail]);

  const buffered = lines.slice(-tail);
  const matched = filter.trim() ? buffered.filter((l) => l.text.includes(filter)) : buffered;
  const shown = onlyMatch ? matched : buffered;

  return (
    <div className="app-live-log">
      <div className="app-log-toolbar">
        {modeSwitch}
        <div className="app-live-log-source">
          {logOptions.length > 0
            ? <Select value={logSrc} onChange={(next) => { setLogSrc(next); setLines([]); setRealFailed(false); }} options={logOptions} style={{ fontFamily: "var(--font-mono)", fontSize: 12 }} />
            : <span style={{ fontSize: 12, color: "var(--muted-fg)" }} className="mono">无可跟随的日志源(未声明具体日志文件)</span>}
        </div>
        <Select aria-label="实时日志行数" value={String(tail)} onChange={(n) => setTail(Number(n))}
          options={[200, 500, 1000].map((n) => ({ value: String(n), label: `最近 ${n} 行` }))} />
        <div className="app-live-log-filter">
          <Icon name="search" size={13} style={{ position: "absolute", left: 9, top: 8, color: "var(--muted-fg)" }} />
          <input className="input input-sm" style={{ paddingLeft: 28 }} placeholder="关键字过滤 / 高亮" value={filter} onChange={(e) => setFilter(e.target.value)} />
        </div>
        <label style={{ display: "flex", alignItems: "center", gap: 6, fontSize: 12, color: "var(--fg-secondary)", cursor: "pointer" }}>
          <Switch on={onlyMatch} onChange={setOnlyMatch} />仅匹配行
        </label>
        <Btn size="sm" icon={follow ? "pause" : "play"} onClick={async () => {
          if (!follow) {
            setFollow(true);
          } else if (await store.ensureAppUnlocked(app, "暂停日志跟随")) {
            setFollow(false);
          }
        }}>{follow ? "暂停" : "继续"}</Btn>
        <Btn size="sm" icon="download" title="导出最近 7 天进程日志(gzip)" onClick={() => {
          // 下载导出的是进程 journal/pm2 日志;仅进程类可用(文件 tail 源无对应导出)。
          if (!canJournal) { toast("仅进程类应用支持导出 journal/pm2 日志", { tone: "warn" }); return; }
          const since = Math.floor((Date.now() - 7 * 24 * 3600 * 1000) / 1000);
          const a = document.createElement("a");
          a.href = `/api/agent/apps/${encodeURIComponent(app.id)}/logs/download?since=${since}`;
          document.body.appendChild(a); a.click(); a.remove();
          toast("开始导出日志(gzip)");
        }}>下载</Btn>
      </div>
      {realStreamFailed
        ? <EmptyState icon="alert" title="无法读取实时日志" desc="Agent 不可达或日志流中断。真实应用不展示模拟日志,请确认 Agent 在线后重试。"
            action={<Btn icon="rotate" onClick={() => { setRealFailed(false); setLines([]); }}>重试</Btn>} />
        : noRealSource
          ? <EmptyState icon="terminal" title="无可跟随的日志源" desc={app.type === "static-nginx" || app.type === "tomcat-war" || app.type === "tongweb-war"
              ? "该类型无进程 journal;在「配置」声明具体日志文件路径(不支持通配/~)后即可在线 tail。"
              : "未声明具体日志文件,且进程日志暂不可用。可在「配置」补充日志文件路径。"} />
          : <div className="app-live-log-output"><Console lines={shown} filter={filter} height="100%" /></div>}
      {!noRealSource ? (
        <div className="app-log-status">
          <Badge tone={realStreamFailed ? "error" : follow ? "success" : "default"} dot={follow && !realStreamFailed}>
            {realStreamFailed ? "日志流中断" : !follow ? "已暂停" : useReal ? "实时跟随" : genActive ? "演示跟随" : "进程未运行"}
          </Badge>
          <span>缓冲 {buffered.length} / {tail} 行{filter.trim() ? ` · 匹配 ${matched.length} 行` : ""}</span>
        </div>
      ) : null}
    </div>
  );
}

// ---------- 环境变量编辑器(带敏感值标记)----------
// secret=true 的值:服务端读路径(/api/data)已抹除明文、只回传 hasValue 标记,任何角色都拿不到
// secret 明文。编辑时字段留空即"保留原值"(后端 preserveSecretValues 补回),填写新值则更新。
// 眼睛只揭示本次输入的新值(无既有明文可揭)。
const MASK = "••••••••";
function EnvEditor({ vars, editable, onChange }) {
  const list = Array.isArray(vars) ? vars : [];
  const [revealed, setRevealed] = React.useState({}); // 按 index 临时揭示 secret 值
  const set = (i, patch) => onChange(list.map((v, idx) => (idx === i ? { ...v, ...patch } : v)));
  const add = () => onChange([...list, { name: "", value: "", secret: false }]);
  const del = (i) => onChange(list.filter((_, idx) => idx !== i));

  if (list.length === 0 && !editable) {
    return <div style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>未配置环境变量</div>;
  }
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 8 }}>
      {list.map((v, i) => {
        const showVal = editable && (!v.secret || revealed[i]);
        return (
          <div key={i} style={{ display: "flex", gap: 8, alignItems: "center" }}>
            <input className="input mono" style={{ fontSize: 12.5, width: 200, flex: "none" }}
              disabled={!editable} placeholder="变量名" value={v.name}
              onChange={(e) => set(i, { name: e.target.value })} />
            <input className="input mono" style={{ fontSize: 12.5, flex: 1 }}
              disabled={!showVal}
              placeholder={v.secret ? (v.hasValue ? "已设置 · 留空保留,填写以更新" : "敏感值") : "变量值"}
              value={showVal ? v.value : (v.value ? MASK : "")}
              onChange={(e) => set(i, { value: e.target.value })} />
            {editable ? (
              <React.Fragment>
                <label style={{ display: "flex", alignItems: "center", gap: 5, fontSize: 12, color: "var(--fg-secondary)", flex: "none", width: 92, cursor: "pointer" }}>
                  <Switch on={!!v.secret} onChange={(on) => set(i, { secret: on })} />敏感
                </label>
                {v.secret ? (
                  <Btn size="sm" variant="ghost" icon="eye" title={revealed[i] ? "隐藏" : "显示明文"}
                    onClick={() => setRevealed((r) => ({ ...r, [i]: !r[i] }))} />
                ) : null}
                <Btn size="sm" variant="ghost" icon="trash" title="删除" onClick={() => del(i)} />
              </React.Fragment>
            ) : (
              v.secret ? <Badge tone="warn" style={{ flex: "none" }}>敏感</Badge> : null
            )}
          </div>
        );
      })}
      {editable ? <Btn size="sm" variant="outline" icon="plus" onClick={add} style={{ alignSelf: "flex-start" }}>添加环境变量</Btn> : null}
    </div>
  );
}

// ---------- 配置 ----------
function ConfigTab({ app }) {
  const store = useMC();
  const [edit, setEdit] = React.useState(false);
  const [draft, setDraft] = React.useState(app);
  const [caps, setCaps] = React.useState(null);
  const [agents, setAgents] = React.useState([]);
  const [saving, setSaving] = React.useState(false);
  const config = edit ? draft : app;
  const targetAgent = config.agentId || "default";
  const showAgent = app.type === "java-jar" && store.can("manage");
  React.useEffect(() => setDraft(app), [app.id]);
  React.useEffect(() => {
    if (!showAgent) return;
    let alive = true;
    listAgentNodes().then((nodes) => { if (alive) setAgents(nodes || []); });
    return () => { alive = false; };
  }, [showAgent]);
  // 拉所选 Agent 真实能力清单(Runner 过滤与新建向导一致,缺 key fail-closed)。
  React.useEffect(() => {
    let alive = true;
    setCaps(null);
    getAgentCapabilities(targetAgent).then((c) => { if (alive) setCaps(c?.capabilities || null); });
    return () => { alive = false; };
  }, [targetAgent]);
  const capOk = (r) => {
    if (r === "无进程" || r === "软链" || r === "nohup" || r === "tongweb") return true; // TongWeb 由路径+部署后 HTTP 探活确认
    if (!caps) return true;
    const c = caps.find((x) => x.key === r);
    return c ? c.ok : false;
  };
  const realType = isRealType(app.type);
  const runners = DEPLOY_TYPES[app.type].runners;
  const set = (k, v) => setDraft({ ...draft, [k]: v });
  const agentOptions = agents.map((agent) => ({ value: agent.id, label: agent.name }));
  if (!agentOptions.some((option) => option.value === targetAgent)) {
    agentOptions.unshift({ value: targetAgent, label: targetAgent });
  }
  const ipt = (k, mono = true) => (
    <input className={"input" + (mono ? " mono" : "")} style={mono ? { fontSize: 12.5 } : undefined}
      disabled={!edit} value={config[k] || ""} onChange={(e) => set(k, e.target.value)} />
  );
  // 保存前真实预检:真实应用据草稿向所选 Agent 预检(路径白名单/可写、端口、Runner 能力);
  // 失败则不落库、据实报错——不再谎称"校验通过"。Agent 不可达时降级允许保存并提示。
  const save = async () => {
    if (saving) return;
    setSaving(true);
    try {
      if (realType) {
        if (!runners.some(capOk)) { toast("所选 Agent 不支持该类型任何 Runner,无法保存", { tone: "error", icon: "alert" }); return; }
        if (app.type === "tongweb-war") {
          const h = String(draft.health || "").trim();
          if (!h.startsWith("http://") && !h.startsWith("https://")) {
            toast("TongWeb WAR 必须填写 http(s) 健康检查 URL", { tone: "error", icon: "alert" });
            return;
          }
        }
        const binPath = (String(draft.path || "").split(/\s+/)[0]) || "";
        // static-nginx/TongWeb 不传端口:端口由现有 Web/容器进程占用属常态。
        const params = new URLSearchParams({ appId: app.id, binPath, port: app.type === "static-nginx" || app.type === "tongweb-war" ? "" : String(draft.port || ""), type: app.type, runner: draft.runner || runners[0], agent: targetAgent });
        if (draft.runner === "pm2" && draft.pm2Name?.trim()) params.set("pm2Name", draft.pm2Name.trim());
        const res = await precheckApp(params.toString());
        if (res && res.checks) {
          const fails = res.checks.filter((c) => !c.ok);
          if (fails.length) { toast("预检未通过:" + fails.map((c) => c.label).join("、") + ",未保存", { tone: "error", icon: "alert" }); return; }
        } else {
          toast("Agent 不可达,跳过预检直接保存(部署时再校验)", { tone: "warn" });
        }
      }
      // 落库成功才退出编辑;失败由 updateApp 据实报错并保留旧值(不乐观骗"已保存")。
      // nohup runner 不支持启动用户:清空 user 字段,避免旧值残留导致部署时被后端拒绝。
      const toSave = app.type === "tongweb-war"
        ? { ...draft, runner: "tongweb", healthType: "HTTP 200", reload: false, user: "", workdir: "", jvm: "", env: {}, envVars: [] }
        : draft.runner === "nohup" ? { ...draft, user: "" } : draft;
      let r = await store.updateApp(app.id, toSave);
      if (r?.code === "JAVA_TARGET_UNVERIFIED" && await confirmDialog({
        title: "确认迁移 Java 应用",
        message: "Console 无法确认原目标的进程状态。请先确认原服务已停止或主机已退役。此次操作只更新应用的管理目标。",
        confirmText: "确认并迁移",
        tone: "warn",
      })) {
        r = await store.updateApp(app.id, toSave, true);
      }
      if (r?.error) return;
      setEdit(false);
    } finally {
      setSaving(false);
    }
  };

  const launchChanged = ["path", "agentId", "runner", "jvm", "appArgs", "pm2Name", "workdir", "user"]
    .some((key) => (draft[key] || "") !== (app[key] || "")) ||
    JSON.stringify(draft.envVars || []) !== JSON.stringify(app.envVars || []);
  const launchStatus = edit && launchChanged ? "草稿已修改，保存后下次启动生效。"
    : app.javaLaunchApplied ? "当前启动配置已应用。"
    : "下次启动时应用已保存的启动配置。";
  const sec = { fontSize: 13, fontWeight: 600, margin: "4px 0 0", color: "var(--fg-secondary)" };
  return (
    <div className="card card-pad" style={{ maxWidth: 760 }}>
      <div style={{ display: "flex", alignItems: "center", marginBottom: 16 }}>
        <div style={{ flex: 1, fontSize: 12.5, color: "var(--muted-fg)" }}>
          配置由 <span className="code-chip">{app.type}</span> 类型约束{realType ? " · 保存前向所选 Agent 真实预检" : ""}
        </div>
        {edit ? (
          <div style={{ display: "flex", gap: 8 }}>
            <Btn size="sm" variant="ghost" disabled={saving} onClick={() => { setDraft(app); setEdit(false); }}>取消</Btn>
            <Btn size="sm" variant="primary" icon={saving ? undefined : "check"} disabled={saving} onClick={save}>{saving ? "预检中…" : "保存配置"}</Btn>
          </div>
        ) : (store.can("manage") ? <Btn size="sm" icon="settings" onClick={async () => {
          if (await store.ensureAppUnlocked(app, "修改配置")) { setDraft(app); setEdit(true); }
        }}>编辑</Btn> : null)}
      </div>
      <div style={{ display: "flex", flexDirection: "column", gap: 13 }}>
        <div style={sec}>基本</div>
        <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12 }}>
          <Field label="应用名"><input className="input" disabled={!edit} value={config.name || ""} onChange={(e) => set("name", e.target.value)} /></Field>
          <Field label="Runner" hint={realType ? "按所选 Agent 能力过滤,不可用项置灰" : undefined}>
            <Select value={config.runner} onChange={(v) => set("runner", v)} disabled={!edit}
              options={runners.map((r) => ({ value: r, label: capOk(r) ? r : r + "(Agent 未检测到)", disabled: !capOk(r) }))} />
          </Field>
          {showAgent ? <Field label="目标 Agent">
            <Select aria-label="目标 Agent" value={targetAgent} disabled={!edit || saving || agentOptions.length <= 1}
              options={agentOptions} onChange={(value) => set("agentId", value)} />
          </Field> : null}
          <Field label="启动用户" hint={app.type === "tongweb-war" ? "TongWeb 容器由运维独立管理" : config.runner === "nohup" ? "nohup 不支持启动用户(进程继承 Agent 用户,不降权)" : undefined}>
            <input className="input" disabled={!edit || config.runner === "nohup" || app.type === "tongweb-war"} value={config.runner === "nohup" || app.type === "tongweb-war" ? "" : (config.user || "")}
              onChange={(e) => set("user", e.target.value)}
              placeholder={app.type === "tongweb-war" ? "不适用" : config.runner === "nohup" ? "nohup 不支持" : "appuser"} />
          </Field>
          <Field label="端口"><input className="input mono" disabled={!edit} value={config.port || ""} onChange={(e) => set("port", e.target.value)} /></Field>
          <Field label="环境分组" hint="仅用于分组/筛选与批量操作,不影响部署行为">
            <Select value={stageOf(config)} onChange={(v) => set("stage", v)} disabled={!edit}
              options={Object.entries(STAGES).map(([k, s]) => ({ value: k, label: s.label }))} />
          </Field>
        </div>
        <div style={sec}>路径与启动</div>
        <Field label="制品路径">{ipt("path")}</Field>
        {app.type !== "tongweb-war" ? (
          <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12 }}>
            <Field label="工作目录" hint={app.type === "java-jar" ? "留空使用 JAR 所在目录。保存后下次启动生效。" : undefined}>{ipt("workdir")}</Field>
            <Field label={app.type === "java-jar" || app.type === "tomcat-war" ? "JVM 参数" : "启动参数 / 备注"}
              hint={app.type === "java-jar" ? "传给 Java，位于 -jar 之前。" : undefined}>{ipt("jvm")}</Field>
          </div>
        ) : (
          <div style={{ fontSize: 11.5, color: "var(--muted-fg)", background: "var(--muted)", borderRadius: 8, padding: "8px 12px", lineHeight: 1.65 }}>
            完整路径须指向 TongWeb <span className="mono">deployment</span> 目录中的独立 WAR 文件。Mooncell 仅原子替换该文件，不重启共享容器、不删除展开目录。
          </div>
        )}
        <div style={sec}>健康检查</div>
        <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12 }}>
          <Field label="方式">
            <Select value={app.type === "tongweb-war" ? "HTTP 200" : config.healthType} onChange={(v) => set("healthType", v)} disabled={!edit}
              options={app.type === "tongweb-war" ? ["HTTP 200"] : ["HTTP 200", "端口探活", "进程存活", "无"]} />
          </Field>
          {config.healthType === "端口探活" ? (
            <Field label="目标" hint="对「端口」做 TCP 探活,无需另填地址">
              <input className="input mono" style={{ fontSize: 12.5 }} disabled value={config.port ? ":" + config.port : "(未填端口)"} />
            </Field>
          ) : config.healthType === "进程存活" || config.healthType === "无" ? (
            <Field label="目标" hint="不做 HTTP/TCP 探活,仅判进程托管态">
              <input className="input" disabled value={config.healthType === "无" ? "跳过探活(仅判进程存活)" : "仅判进程存活"} />
            </Field>
          ) : (
            <Field label="健康检查 URL" hint={app.type === "tongweb-war" ? "必须由目标应用直接返回 2xx；重定向不算通过" : undefined}>{ipt("health")}</Field>
          )}
        </div>
        <div style={sec}>备份与钩子</div>
        <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12 }}>
          <Field label="备份保留份数"><input className="input mono" disabled value="10" title="固定滚动保留 10 份" /></Field>
          <Field label="额外备份文件" hint="随制品一起备份的配置文件">
            <input className="input mono" style={{ fontSize: 12.5 }} disabled={!edit}
              value={(config.extraFiles || []).join(", ")} onChange={(e) => set("extraFiles", e.target.value.split(/,\s*/).filter(Boolean))} />
          </Field>
        </div>
        {app.type === "static-nginx" || app.type === "tomcat-war" ? (
          <Field label="部署后 reload 钩子(白名单动作,服务端按类型映射)">
            <label style={{ display: "flex", alignItems: "center", gap: 10, fontSize: 13 }}>
              <Switch on={!!config.reload} onChange={(v) => set("reload", v)} />
              {app.type === "static-nginx"
                ? ((config.nginxContainer || "").trim() ? `部署后 docker restart ${config.nginxContainer.trim()}` : "部署后 nginx -s reload")
                : "部署后 systemctl restart tomcat"}
            </label>
          </Field>
        ) : null}
        {app.type === "static-nginx" ? (
          <Field label="nginx 容器名(Docker 部署时填,留空=宿主机 nginx)" hint="填了则 reload 改为 docker restart <容器名>;仅字母数字与 _ . -">
            <input className="input mono" style={{ fontSize: 12.5 }} disabled={!edit} placeholder="nginx-proxy"
              value={config.nginxContainer || ""} onChange={(e) => set("nginxContainer", e.target.value)} />
          </Field>
        ) : null}
        {app.type === "java-jar" ? (
          <>
            <Field label="应用参数" hint="传给应用，位于 JAR 路径之后。">{ipt("appArgs")}</Field>
            <JavaLaunchPreview path={config.path} runner={config.runner} pm2Name={config.pm2Name}
              jvm={config.jvm} appArgs={config.appArgs} status={launchStatus} />
          </>
        ) : null}
        {config.runner === "pm2" ? (
          <Field label="pm2 接管进程名(可选)" hint="填已有 pm2 进程名/ID → 部署自动定位该进程实际运行的制品并替换 + pm2 restart(Java 取启动参数里 -jar 的 jar,node/python/原生取 pm_exec_path),无需对齐路径;留空 = Mooncell 托管(deploy-<id>)">
            <input className="input mono" style={{ fontSize: 12.5 }} disabled={!edit} placeholder="如 my-app(留空=托管)"
              value={config.pm2Name || ""} onChange={(e) => set("pm2Name", e.target.value)} />
          </Field>
        ) : null}
        {app.type !== "tongweb-war" ? (
          <Field label="环境变量" hint="标记为「敏感」的值在配置页掩码回显、不进审计明文;下发 Agent 时一律作为进程环境注入">
            <EnvEditor vars={config.envVars} editable={edit} onChange={(v) => set("envVars", v)} />
          </Field>
        ) : null}
        <Field label="日志文件路径(每行一条,在线 tail 需具体文件,不支持通配/~)">
          <textarea className="textarea mono" style={{ fontSize: 12.5 }} rows={2} disabled={!edit}
            value={(config.logPaths || []).join("\n")} onChange={(e) => set("logPaths", e.target.value.split("\n").filter(Boolean))}></textarea>
        </Field>
      </div>
    </div>
  );
}

// ---------- 详情页 ----------
function AppDetailPage({ appId, tab, onTab }) {
  const store = useMC();
  const app = store.apps.find((a) => a.id === appId);
  const [deploying, setDeploying] = React.useState(false);
  const [lifecycleAction, setLifecycleAction] = React.useState(null);
  const [restoreBackup, setRestoreBackup] = React.useState(null);
  // bakCount 与 BackupsTab 列表同源:真实应用由 Agent 列表回传,演示应用用 store.backups。
  const [bakCount, setBakCount] = React.useState(0);
  const onBakCount = React.useCallback((n) => setBakCount(n), []);
  const [releasePage, setReleasePage] = React.useState(null);
  const [releaseOffset, setReleaseOffset] = React.useState(0);
  const [releaseError, setReleaseError] = React.useState("");
  const [releaseRefresh, setReleaseRefresh] = React.useState(0);
  const releaseRevision = store.backupRevision[appId];
  const hasApp = !!app;
  React.useEffect(() => {
    if (!hasApp) return;
    const controller = new AbortController();
    setReleaseError("");
    listAppReleases(appId, releaseOffset, controller.signal).then((result) => {
      if (!controller.signal.aborted) setReleasePage(result);
    }).catch((err) => { if (!controller.signal.aborted) setReleaseError(err.message); });
    return () => controller.abort();
  }, [hasApp, appId, releaseOffset, releaseRevision, releaseRefresh]);
  if (!app) return <EmptyState icon="box" title="应用不存在" action={<Btn onClick={() => store.nav("apps")}>返回列表</Btn>} />;

  const relCount = releasePage?.total;
  // 启停只对进程类(go/java/python/node,有 systemd/pm2 单元);static 无进程、tomcat 容器托管(无单元),不显示。
  const canRun = isProcessType(app.type) && store.can("write");
  const canWrite = store.can("write");
  const lifecycleBusy = lifecycleAction !== null;
  const canStart = app.status === "stopped" || app.status === "failed";
  const canStop = app.status === "running";
  async function runLifecycle(action) {
    if (lifecycleBusy) return;
    setLifecycleAction(action);
    try {
      await store.runAppLifecycle(app, action);
    } finally {
      setLifecycleAction(null);
    }
  }

  return (
    <div>
      <div style={{ display: "flex", alignItems: "center", flexWrap: "wrap", gap: 12, marginBottom: 6 }}>
        <h2 style={{ fontSize: 20, letterSpacing: "-0.015em" }}>{app.name}</h2>
        <TypeBadge type={app.type} />
        <StatusBadge status={app.status} />
        {app.operationLocked ? <Badge tone={app.operationUnlocked ? "success" : "warn"}>
          {app.operationLockUnavailable ? "待重新关联 Agent" : app.operationUnlocked ? "本会话已解锁" : "操作已锁定"}
        </Badge> : null}
        <div style={{ flex: 1 }}></div>
        {canRun && canStop ? <Btn icon="stop" disabled={lifecycleBusy} onClick={() => runLifecycle("stop")}>
          {lifecycleAction === "stop" ? "停止中…" : "停止"}
        </Btn> : null}
        {canRun && canStart ? <Btn icon="play" disabled={lifecycleBusy} onClick={() => runLifecycle("start")}>
          {lifecycleAction === "start" ? "启动中…" : "启动"}
        </Btn> : null}
        {canRun && canStop ? <Btn icon="rotate" disabled={lifecycleBusy} onClick={() => runLifecycle("restart")}>
          {lifecycleAction === "restart" ? "重启中…" : "重启"}
        </Btn> : null}
        {canWrite ? <Btn variant="primary" icon="upload" disabled={lifecycleBusy} onClick={async () => { if (await store.ensureAppUnlocked(app, "部署")) setDeploying(true); }}>部署新版本</Btn> : null}
      </div>
      <div className="mono" style={{ fontSize: 12, color: "var(--muted-fg)", marginBottom: tab === "logs" ? 7 : 16 }}>
        {app.id} · {app.path}
      </div>

      <Tabs style={{ marginBottom: tab === "logs" ? 8 : 18 }} active={tab} onChange={(next) => {
        if (next !== "releases") setReleaseOffset(0);
        onTab(next);
      }} tabs={[
        { id: "overview", label: "概览", icon: "gauge" },
        { id: "releases", label: "部署记录", icon: "layers", count: relCount },
        { id: "backups", label: "备份", icon: "archive", count: bakCount },
        { id: "logs", label: "实时日志", icon: "terminal" },
        { id: "config", label: "配置", icon: "settings" },
      ]} />

      {tab === "overview" ? <OverviewTab app={app} releases={releasePage?.items || []} /> : null}
      {tab === "releases" ? <ReleasesTab page={releasePage} error={releaseError} offset={releaseOffset}
        onOffset={(next) => { setReleasePage(null); setReleaseOffset(next); }}
        onRetry={() => setReleaseRefresh((v) => v + 1)} /> : null}
      {/* BackupsTab 始终挂载(隐藏非当前 tab),以便角标与列表共用 Agent 真实计数,不因切 tab 丢数。 */}
      <div style={{ display: tab === "backups" ? undefined : "none" }}>
        <BackupsTab app={app} onRestore={async (backup) => { if (await store.ensureAppUnlocked(app, "还原")) setRestoreBackup(backup); }} onCount={onBakCount} />
      </div>
      {tab === "logs" ? <LogViewer app={app} key={app.id} /> : null}
      {tab === "config" ? <ConfigTab app={app} /> : null}

      <DeployDialog app={app} open={deploying} onClose={() => setDeploying(false)} />
      <RestoreDialog app={app} backup={restoreBackup} open={!!restoreBackup} onClose={() => setRestoreBackup(null)} />
    </div>
  );
}

export { AppDetailPage, LogViewer, OverviewTab, ConfigTab };
