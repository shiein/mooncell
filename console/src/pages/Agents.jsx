// Mooncell — Agent 管理(仅 admin):注册 / 删除 / 连通性测试 / 自更新(按架构推送升级包)
import React from 'react';
import { useMC, fmtTime } from '../lib/data.js';
import { Btn, Field, Icon, Badge, Checkbox, Spinner, EmptyState, Dialog, Select, toast, confirmDialog } from '../components/primitives.jsx';
import { PageHead } from '../components/Shell.jsx';
import {
  listAgentNodes, addAgentNode, removeAgentNode, pingAgentNode,
  listAgentBinaries, uploadAgentBinary, updateAgentNode,
} from '../lib/api.js';

// archOf "linux/amd64" → "amd64"(仅放开 linux x86/arm)
const archOf = (os) => {
  const m = /^linux\/(amd64|arm64)$/.exec(os || "");
  return m ? m[1] : "";
};

const pingInfoOf = (res) => res && res.ok
  ? { ok: true, version: res.version, os: res.os }
  : { ok: false, code: res && res.code, error: (res && res.error) || "Agent 不可达" };

function AgentsPage() {
  const store = useMC();
  const [agents, setAgents] = React.useState(null);
  const [listErr, setListErr] = React.useState(false); // 列表拉取失败(旧实现把 null 折成空数组,伪装成"无 Agent")
  const [open, setOpen] = React.useState(false);
  const [editingAgent, setEditingAgent] = React.useState(null);
  const [info, setInfo] = React.useState({});   // id -> {ok, version, os}
  const [bins, setBins] = React.useState([]);    // [{arch, version, ...}]
  const [updating, setUpdating] = React.useState({}); // id -> bool
  const [selected, setSelected] = React.useState(() => new Set());
  const [batch, setBatch] = React.useState(null);
  const mounted = React.useRef(false);

  const binByArch = React.useMemo(() => Object.fromEntries(bins.map((b) => [b.arch, b])), [bins]);

  const reloadBins = React.useCallback(() => { listAgentBinaries().then(setBins); }, []);
  const refreshAgent = React.useCallback(async (id) => {
    const res = await pingAgentNode(id);
    setInfo((m) => ({ ...m, [id]: pingInfoOf(res) }));
  }, []);

  // 拉 agent 列表后,对每台并发探测一次,拿到在线/版本/架构。
  // 失败时 listErr=true,不折成空数组——空数组表示"确实没有 Agent",失败表示"拉不到"。
  const reload = React.useCallback(() => {
    listAgentNodes().then((list) => {
      if (list == null) { setListErr(true); return; }
      setListErr(false);
      setAgents(list);
      setInfo({});
      setSelected(new Set());
      list.forEach((a) => refreshAgent(a.id));
    });
  }, [refreshAgent]);
  React.useEffect(() => {
    mounted.current = true;
    reload();
    reloadBins();
    return () => { mounted.current = false; };
  }, [reload, reloadBins]);

  if (!store.can("admin")) {
    return <EmptyState icon="shield" title="无权访问" desc="Agent 管理仅管理员可见" />;
  }

  const onDelete = async (a) => {
    // 删除前提示该 Agent 上是否有应用、其中多少在运行,避免误删后失去对这些应用的部署/管理能力。
    const onThis = (store.apps || []).filter((x) => (x.agentId || "default") === a.id);
    const running = onThis.filter((x) => x.status === "running" || x.status === "static").length;
    let msg = `确认移除 Agent「${a.name}」?`;
    if (onThis.length) {
      msg += `\n\n该 Agent 上有 ${onThis.length} 个应用` + (running ? `(其中 ${running} 个运行中)` : "") +
        `,移除后将无法对它们部署/启停/看日志;目标机上已在跑的服务不受影响、仍会继续运行。`;
    }
    msg += `\n\n此操作不可恢复。`;
    const ok = await confirmDialog({ title: "移除 Agent", message: msg, confirmText: "移除", tone: "danger" });
    if (!ok) return;
    try { await removeAgentNode(a.id); toast(`已移除 Agent ${a.name}`); reload(); }
    catch (e) { toast(e.message || "删除失败", { tone: "error" }); }
  };

  const rows = (agents || []).map((agent) => {
    const ping = info[agent.id];
    const arch = ping?.ok ? archOf(ping.os) : "";
    const pkg = binByArch[arch];
    const isLatest = pkg && pkg.version === ping.version;
    return { agent, ping, arch, pkg, isLatest };
  });
  const eligible = listErr ? [] : rows.filter(({ pkg, isLatest, agent }) => pkg?.sha256 && !isLatest && !updating[agent.id]);
  const eligibleIds = new Set(eligible.map(({ agent }) => agent.id));
  const selectedRows = eligible.filter(({ agent }) => selected.has(agent.id));
  const allSelected = eligible.length > 0 && selectedRows.length === eligible.length;
  const batchRunning = batch?.phase === "running";
  const singleRunning = Object.values(updating).some(Boolean);
  const updateBusy = singleRunning || batchRunning;

  const update = async (id, expectedSha256) => {
    setUpdating((m) => ({ ...m, [id]: true }));
    try {
      const res = await updateAgentNode(id, expectedSha256);
      if (!res.confirmed || !res.version) throw new Error("未确认 Agent 以目标版本重新上线");
      setInfo((m) => ({ ...m, [id]: { ...m[id], version: res.version } }));
      return { status: "success", message: `已上线 ${res.version}` };
    } catch (e) {
      refreshAgent(id);
      return e.code === "AGENT_ALREADY_CURRENT"
        ? { status: "skipped", message: e.message }
        : { status: "failed", message: e.message || "更新失败" };
    } finally {
      setUpdating((m) => ({ ...m, [id]: false }));
    }
  };

  const doUpdate = async ({ agent: a, ping: inf, arch, pkg: target, isLatest: same }) => {
    // 版本号相同也允许更新:常用于忘记改版本号时强制重新推送覆盖(Agent 端只校验声明版本==二进制自报版本,不拒同版本)。
    const ok = await confirmDialog({
      title: same ? "重新推送当前版本" : "更新 Agent",
      message: same
        ? `${a.name} 当前已是 ${target.version}。将重新推送 linux/${arch} 升级包并就地重启(版本号不变,用于忘改版本号时强制覆盖)。继续?`
        : `将把 ${a.name} 从 ${inf.version || "?"} 更新到 ${target.version}(linux/${arch}),Agent 会就地重启。继续?`,
      confirmText: same ? "重新推送" : "更新", icon: "rotate",
    });
    if (!ok) return;
    const result = await update(a.id);
    toast(`${a.name} · ${result.message}`, { tone: result.status === "failed" ? "error" : "success" });
  };

  const openBatch = () => setBatch({
    phase: "confirm",
    targets: selectedRows.map(({ agent, ping, arch, pkg }) => ({
      id: agent.id, name: agent.name, from: ping.version, arch,
      to: pkg.version, sha256: pkg.sha256, status: "pending",
    })),
  });
  const startBatch = async () => {
    const { targets } = batch;
    setBatch({ phase: "running", targets });
    setSelected(new Set());
    const setResult = (id, result) => setBatch((prev) => ({
      ...prev, targets: prev.targets.map((item) => item.id === id ? { ...item, ...result } : item),
    }));
    for (const { id, sha256 } of targets) {
      if (!mounted.current) return;
      setResult(id, { status: "running" });
      setResult(id, await update(id, sha256));
    }
    setBatch((prev) => ({ ...prev, phase: "done" }));
  };

  return (
    <div>
      <PageHead title="Agent 管理" desc="Console 可管多台 Agent · 应用部署时按目标机路由 · 支持按架构统一推送自更新"
        actions={<Btn variant="primary" icon="plus" disabled={batchRunning} onClick={() => { setEditingAgent(null); setOpen(true); }}>注册 Agent</Btn>} />

      <div className="card" style={{ overflowX: "auto", marginBottom: 14 }}>
        {selectedRows.length ? (
          <div style={{ display: "flex", alignItems: "center", gap: 10, padding: "10px 14px", borderBottom: "1px solid var(--border)" }}>
            <span>已选 {selectedRows.length} 台</span>
            <Btn size="sm" variant="primary" icon="rotate" disabled={updateBusy} onClick={openBatch}>批量更新</Btn>
            <Btn size="sm" variant="ghost" disabled={updateBusy} onClick={() => setSelected(new Set())}>清除选择</Btn>
          </div>
        ) : null}
        <table className="table">
          <thead><tr>
            <th style={{ width: 34 }} title="全选在线、有对应架构升级包且版本不同的 Agent">
              <Checkbox ariaLabel="全选可更新 Agent" checked={allSelected} disabled={updateBusy || !eligible.length}
                onChange={(checked) => setSelected(checked ? eligibleIds : new Set())} />
            </th>
            <th>名称</th><th>地址</th><th>类型</th><th>状态</th><th>版本</th><th style={{ width: 150 }}></th>
          </tr></thead>
          <tbody>
            {rows.map((row) => {
              const { agent: a, ping: inf, pkg: target, arch, isLatest } = row;
              const canSelect = eligibleIds.has(a.id);
              const rowBusy = batchRunning || updating[a.id];
              return (
                <tr key={a.id}>
                  <td title={isLatest ? "已是目标版本，可单台重新推送" : undefined}>
                    <Checkbox ariaLabel={`选择 ${a.name}`} checked={canSelect && selected.has(a.id)}
                      disabled={updateBusy || !canSelect} onChange={(checked) => setSelected((prev) => {
                        const next = new Set(prev);
                        if (checked) next.add(a.id);
                        else next.delete(a.id);
                        return next;
                      })} />
                  </td>
                  <td><span style={{ fontWeight: 600 }}>{a.name}</span></td>
                  <td><span className="mono" style={{ fontSize: 12 }}>{a.addr}</span></td>
                  <td>{a.id === "default" ? <Badge tone="info">内置默认</Badge> : <Badge tone="default">远端</Badge>}</td>
                  <td>
                    {!inf ? <Spinner size={12} /> :
                      inf.ok ? <Badge tone="success" dot>在线{inf.os ? " · " + inf.os : ""}</Badge> :
                        inf.code === "AGENT_AUTH_FAILED" ? <Badge tone="error" dot>共享 token 错误</Badge> :
                          <Badge tone="error" dot>不可达</Badge>}
                  </td>
                  <td>
                    <span className="mono" style={{ fontSize: 12 }}>{inf && inf.ok ? inf.version : "—"}</span>
                    {isLatest ? <Badge tone="success" style={{ marginLeft: 6 }}>最新</Badge> :
                      target ? <Badge tone="warn" style={{ marginLeft: 6 }}>可更新 {target.version}</Badge> : null}
                  </td>
                  <td>
                    <div style={{ display: "flex", gap: 6, justifyContent: "flex-end" }}>
                      <Btn size="sm" variant="ghost" icon="zap" title="连通性测试" disabled={rowBusy}
                        onClick={() => { setInfo((m) => ({ ...m, [a.id]: undefined })); refreshAgent(a.id); }} />
                      <Btn size="sm" variant={isLatest ? "ghost" : "primary"} icon="rotate" disabled={!target || rowBusy || listErr}
                        title={!inf || !inf.ok ? (inf && inf.error) || "Agent 不可达" : !target ? `未上传 linux/${arch || "?"} 升级包` : isLatest ? `已是最新 ${target.version} · 点击可强制重新推送(忘改版本号时用)` : `更新到 ${target.version}`}
                        onClick={() => doUpdate(row)}>{updating[a.id] ? <Spinner size={12} /> : "更新"}</Btn>
                      {a.id === "default" ? null : <>
                        <Btn size="sm" variant="ghost" icon="settings" title="编辑 Agent" disabled={rowBusy}
                          onClick={() => { setEditingAgent(a); setOpen(true); }} />
                        <Btn size="sm" variant="ghost" icon="trash" title="移除" disabled={rowBusy} onClick={() => onDelete(a)} />
                      </>}
                    </div>
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
        {agents === null && !listErr ? <div style={{ padding: 24, textAlign: "center" }}><Spinner size={16} /></div> : null}
        {listErr ? (
          <EmptyState icon="alert" title="加载 Agent 列表失败" desc="请稍后重试"
            action={<Btn variant="primary" icon="rotate" onClick={reload}>重试</Btn>} />
        ) : null}
        {!listErr && agents && agents.length === 0 ? <EmptyState icon="server" title="暂无 Agent" desc="点击右上角「注册 Agent」添加远端 Agent" /> : null}
      </div>

      <AgentBinariesCard bins={bins} onChanged={reloadBins} />

      {batch ? <AgentBatchUpdateDialog batch={batch}
        onClose={() => { if (!batchRunning) setBatch(null); }} onStart={startBatch} /> : null}
      <AddAgentDialog open={open} agent={editingAgent} onClose={() => setOpen(false)} onAdded={() => { setOpen(false); reload(); }} />
    </div>
  );
}

const updateStatus = {
  pending: ["等待更新", "default"],
  running: ["更新中", "info"],
  success: ["成功", "success"],
  failed: ["失败", "error"],
  skipped: ["已跳过", "warn"],
};

function AgentBatchUpdateDialog({ batch, onClose, onStart }) {
  const { targets, phase } = batch;
  const confirming = phase === "confirm";
  const running = phase === "running";
  const count = (status) => targets.filter((item) => item.status === status).length;
  return (
    <Dialog open onClose={onClose} noClose={running} width={600} title="批量更新 Agent"
      desc="所选 Agent 将逐台更新并重启，请保持此页面打开。"
      foot={confirming ? <>
        <Btn variant="ghost" onClick={onClose}>取消</Btn>
        <Btn variant="primary" icon="rotate" onClick={onStart}>确认更新 {targets.length} 台</Btn>
      </> : <Btn variant="primary" disabled={running} onClick={onClose}>{running ? "正在更新" : "完成"}</Btn>}>
      {!confirming ? <p role="status" style={{ marginBottom: 12 }}>
        成功 {count("success")} 台 · 失败 {count("failed")} 台 · 跳过 {count("skipped")} 台 · 共 {targets.length} 台
      </p> : null}
      <ul style={{ display: "grid", gap: 8 }}>
        {targets.map(({ id, name, arch, from, to, status, message }) => (
          <li key={id} className="card card-pad" style={{ boxShadow: "none", overflowWrap: "anywhere" }}>
            <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: 8 }}>
              <strong>{name}</strong>
              {!confirming ? <Badge tone={updateStatus[status][1]}>{updateStatus[status][0]}</Badge> : null}
            </div>
            <div className="mono" style={{ fontSize: 12, color: "var(--muted-fg)" }}>
              linux/{arch} · {from || "未知"} → {to}
            </div>
            {message ? <div style={{ fontSize: 12, marginTop: 5 }}>{message}</div> : null}
          </li>
        ))}
      </ul>
    </Dialog>
  );
}

// Agent 升级包:按架构上传一次,供推送给同架构的各 Agent。
function AgentBinariesCard({ bins, onChanged }) {
  const [arch, setArch] = React.useState("amd64");
  const [version, setVersion] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const fileRef = React.useRef(null);
  const byArch = Object.fromEntries(bins.map((b) => [b.arch, b]));

  const submit = async () => {
    const file = fileRef.current && fileRef.current.files[0];
    if (!file) { toast("请选择 agent 二进制文件", { tone: "warn" }); return; }
    if (!version.trim()) { toast("请填版本号", { tone: "warn" }); return; }
    setBusy(true);
    try {
      await uploadAgentBinary(file, arch, version.trim());
      toast(`已上传 linux/${arch} ${version.trim()}`);
      setVersion(""); if (fileRef.current) fileRef.current.value = "";
      onChanged();
    } catch (e) {
      toast(e.message || "上传失败", { tone: "error" });
    } finally { setBusy(false); }
  };

  return (
    <div className="card card-pad">
      <h4 style={{ fontSize: 13.5, marginBottom: 4, display: "flex", alignItems: "center", gap: 7 }}><Icon name="server" size={14} style={{ color: "var(--primary)" }} />Agent 升级包</h4>
      <div style={{ fontSize: 12, color: "var(--muted-fg)", marginBottom: 12 }}>按架构上传 agent 二进制(linux amd64 / arm64),上方各 Agent 的「更新」会推送匹配架构的最新包并自更新重启。</div>

      <div style={{ display: "flex", gap: 16, marginBottom: 14, flexWrap: "wrap" }}>
        {["amd64", "arm64"].map((ar) => (
          <div key={ar} className="card" style={{ padding: "10px 14px", boxShadow: "none", background: "var(--bg)", minWidth: 200 }}>
            <div style={{ fontSize: 12.5, fontWeight: 600 }}>linux/{ar}</div>
            {byArch[ar]
              ? <div style={{ fontSize: 12, color: "var(--muted-fg)", marginTop: 3 }}>
                  <span className="mono" style={{ color: "var(--fg)" }}>{byArch[ar].version}</span> · {(byArch[ar].size / 1048576).toFixed(1)} MB · {fmtTime(byArch[ar].time)}
                </div>
              : <div style={{ fontSize: 12, color: "var(--muted-fg)", marginTop: 3 }}>未上传</div>}
          </div>
        ))}
      </div>

      <div style={{ display: "flex", gap: 10, alignItems: "flex-end", flexWrap: "wrap" }}>
        <div style={{ width: 130 }}><Field label="架构"><Select value={arch} onChange={setArch} options={[{ value: "amd64", label: "linux/amd64" }, { value: "arm64", label: "linux/arm64" }]} /></Field></div>
        <div style={{ width: 150 }}><Field label="版本号"><input className="input mono" value={version} onChange={(e) => setVersion(e.target.value)} placeholder="v0.2.0" /></Field></div>
        <div><Field label="二进制文件"><input ref={fileRef} type="file" className="input" style={{ fontSize: 12, paddingTop: 6 }} /></Field></div>
        <Btn variant="primary" icon="upload" disabled={busy} onClick={submit}>{busy ? <Spinner size={12} /> : "上传"}</Btn>
      </div>
      <div style={{ fontSize: 11.5, color: "var(--muted-fg)", marginTop: 10 }}>
        上传时校验确为该架构的 linux ELF;推送后 Agent 端再次校验 sha256 + 架构 + 自检,任一不过即保持旧版(无损)。纯 nohup 模式下 Agent 用 self-exec 同 PID 重启。
      </div>
    </div>
  );
}

function AddAgentDialog({ open, agent, onClose, onAdded }) {
  const [name, setName] = React.useState("");
  const [addr, setAddr] = React.useState("");
  const [token, setToken] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  React.useEffect(() => { if (open) { setName(agent?.name || ""); setAddr(agent?.addr || ""); setToken(""); setBusy(false); } }, [open, agent]);

  const submit = async () => {
    if (!name.trim() || !addr.trim() || (!agent && !token)) { toast("请填写名称、地址和所需的 token", { tone: "warn" }); return; }
    setBusy(true);
    try {
      await addAgentNode({ name: name.trim(), addr: addr.trim(), token }, agent?.id);
      toast(agent ? `已更新 Agent ${name.trim()}` : `已注册 Agent ${name.trim()}`);
      onAdded();
    } catch (e) {
      toast(e.message || "注册失败", { tone: "error" });
      setBusy(false);
    }
  };

  return (
    <Dialog open={open} onClose={onClose} width={480} title={agent ? "编辑远端 Agent" : "注册远端 Agent"}
      foot={<React.Fragment>
        <Btn variant="ghost" onClick={onClose}>取消</Btn>
        <Btn variant="primary" icon="check" disabled={busy} onClick={submit}>{busy ? <Spinner size={12} /> : agent ? "保存" : "注册"}</Btn>
      </React.Fragment>}>
      <div style={{ display: "flex", flexDirection: "column", gap: 13 }}>
        <Field label="名称"><input className="input" value={name} onChange={(e) => setName(e.target.value)} placeholder="如 机房B-应用服务器" /></Field>
        <Field label="地址(host:port)"><input className="input mono" value={addr} onChange={(e) => setAddr(e.target.value)} placeholder="10.0.2.15:9100" /></Field>
        <Field label="共享 token" hint={agent ? "主机不变时，留空保留原 token。" : undefined}><input className="input mono" type="password" value={token} onChange={(e) => setToken(e.target.value)} placeholder="须与该 Agent config.toml 的 token 一致" /></Field>
        <div style={{ display: "flex", gap: 9, padding: "10px 13px", borderRadius: 9, fontSize: 12.5, background: "var(--info-soft)", color: "var(--info)" }}>
          <Icon name="server" size={15} style={{ flex: "none", marginTop: 1 }} />
          <span>注册后可在新建应用时选择该 Agent 作为部署目标。</span>
        </div>
      </div>
    </Dialog>
  );
}

export { AgentsPage };
