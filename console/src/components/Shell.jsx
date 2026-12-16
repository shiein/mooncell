// Mooncell — 布局 Shell:侧边栏 + 顶栏
import React from 'react';
import { Icon, Btn, Badge, Progress } from './primitives.jsx';
import { AGENT } from '../lib/data.js';
import { useAgent } from '../lib/agent.js';

const NAV_ITEMS = [
  { id: "overview", label: "总览", en: "Overview", icon: "gauge", adminOnly: true },
  { id: "apps", label: "应用", en: "Applications", icon: "box" },
  { id: "data-resources", label: "数据资源", en: "Data Resources", icon: "server" },
  // featureFlag: 由 App 根据 session.features.serverOperations 过滤；默认 fail-closed 隐藏
  { id: "server-operations", label: "服务器运维", en: "Server Operations", icon: "terminal", feature: "serverOperations" },
  { id: "etl", label: "数据集成", en: "Data Integration", icon: "flow", feature: "etl" },
  { id: "remote-browser", label: "远程浏览器", en: "Remote Browser", icon: "globe", feature: "remoteBrowser" },
  { id: "cabinet", label: "文件柜", en: "Cabinet", icon: "folder", adminOnly: true },
  { id: "audit", label: "审计日志", en: "Audit", icon: "shield", adminOnly: true },
  { id: "agents", label: "Agent 管理", en: "Agents", icon: "server", adminOnly: true },
  { id: "users", label: "用户管理", en: "Users", icon: "user", adminOnly: true },
  { id: "system", label: "系统", en: "System", icon: "settings", adminOnly: true },
];

const ROLE_LABEL = { admin: "管理员", user: "用户", operator: "用户", viewer: "用户" };

function MoonLogo({ size = 26 }) {
  return (
    <div style={{
      width: size, height: size, borderRadius: 8, background: "var(--primary)", position: "relative",
      overflow: "hidden", flex: "none", boxShadow: "var(--shadow-sm)",
    }}>
      <div style={{
        position: "absolute", width: size * 0.62, height: size * 0.62, borderRadius: "50%",
        background: "#FFF", top: "19%", left: "19%",
      }}></div>
      <div style={{
        position: "absolute", width: size * 0.52, height: size * 0.52, borderRadius: "50%",
        background: "var(--primary)", top: "12%", left: "34%",
      }}></div>
    </div>
  );
}

function Sidebar({ page, onNav, user, role, onLogout, agent, features }) {
  const navItems = NAV_ITEMS.filter((n) => {
    if (n.adminOnly && role !== "admin") return false;
    // 功能开关未加载或关闭时 fail-closed 隐藏
    if (n.feature && !(features && features[n.feature])) return false;
    return true;
  });
  // 真实 Agent 状态(与顶栏同源):此前左卡硬编码绿点 + 模拟磁盘,Agent 离线时仍显示"绿+磁盘",
  // 与顶栏"Agent 不可达"自相矛盾。null=探测中(灰,不脉冲) / true=在线(绿,脉冲) / false=不可达(红)。
  const online = agent ? agent.online : null;
  const dotColor = online === false ? "var(--error)" : online === null ? "var(--muted-fg)" : "var(--success)";
  const disk = agent && agent.system ? Math.round(agent.system.diskPercent) : null;
  return (
    <aside className="sidebar">
      <div style={{ display: "flex", alignItems: "center", gap: 10, padding: "4px 8px 14px" }}>
        <MoonLogo />
        <div className="sidebar-brand-label">
          <div style={{ fontWeight: 650, fontSize: 15, letterSpacing: "-0.01em" }}>Mooncell</div>
          <div style={{ fontSize: 10.5, color: "var(--muted-fg)", letterSpacing: ".04em" }}>内网部署平台</div>
        </div>
      </div>

      <nav style={{ display: "flex", flexDirection: "column", gap: 2 }}>
        {navItems.map((n) => (
          <button key={n.id} className="nav-item" title={page === "remote-browser" ? n.label : undefined} data-active={String(
            page === n.id
            || (n.id === "apps" && page === "app-detail")
            || (n.id === "data-resources" && page === "data-workspace")
            || (n.id === "etl" && (page === "etl-designer" || page === "etl-run"))
          )}
            onClick={() => onNav(n.id)}>
            <Icon name={n.icon} size={16} />
            <span style={{ flex: 1 }}>{n.label}</span>
          </button>
        ))}
      </nav>

      <div style={{ flex: 1 }}></div>

      {/* Agent 状态仅管理员可见；普通用户的产品边界只有授权应用。 */}
      {role === "admin" ? <div className="card" style={{ padding: "10px 12px", marginBottom: 10 }}>
        <div style={{ display: "flex", alignItems: "center", gap: 8, marginBottom: 7, whiteSpace: "nowrap" }}>
          <span style={{ width: 7, height: 7, borderRadius: "50%", background: dotColor, flex: "none" }} className={online ? "pulse-dot" : ""}></span>
          <span style={{ fontSize: 12.5, fontWeight: 600, overflow: "hidden", textOverflow: "ellipsis" }}>{AGENT.name}</span>
          <span style={{ fontSize: 10.5, color: "var(--muted-fg)", marginLeft: "auto" }} className="mono">{AGENT.version}</span>
        </div>
        <div className="mono" style={{ fontSize: 10.5, color: "var(--muted-fg)", marginBottom: 8 }}>{AGENT.host}</div>
        <div style={{ display: "flex", alignItems: "center", gap: 7 }}>
          <span style={{ fontSize: 10.5, color: "var(--muted-fg)", flex: "none" }}>磁盘</span>
          {disk === null ? (
            <span className="mono" style={{ fontSize: 10.5, color: "var(--muted-fg)", flex: 1 }}>{online === false ? "不可达" : "探测中"}</span>
          ) : (
            <React.Fragment>
              <div style={{ flex: 1 }}><Progress value={disk} height={5} color={disk > 85 ? "var(--error)" : disk > 70 ? "var(--warn)" : "var(--success)"} /></div>
              <span className="mono" style={{ fontSize: 10.5, color: "var(--fg-secondary)" }}>{disk}%</span>
            </React.Fragment>
          )}
        </div>
      </div> : null}

      <div className="sidebar-account" style={{ display: "flex", alignItems: "center", gap: 9, padding: "6px 8px" }}>
        <div style={{
          width: 28, height: 28, borderRadius: "50%", background: "var(--primary-soft)", color: "var(--primary)",
          display: "flex", alignItems: "center", justifyContent: "center", fontSize: 12, fontWeight: 650, flex: "none",
        }} title={user}>{(user || "A")[0].toUpperCase()}</div>
        <div className="sidebar-account-label" style={{ flex: 1, minWidth: 0 }}>
          <div style={{ fontSize: 12.5, fontWeight: 600 }}>{user}</div>
          <div style={{ fontSize: 10.5, color: "var(--muted-fg)" }}>{role || "viewer"} · {ROLE_LABEL[role] || "只读"}</div>
        </div>
        <Btn variant="ghost" size="sm" icon="logout" onClick={onLogout} title="退出登录"></Btn>
      </div>
    </aside>
  );
}

function Topbar({ crumbs, theme, onTheme, right, agent, role }) {
  // Agent 在线状态三态:null=探测中(灰) / true=在线(绿) / false=不可达(红)。
  // 旧实现硬编码绿色"Agent 在线",Agent 实际离线时仍显示在线,误导运维判断。
  const online = agent ? agent.online : null;
  const agentBadge = online === null
    ? { tone: "warn", label: "Agent 探测中" }
    : online
      ? { tone: "success", label: "Agent 在线" }
      : { tone: "error", label: "Agent 不可达" };
  return (
    <header className="topbar">
      <div style={{ display: "flex", alignItems: "center", gap: 7, fontSize: 13.5, minWidth: 0 }}>
        {crumbs.map((c, i) => (
          <React.Fragment key={i}>
            {i > 0 ? <Icon name="chevronR" size={12} style={{ color: "var(--muted-fg)" }} /> : null}
            {c.onClick
              ? <button className="link-btn" style={{ color: "var(--muted-fg)", fontWeight: 500 }} onClick={c.onClick}>{c.label}</button>
              : <span style={{ fontWeight: 600 }}>{c.label}</span>}
          </React.Fragment>
        ))}
      </div>
      <div style={{ flex: 1 }}></div>
      {right}
      {role === "admin" ? <Badge tone={agentBadge.tone} dot><span className="mono" style={{ fontSize: 11 }}>{agentBadge.label}</span></Badge> : null}
      <Btn variant="ghost" icon={theme === "dark" ? "sun" : "moon"} onClick={onTheme} title="切换亮/暗主题"></Btn>
    </header>
  );
}

function Shell({ page, onNav, crumbs, theme, onTheme, user, role, onLogout, children, topRight, features }) {
  // 单一 Agent 状态源,顶栏与左卡共用一份轮询(避免双份 poller),二者显示天然一致。
  // enabled=false 时 hook 不发任何 admin-only Agent 请求,普通用户不会产生无意义的 403 轮询。
  const agent = useAgent(role === "admin");
  const tablePage = page === "apps" || page === "audit";
  return (
    <div className="shell" data-page={page}>
      <Sidebar page={page} onNav={onNav} user={user} role={role} onLogout={onLogout} agent={agent} features={features} />
      <div className="main">
        <Topbar crumbs={crumbs} theme={theme} onTheme={onTheme} right={topRight} agent={agent} role={role} />
        <div className={tablePage ? "content content-table-page" : "content"}>
          <div className="content-inner" key={page}>{children}</div>
        </div>
      </div>
    </div>
  );
}

function PageHead({ title, desc, actions }) {
  return (
    <div className="page-head" style={{ display: "flex", alignItems: "flex-end", gap: 16, marginBottom: 20 }}>
      <div style={{ flex: 1 }}>
        <h2 style={{ fontSize: 20, letterSpacing: "-0.015em" }}>{title}</h2>
        {desc ? <p style={{ fontSize: 13, color: "var(--muted-fg)", marginTop: 3 }}>{desc}</p> : null}
      </div>
      {actions}
    </div>
  );
}

export { Shell, Sidebar, Topbar, MoonLogo, PageHead, NAV_ITEMS };
