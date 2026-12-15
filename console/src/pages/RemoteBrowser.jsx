// Mooncell — 远程浏览器站点列表与管理员运行时诊断页（§6 / §7.1）
import React from 'react';
import { useMC, fmtTime } from '../lib/data.js';
import { Btn, Badge, Spinner, EmptyState, toast } from '../components/primitives.jsx';
import { PageHead } from '../components/Shell.jsx';
import {
  listRemoteBrowserSites,
  getRemoteBrowserStatus,
  friendlyRemoteBrowserError,
} from '../lib/remotebrowser-api.js';
import '../styles/remote-browser.css';

function capabilityBadges(caps) {
  if (!caps) return null;
  const items = [];
  if (caps.allowClipboard) items.push({ label: '纯文本剪贴板', tone: 'info' });
  if (caps.allowUpload) items.push({ label: `上传 ≤${caps.maxFileMiB || 20}MiB`, tone: 'info' });
  if (caps.allowDownload) items.push({ label: `下载 ≤${caps.maxFileMiB || 20}MiB`, tone: 'info' });
  if (items.length === 0) {
    return <Badge tone="outline">仅浏览</Badge>;
  }
  return (
    <div className="rb-cap-list">
      {items.map((it) => (
        <Badge key={it.label} tone={it.tone}>{it.label}</Badge>
      ))}
    </div>
  );
}

export function RemoteBrowserPage() {
  const store = useMC();
  const isAdmin = store.can('admin');
  const [loading, setLoading] = React.useState(true);
  const [sites, setSites] = React.useState([]);
  const [configError, setConfigError] = React.useState('');
  const [loadError, setLoadError] = React.useState('');
  const [statuses, setStatuses] = React.useState([]);
  const [statusLoading, setStatusLoading] = React.useState(false);

  const load = React.useCallback(async () => {
    setLoading(true);
    setLoadError('');
    try {
      const res = await listRemoteBrowserSites();
      setSites(res.sites || []);
      setConfigError(res.error || '');
    } catch (e) {
      setLoadError(friendlyRemoteBrowserError(e));
      setSites([]);
    } finally {
      setLoading(false);
    }

    if (isAdmin) {
      setStatusLoading(true);
      try {
        const list = await getRemoteBrowserStatus();
        setStatuses(list);
      } catch (_) {
        setStatuses([]);
      } finally {
        setStatusLoading(false);
      }
    }
  }, [isAdmin]);

  React.useEffect(() => {
    load();
  }, [load]);

  const openWorkspace = (site) => {
    // 路由仅包含 siteId，不含启动指令、凭据或目标 URL（§7.1）
    window.open(
      `/#/remote-browser/${encodeURIComponent(site.id)}`,
      '_blank',
      'noopener',
    );
  };

  return (
    <div>
      <PageHead
        title="远程浏览器"
        desc="经服务器侧隔离 Chromium 访问获授权内网业务站点 · 站点清单由运维只读配置"
        actions={(
          <Btn variant="outline" icon="refresh" disabled={loading} onClick={() => {
            load();
            toast('已刷新站点状态');
          }}>刷新状态</Btn>
        )}
      />

      {configError ? (
        <div className="card" style={{ padding: '12px 16px', marginBottom: 14, borderColor: 'var(--warn)', color: 'var(--warn)', fontSize: 13 }}>
          <strong>模块配置未就绪：</strong>{configError}
        </div>
      ) : null}

      {isAdmin && statuses.length > 0 ? (
        <div className="rb-status-grid">
          {statuses.map((st) => (
            <div className="rb-status-card" key={st.siteId}>
              <div className="rb-status-card-head">
                <span style={{ fontWeight: 600 }} className="mono">{st.siteId}</span>
                <Badge tone={st.connected ? 'success' : 'error'}>
                  <span className="dot" />
                  {st.connected ? 'Worker 在线' : (st.errorCode || '未连接')}
                </Badge>
              </div>
              <div className="rb-status-meta">
                <span>活动会话：{st.sessions || 0}</span>
                <span>内核：{st.browserVersion || '—'}</span>
                <span>自检：{st.checkedAt ? fmtTime(st.checkedAt) : '未上报'}</span>
              </div>
            </div>
          ))}
        </div>
      ) : null}

      <div className="card" style={{ overflow: 'hidden' }}>
        <table className="table">
          <thead>
            <tr>
              <th>站点名称</th>
              <th>标识</th>
              <th>入口地址</th>
              <th>运行状态</th>
              <th>受控能力</th>
              <th style={{ width: 120 }}></th>
            </tr>
          </thead>
          <tbody>
            {sites.map((site) => (
              <tr key={site.id}>
                <td style={{ fontWeight: 600 }}>{site.name}</td>
                <td className="mono" style={{ fontSize: 12.5, color: 'var(--muted-fg)' }}>{site.id}</td>
                <td className="mono" style={{ fontSize: 12.5 }}>{site.homeUrl}</td>
                <td>
                  <Badge tone={site.available ? 'success' : 'warn'}>
                    <span className="dot" />
                    {site.available ? '可用' : '离线'}
                  </Badge>
                </td>
                <td>{capabilityBadges(site.capabilities)}</td>
                <td>
                  <div style={{ display: 'flex', justifyContent: 'flex-end' }}>
                    <Btn
                      size="sm"
                      variant="primary"
                      icon="globe"
                      onClick={() => openWorkspace(site)}
                    >打开</Btn>
                  </div>
                </td>
              </tr>
            ))}
          </tbody>
        </table>

        {loading || statusLoading ? (
          <div style={{ padding: 24, textAlign: 'center' }}><Spinner size={16} /></div>
        ) : null}
        {!loading && loadError ? (
          <EmptyState
            icon="alert"
            title="加载远程浏览器站点失败"
            desc={loadError}
            action={<Btn variant="primary" icon="rotate" onClick={load}>重试</Btn>}
          />
        ) : null}
        {!loading && !loadError && sites.length === 0 ? (
          <EmptyState
            icon="globe"
            title="暂无可访问的远程浏览器站点"
            desc={isAdmin ? '请先在 sites.toml 登记站点并确认 Worker 运行正常' : '请联系管理员在「用户管理」授予站点访问权限'}
          />
        ) : null}
      </div>
    </div>
  );
}
