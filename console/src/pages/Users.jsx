// Mooncell — 用户管理(仅 admin):创建普通用户(用户名/密码/授权应用)、列表、改授权、删除
import React from 'react';
import { useMC, fmtTime } from '../lib/data.js';
import { Btn, Field, Icon, Badge, Spinner, EmptyState, Dialog, toast, Checkbox } from '../components/primitives.jsx';
import { PageHead } from '../components/Shell.jsx';
import { useAsync } from '../lib/async.js';
import { listUsers, createUser, updateUser, deleteUser } from '../lib/api.js';
import { listDataResources } from '../lib/dataresource-api.js';
import { listServerResources } from '../lib/serverops-api.js';
import { listRemoteBrowserSites } from '../lib/remotebrowser-api.js';
import { etlApi } from '../etl/api.js';

function UsersPage({ features }) {
  const store = useMC();
  const etlOn = !!(features && features.etl); // ETL 模块未启用时不显示数据集成列与授权区块
  const rbOn = !!(features && features.remoteBrowser); // 远程浏览器未启用时不显示该列与授权区块
  const [open, setOpen] = React.useState(false);
  const [editUser, setEditUser] = React.useState(null);
  const { data: users, error, loading, retry } = useAsync(listUsers, []);

  if (!store.can("admin")) {
    return <EmptyState icon="shield" title="无权访问" desc="用户管理仅管理员可见" />;
  }

  const onDelete = async (u) => {
    if (u.username === store.user) { toast("不能删除当前登录账号", { tone: "warn" }); return; }
    try {
      await deleteUser(u.username);
      toast(`已删除用户 ${u.username}`);
      retry();
    } catch (e) {
      toast(e.message || "删除失败", { tone: "error" });
    }
  };

  const appName = (id) => {
    const a = (store.apps || []).find((x) => x.id === id);
    return a ? a.name : id;
  };

  return (
    <div>
      <PageHead title="用户管理" desc="创建用户并授权可访问的应用 · 普通用户仅能部署与查看授权应用"
        actions={<Btn variant="primary" icon="plus" onClick={() => setOpen(true)}>新建用户</Btn>} />

      <div className="card" style={{ overflow: "hidden" }}>
        <table className="table">
          <thead><tr><th>用户名</th><th>角色</th><th>授权应用</th><th>数据资源</th>{etlOn ? <th>数据集成</th> : null}<th>服务器</th>{rbOn ? <th>远程浏览器</th> : null}<th>创建时间</th><th style={{ width: 120 }}></th></tr></thead>
          <tbody>
            {(users || []).map((u) => (
              <tr key={u.username}>
                <td>
                  <span style={{ fontWeight: 600 }}>{u.username}</span>
                  {u.username === store.user ? <span style={{ fontSize: 11, color: "var(--muted-fg)", marginLeft: 6 }}>(我)</span> : null}
                </td>
                <td><Badge tone={u.role === "admin" ? "error" : "info"}>{u.role === "admin" ? "管理员" : "用户"}</Badge></td>
                <td>
                  {u.role === "admin" ? (
                    <span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>全部应用</span>
                  ) : (u.appIds || []).length === 0 ? (
                    <span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>未授权</span>
                  ) : (
                    <div style={{ display: "flex", flexWrap: "wrap", gap: 4 }}>
                      {(u.appIds || []).map((id) => (
                        <span key={id} className="code-chip" style={{ fontSize: 11 }} title={id}>{appName(id)}</span>
                      ))}
                    </div>
                  )}
                </td>
                <td>
                  {u.role === "admin" ? (
                    <span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>全部资源</span>
                  ) : !(u.dataResourceGrants || []).length ? (
                    <span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>未授权</span>
                  ) : (
                    <span style={{ fontSize: 12.5 }}>{(u.dataResourceGrants || []).length} 项</span>
                  )}
                </td>
                {etlOn ? (
                <td>
                  {u.role === "admin" ? (
                    <span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>全部定义</span>
                  ) : !(u.etlGrants || []).length ? (
                    <span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>未授权</span>
                  ) : (
                    <span style={{ fontSize: 12.5 }}>{(u.etlGrants || []).length} 项</span>
                  )}
                </td>
                ) : null}
                <td>
                  {u.role === "admin" ? (
                    <span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>全部</span>
                  ) : !(u.serverResourceGrants || []).length ? (
                    <span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>未授权</span>
                  ) : (
                    <span style={{ fontSize: 12.5 }}>{(u.serverResourceGrants || []).length} 项</span>
                  )}
                </td>
                {rbOn ? (
                <td>
                  {u.role === "admin" ? (
                    <span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>全部站点</span>
                  ) : !(u.remoteBrowserGrants || []).length ? (
                    <span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>未授权</span>
                  ) : (
                    <span style={{ fontSize: 12.5 }}>{(u.remoteBrowserGrants || []).length} 项</span>
                  )}
                </td>
                ) : null}
                <td><span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>{fmtTime(u.createdAt)}</span></td>
                <td>
                  <div style={{ display: "flex", gap: 4, justifyContent: "flex-end" }}>
                    {u.role !== "admin" ? (
                      <Btn size="sm" variant="ghost" icon="settings" title="编辑授权" onClick={() => setEditUser(u)}></Btn>
                    ) : null}
                    <Btn size="sm" variant="ghost" icon="trash" title="删除用户"
                      disabled={u.username === store.user}
                      onClick={() => onDelete(u)}></Btn>
                  </div>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        {loading ? <div style={{ padding: 24, textAlign: "center" }}><Spinner size={16} /></div> : null}
        {!loading && error ? (
          <EmptyState icon="alert" title="加载用户列表失败" desc={error.message || "请稍后重试"}
            action={<Btn variant="primary" icon="rotate" onClick={retry}>重试</Btn>} />
        ) : null}
        {!loading && !error && users && users.length === 0 ? <EmptyState icon="user" title="暂无用户" /> : null}
      </div>

      <CreateUserDialog open={open} apps={store.apps || []} etlOn={etlOn} rbOn={rbOn} onClose={() => setOpen(false)}
        onCreated={() => { setOpen(false); retry(); }} />
      <EditUserDialog user={editUser} apps={store.apps || []} etlOn={etlOn} rbOn={rbOn} open={!!editUser}
        onClose={() => setEditUser(null)} onSaved={() => { setEditUser(null); retry(); }} />
    </div>
  );
}

function AppPicker({ apps, selected, onChange }) {
  if (!apps.length) {
    return <div style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>暂无应用可授权,请先在「应用」中创建</div>;
  }
  const toggle = (id) => {
    const set = new Set(selected);
    set.has(id) ? set.delete(id) : set.add(id);
    onChange([...set]);
  };
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 6, maxHeight: 220, overflowY: "auto",
      border: "1px solid var(--border)", borderRadius: 8, padding: "8px 10px" }}>
      {apps.map((a) => (
        <label key={a.id} style={{ display: "flex", alignItems: "center", gap: 8, fontSize: 13, cursor: "pointer" }}>
          <Checkbox checked={selected.includes(a.id)} onChange={() => toggle(a.id)} ariaLabel={a.name} />
          <span style={{ fontWeight: 500 }}>{a.name}</span>
          <span className="mono" style={{ fontSize: 11, color: "var(--muted-fg)" }}>{a.id}</span>
        </label>
      ))}
    </div>
  );
}

function DataResourceGrantPicker({ resources, grants, onChange }) {
  const byId = Object.fromEntries((grants || []).map((g) => [g.resourceId, g.accessMode]));
  const setMode = (resourceId, mode) => {
    const next = (grants || []).filter((g) => g.resourceId !== resourceId);
    if (mode) next.push({ resourceId, accessMode: mode });
    onChange(next);
  };
  if (!resources.length) {
    return <div style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>暂无数据资源，请先在「数据资源」中创建</div>;
  }
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 6, maxHeight: 220, overflowY: "auto",
      border: "1px solid var(--border)", borderRadius: 8, padding: "8px 10px" }}>
      {resources.map((r) => (
        <div key={r.id} style={{ display: "flex", alignItems: "center", gap: 8, fontSize: 13 }}>
          <span style={{ flex: 1, fontWeight: 500, overflow: "hidden", textOverflow: "ellipsis" }}>{r.name}</span>
          <select className="input" style={{ width: 110, padding: "4px 8px" }}
            value={byId[r.id] || ""}
            onChange={(e) => setMode(r.id, e.target.value)}>
            <option value="">无权限</option>
            <option value="read">只读</option>
            <option value="write">读写</option>
          </select>
        </div>
      ))}
    </div>
  );
}

/** 数据集成授权：按定义授予 使用(查看+运行)/编辑(含修改/调度/复制)。 */
function EtlGrantPicker({ definitions, grants, onChange }) {
  const byId = Object.fromEntries((grants || []).map((g) => [g.definitionId, g.accessMode]));
  const setMode = (definitionId, mode) => {
    const next = (grants || []).filter((g) => g.definitionId !== definitionId);
    if (mode) next.push({ definitionId, accessMode: mode });
    onChange(next);
  };
  if (!definitions.length) {
    return <div style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>暂无数据集成定义，请先在「数据集成」中创建</div>;
  }
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 6, maxHeight: 220, overflowY: "auto",
      border: "1px solid var(--border)", borderRadius: 8, padding: "8px 10px" }}>
      {definitions.map((d) => (
        <div key={d.id} style={{ display: "flex", alignItems: "center", gap: 8, fontSize: 13 }}>
          <span style={{ flex: 1, fontWeight: 500, overflow: "hidden", textOverflow: "ellipsis" }}>
            {d.kind === 'workflow' ? '作业' : '转换'} · {d.name}
          </span>
          <select className="input" style={{ width: 110, padding: "4px 8px" }}
            value={byId[d.id] || ""}
            onChange={(e) => setMode(d.id, e.target.value)}>
            <option value="">无权限</option>
            <option value="use">使用</option>
            <option value="edit">编辑</option>
          </select>
        </div>
      ))}
    </div>
  );
}

/** 服务器运维授权：第一版仅「可运维」复选框，无只读假象。 */
function ServerResourceGrantPicker({ resources, grants, onChange }) {
  const selected = new Set((grants || []).map((g) => g.resourceId));
  const toggle = (id) => {
    const next = new Set(selected);
    if (next.has(id)) next.delete(id);
    else next.add(id);
    onChange([...next].map((resourceId) => ({ resourceId })));
  };
  if (!resources.length) {
    return <div style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>暂无服务器，请先在「服务器运维」中创建</div>;
  }
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 6, maxHeight: 220, overflowY: "auto",
      border: "1px solid var(--border)", borderRadius: 8, padding: "8px 10px" }}>
      {resources.map((r) => (
        <label key={r.id} style={{ display: "flex", alignItems: "center", gap: 8, fontSize: 13, cursor: "pointer" }}>
          <Checkbox checked={selected.has(r.id)} onChange={() => toggle(r.id)} ariaLabel={r.name} />
          <span style={{ fontWeight: 500 }}>{r.name}</span>
          <span className="mono" style={{ fontSize: 11, color: "var(--muted-fg)" }}>{r.host}:{r.port}</span>
        </label>
      ))}
    </div>
  );
}

function useRemoteGrantSites(open, enabled, user) {
  const [state, setState] = React.useState({ rbSites: [], rbLoadState: "idle" });
  React.useEffect(() => {
    if (!open || !enabled) return;
    let cancelled = false;
    setState({ rbSites: [], rbLoadState: "loading" });
    const fail = () => {
      if (!cancelled) setState({ rbSites: [], rbLoadState: "error" });
    };
    listRemoteBrowserSites().then(({ sites, error }) => {
      if (error) fail();
      else if (!cancelled) setState({ rbSites: sites, rbLoadState: "ok" });
    }, fail);
    return () => { cancelled = true; };
  }, [open, enabled, user]);
  return state;
}

/** 远程浏览器站点授权：按 policyDigest 绑定；过期摘要单列提示，不静默替换（§5.3）。 */
function RemoteBrowserGrantPicker({ sites, loadState, grants, onChange }) {
  if (loadState === "error") {
    return <div style={{ fontSize: 12.5, color: "var(--warn)" }}>站点列表加载失败（保存时将保留原有远程浏览器授权，不会误清空）</div>;
  }
  if (loadState === "loading") {
    return <div style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>正在加载站点清单…</div>;
  }
  if (!sites.length && !grants?.length) {
    return <div style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>暂无已登记的远程浏览器站点（由运维在 sites.toml 配置）</div>;
  }
  const bySite = {};
  (grants || []).forEach((g) => { bySite[g.siteId] = g.policyDigest; });
  const toggle = (site) => {
    const curDigest = bySite[site.id];
    const next = (grants || []).filter((g) => g.siteId !== site.id);
    // 已按当前摘要授权则取消；未授权或摘要已过期时勾选即显式按当前摘要重新授权
    if (curDigest !== site.policyDigest) {
      next.push({ siteId: site.id, policyDigest: site.policyDigest });
    }
    onChange(next);
  };
  const siteIds = new Set(sites.map((s) => s.id));
  const orphanGrants = (grants || []).filter((g) => !siteIds.has(g.siteId));
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 6, maxHeight: 220, overflowY: "auto",
      border: "1px solid var(--border)", borderRadius: 8, padding: "8px 10px" }}>
      {sites.map((s) => {
        const curDigest = bySite[s.id];
        const valid = curDigest === s.policyDigest;
        const stale = !!curDigest && curDigest !== s.policyDigest;
        return (
          <label key={s.id} style={{ display: "flex", alignItems: "center", gap: 8, fontSize: 13, cursor: "pointer" }}>
            <Checkbox checked={valid} onChange={() => toggle(s)} ariaLabel={s.name} />
            <span style={{ fontWeight: 500 }}>{s.name}</span>
            <span className="mono" style={{ fontSize: 11, color: "var(--muted-fg)" }}>{s.id}</span>
            {stale ? <Badge tone="warn">策略已变更·需重新授权</Badge> : null}
          </label>
        );
      })}
      {orphanGrants.length > 0 ? (
        <div style={{ fontSize: 11.5, color: "var(--warn)", marginTop: 4 }}>
          已下线站点：{orphanGrants.map((g) => g.siteId).join("、")}。修改本区授权并保存时将移除。
          <Btn size="sm" onClick={() => onChange(grants.filter((g) => siteIds.has(g.siteId)))}>移除下线站点授权</Btn>
        </div>
      ) : null}
    </div>
  );
}

function CreateUserDialog({ open, onClose, onCreated, apps, etlOn, rbOn }) {
  const [u, setU] = React.useState("");
  const [p, setP] = React.useState("");
  const [appIds, setAppIds] = React.useState([]);
  const [drGrants, setDrGrants] = React.useState([]);
  const [srvGrants, setSrvGrants] = React.useState([]);
  const [etlGrants, setEtlGrants] = React.useState([]);
  const [rbGrants, setRbGrants] = React.useState([]);
  const { rbSites, rbLoadState } = useRemoteGrantSites(open, rbOn);
  const [etlDefs, setEtlDefs] = React.useState([]);
  const [resources, setResources] = React.useState([]);
  const [servers, setServers] = React.useState([]);
  const [busy, setBusy] = React.useState(false);
  React.useEffect(() => {
    if (open) {
      setU(""); setP(""); setAppIds([]); setDrGrants([]); setSrvGrants([]); setEtlGrants([]); setRbGrants([]); setBusy(false);
      listDataResources().then(setResources).catch(() => setResources([]));
      listServerResources().then((d) => setServers(d.resources || [])).catch(() => setServers([]));
      if (etlOn) etlApi.definitions().then(setEtlDefs).catch(() => setEtlDefs([]));
    }
  }, [open, etlOn, rbOn]);

  const submit = async () => {
    if (!u.trim() || !p) { toast("用户名与密码不能为空", { tone: "warn" }); return; }
    setBusy(true);
    try {
      const payload = {
        username: u.trim(), password: p, appIds,
        dataResourceGrants: drGrants.map((g) => ({ resourceId: g.resourceId, accessMode: g.accessMode })),
        serverResourceGrants: srvGrants.map((g) => ({ resourceId: g.resourceId })),
        etlGrants: etlGrants.map((g) => ({ definitionId: g.definitionId, accessMode: g.accessMode })),
      };
      if (rbOn && rbLoadState === "ok" && rbGrants.length > 0) {
        payload.remoteBrowserGrants = rbGrants.map((g) => ({ siteId: g.siteId, policyDigest: g.policyDigest }));
      }
      await createUser(payload);
      toast(`已创建用户 ${u.trim()}`);
      onCreated();
    } catch (e) {
      toast(e.message || "创建失败", { tone: "error" });
      setBusy(false);
    }
  };

  return (
    <Dialog open={open} onClose={onClose} width={520} title="新建用户" desc="普通用户仅能部署与查看授权的应用,并访问已授权数据资源与服务器"
      foot={<React.Fragment>
        <Btn variant="ghost" onClick={onClose}>取消</Btn>
        <Btn variant="primary" icon="check" disabled={busy} onClick={submit}>{busy ? <Spinner size={12} /> : "创建"}</Btn>
      </React.Fragment>}>
      <div style={{ display: "flex", flexDirection: "column", gap: 13 }}>
        <Field label="用户名"><input className="input" value={u} onChange={(e) => setU(e.target.value)} placeholder="如 ops-zhang" autoComplete="off" /></Field>
        <Field label="初始密码"><input className="input" type="password" value={p} onChange={(e) => setP(e.target.value)} placeholder="登录密码" autoComplete="new-password" /></Field>
        <Field label="授权访问的应用" hint="可多选;未选则登录后看不到任何应用">
          <AppPicker apps={apps} selected={appIds} onChange={setAppIds} />
        </Field>
        <Field label="数据资源授权" hint="只读需通过事务认证，并使用数据库侧仅授予所需读权限的账号。Mooncell 的授权范围仅限工作台，账号及函数权限由数据库控制。">
          <DataResourceGrantPicker resources={resources} grants={drGrants} onChange={setDrGrants} />
        </Field>
        {etlOn ? (
        <Field label="数据集成授权" hint="「使用」可查看定义并运行/查看运行记录；「编辑」另可修改、复制与维护调度">
          <EtlGrantPicker definitions={etlDefs} grants={etlGrants} onChange={setEtlGrants} />
        </Field>
        ) : null}
        <Field label="服务器运维授权" hint="可运维即能打开 Web SSH/SFTP；SSH 账号权限由远端决定，不提供假只读终端">
          <ServerResourceGrantPicker resources={servers} grants={srvGrants} onChange={setSrvGrants} />
        </Field>
        {rbOn ? (
        <Field label="远程浏览器站点授权" hint="按站点策略摘要授权；策略变更后需管理员重新审阅授权">
          <RemoteBrowserGrantPicker sites={rbSites} loadState={rbLoadState} grants={rbGrants} onChange={setRbGrants} />
        </Field>
        ) : null}
      </div>
    </Dialog>
  );
}

function EditUserDialog({ user, open, onClose, onSaved, apps, etlOn, rbOn }) {
  const [p, setP] = React.useState("");
  const [appIds, setAppIds] = React.useState([]);
  const [drGrants, setDrGrants] = React.useState([]);
  const [srvGrants, setSrvGrants] = React.useState([]);
  const [etlGrants, setEtlGrants] = React.useState([]);
  const [rbGrants, setRbGrants] = React.useState([]);
  const { rbSites, rbLoadState } = useRemoteGrantSites(open, rbOn, user);
  const [rbDirty, setRbDirty] = React.useState(false);
  const [etlDefs, setEtlDefs] = React.useState([]);
  const [resources, setResources] = React.useState([]);
  const [servers, setServers] = React.useState([]);
  const [busy, setBusy] = React.useState(false);
  React.useEffect(() => {
    if (open && user) {
      setP("");
      setAppIds([...(user.appIds || [])]);
      setDrGrants([...(user.dataResourceGrants || [])].map((g) => ({
        resourceId: g.resourceId, accessMode: g.accessMode,
      })));
      setSrvGrants([...(user.serverResourceGrants || [])].map((g) => ({
        resourceId: g.resourceId,
      })));
      setEtlGrants([...(user.etlGrants || [])].map((g) => ({
        definitionId: g.definitionId, accessMode: g.accessMode,
      })));
      setRbGrants([...(user.remoteBrowserGrants || [])].map((g) => ({
        siteId: g.siteId, policyDigest: g.policyDigest,
      })));
      setRbDirty(false);
      setBusy(false);
      listDataResources().then(setResources).catch(() => setResources([]));
      listServerResources().then((d) => setServers(d.resources || [])).catch(() => setServers([]));
      if (etlOn) etlApi.definitions().then(setEtlDefs).catch(() => setEtlDefs([]));
    }
  }, [open, user, etlOn, rbOn]);

  const submit = async () => {
    setBusy(true);
    try {
      const payload = {
        appIds,
        dataResourceGrants: drGrants.map((g) => ({ resourceId: g.resourceId, accessMode: g.accessMode })),
        serverResourceGrants: srvGrants.map((g) => ({ resourceId: g.resourceId })),
        etlGrants: etlGrants.map((g) => ({ definitionId: g.definitionId, accessMode: g.accessMode })),
      };
      // 仅当模块开启、站点列表加载成功且管理员显式改动远程浏览器授权时提交，避免误清空（§5.3 / A05）
      if (rbOn && rbLoadState === "ok" && rbDirty) {
        const validMap = {};
        rbSites.forEach((s) => { validMap[s.id] = s.policyDigest; });
        payload.remoteBrowserGrants = rbGrants
          .filter((g) => validMap[g.siteId] === g.policyDigest)
          .map((g) => ({ siteId: g.siteId, policyDigest: g.policyDigest }));
      }
      if (p.trim()) payload.password = p.trim();
      await updateUser(user.username, payload);
      toast(`已更新用户 ${user.username}`);
      onSaved();
    } catch (e) {
      toast(e.message || "更新失败", { tone: "error" });
      setBusy(false);
    }
  };

  if (!user) return null;
  return (
    <Dialog open={open} onClose={onClose} width={520} title={`编辑 · ${user.username}`} desc="可重置密码并调整应用、数据资源与服务器运维授权"
      foot={<React.Fragment>
        <Btn variant="ghost" onClick={onClose}>取消</Btn>
        <Btn variant="primary" icon="check" disabled={busy} onClick={submit}>{busy ? <Spinner size={12} /> : "保存"}</Btn>
      </React.Fragment>}>
      <div style={{ display: "flex", flexDirection: "column", gap: 13 }}>
        <Field label="新密码(留空不改)"><input className="input" type="password" value={p} onChange={(e) => setP(e.target.value)} placeholder="不修改请留空" autoComplete="new-password" /></Field>
        <Field label="授权访问的应用">
          <AppPicker apps={apps} selected={appIds} onChange={setAppIds} />
        </Field>
        <Field label="数据资源授权" hint="只读需通过事务认证，并使用数据库侧仅授予所需读权限的账号。Mooncell 的授权范围仅限工作台，账号及函数权限由数据库控制。">
          <DataResourceGrantPicker resources={resources} grants={drGrants} onChange={setDrGrants} />
        </Field>
        {etlOn ? (
        <Field label="数据集成授权" hint="「使用」可查看定义并运行/查看运行记录；「编辑」另可修改、复制与维护调度">
          <EtlGrantPicker definitions={etlDefs} grants={etlGrants} onChange={setEtlGrants} />
        </Field>
        ) : null}
        <Field label="服务器运维授权" hint="撤销后会立即终止该用户在对应服务器上的活动会话">
          <ServerResourceGrantPicker resources={servers} grants={srvGrants} onChange={setSrvGrants} />
        </Field>
        {rbOn ? (
        <Field label="远程浏览器站点授权" hint="撤销后会立即终止该用户在对应站点上的远程浏览器会话；未修改本区不会覆盖旧授权">
          <RemoteBrowserGrantPicker
            sites={rbSites}
            loadState={rbLoadState}
            grants={rbGrants}
            onChange={(next) => { setRbGrants(next); setRbDirty(true); }}
          />
        </Field>
        ) : null}
      </div>
    </Dialog>
  );
}

export { UsersPage };
