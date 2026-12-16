// Mooncell — 远程浏览器站点列表与管理员运行时诊断页（§6 / §7.1）
import React from 'react';
import { useMC, fmtTime } from '../lib/data.js';
import { Btn, Badge, Spinner, EmptyState, Icon } from '../components/primitives.jsx';
import { PageHead } from '../components/Shell.jsx';
import {
  listRemoteBrowserSites,
  friendlyRemoteBrowserError,
} from '../lib/remotebrowser-api.js';
import '../styles/remote-browser.css';

function SiteAccess({ caps }) {
  const permissions = [
    [caps?.allowClipboard, 'copy', '纯文本剪贴板'],
    [caps?.allowUpload, 'upload', '上传'],
    [caps?.allowDownload, 'download', '下载'],
  ].filter(([allowed]) => allowed);
  if (!permissions.length) return <span className="rb-read-only">仅浏览</span>;
  return (
    <div className="rb-cap-list">
      {permissions.map(([, icon, label]) => (
        <span key={icon}><Icon name={icon} size={14} />{label}</span>
      ))}
    </div>
  );
}

function SiteRow({ site, status, retry, loading, admin }) {
  const [expanded, setExpanded] = React.useState(false);
  const available = status?.connected ?? site.available;
  return (
    <React.Fragment>
      <tr className="rb-site-row">
        <td aria-label={site.name} className="rb-site-info">
          <div className="rb-site-title">
            <span className="rb-site-icon"><Icon name="globe" size={18} /></span>
            <div>
              <strong>{site.name}</strong>
              <div className="mono" title={site.homeUrl}>{site.homeUrl}</div>
            </div>
          </div>
        </td>
        <td className="rb-site-state">
          <Badge tone={available ? 'success' : 'warn'} dot>{available ? '可用' : '离线'}</Badge>
        </td>
        <td className="rb-site-access"><SiteAccess caps={site.capabilities} /></td>
        <td className="rb-site-details">
          <Btn size="sm" variant="ghost" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>
            {admin ? '诊断' : '详情'}<Icon name={expanded ? 'minus' : 'chevronD'} size={13} />
          </Btn>
        </td>
        <td className="rb-site-open">
          {available ? (
            <a className="btn btn-primary btn-sm" href={`/#/remote-browser/${encodeURIComponent(site.id)}`}
              target="_blank" rel="noopener" title="在新窗口打开工作台">
              打开<Icon name="arrowR" size={14} />
            </a>
          ) : (
            <Btn size="sm" icon="refresh" disabled={loading} onClick={retry}>重试</Btn>
          )}
        </td>
      </tr>
      {expanded ? (
        <tr className="rb-diagnostics">
          <td colSpan={5}>
            <div className="rb-site-meta">
              <span>站点标识 <b className="mono">{site.id}</b></span>
              {status ? (
                <React.Fragment>
                  <span>占用会话 <b>{status.sessions}</b></span>
                  <span>浏览器 <b>{status.browserVersion || '未上报'}</b></span>
                  <span>上次自检 <b>{status.checkedAt ? fmtTime(status.checkedAt) : '未上报'}</b></span>
                  {status.errorCode ? <span className="rb-inline-error">{friendlyRemoteBrowserError({ code: status.errorCode })} ({status.errorCode})</span> : null}
                </React.Fragment>
              ) : null}
              <span className="mono">{site.homeUrl}</span>
            </div>
          </td>
        </tr>
      ) : null}
    </React.Fragment>
  );
}

export function RemoteBrowserPage() {
  const isAdmin = useMC().can('admin');
  const [loading, setLoading] = React.useState(true);
  const [sites, setSites] = React.useState([]);
  const [loadError, setLoadError] = React.useState('');
  const [query, setQuery] = React.useState('');
  const [filter, setFilter] = React.useState('all');
  const loadId = React.useRef(0);

  const load = React.useCallback(async () => {
    const id = ++loadId.current;
    setLoading(true);
    setLoadError('');
    try {
      const res = await listRemoteBrowserSites();
      if (id !== loadId.current) return;
      setSites(res.sites);
      if (res.error) setLoadError(res.error);
    } catch (e) {
      if (id === loadId.current) {
        setLoadError(friendlyRemoteBrowserError(e));
        setSites([]);
      }
    } finally {
      if (id === loadId.current) setLoading(false);
    }
  }, [isAdmin]);

  React.useEffect(() => {
    load();
    return () => { loadId.current++; };
  }, [load]);

  const available = (site) => site.available;
  const online = sites.filter(available).length;
  const term = query.trim().toLowerCase();
  const visible = sites.filter((site) =>
    (filter === 'all' || available(site) === (filter === 'online')) &&
    [site.name, site.id, site.homeUrl].some((value) => value.toLowerCase().includes(term))
  );

  return (
    <div className="rb-sites">
      <PageHead title="远程浏览器" desc="在独立窗口打开已授权站点。启动会话后，网页将在服务器上运行。"
        actions={<Btn disabled={loading} onClick={load}>
          {loading ? <Spinner /> : <Icon name="refresh" size={15} />}{loading ? '刷新中…' : '刷新状态'}
        </Btn>}
      />
      <div className="card rb-directory" aria-busy={loading}>
        {sites.length > 0 && (
          <div className="rb-site-filters">
            <div className="rb-filter-options" role="group" aria-label="站点状态">
              {[['all', '全部', sites.length], ['online', '可用', online], ['offline', '离线', sites.length - online]].map(([key, label, count]) => (
                <button key={key} aria-pressed={filter === key} onClick={() => setFilter(key)}>
                  {label}<span>{count}</span>
                </button>
              ))}
            </div>
            <label className="rb-search">
              <Icon name="search" size={16} />
              <input type="search" aria-label="搜索站点" placeholder="搜索站点、标识或地址" value={query} onChange={(e) => setQuery(e.target.value)} />
            </label>
          </div>
        )}
        {visible.length > 0 ? (
          <table className="table rb-site-table" aria-label="已授权站点">
            <thead><tr>
              <th>站点 / 入口地址</th><th>状态</th><th>可用功能</th><th aria-label="站点详情" /><th>操作</th>
            </tr></thead>
            <tbody>
              {visible.map((site) => (
                <SiteRow key={site.id} site={site} status={site.status} retry={load} loading={loading} admin={isAdmin} />
              ))}
            </tbody>
          </table>
        ) : loading ? <div className="rb-list-loading" role="status"><Spinner />正在检查站点…</div>
          : loadError ? <EmptyState icon="alert" title="加载远程浏览器站点失败" desc={loadError}
              action={<Btn icon="refresh" onClick={load}>重试</Btn>} />
          : sites.length ? <EmptyState icon="search" title="没有匹配的站点"
              action={<Btn onClick={() => { setFilter('all'); setQuery(''); }}>清除筛选</Btn>} />
          : <EmptyState icon="globe" title="暂无可访问的远程浏览器站点"
              desc={isAdmin ? '请在 sites.toml 登记站点并确认 Worker 运行正常' : '请联系管理员授予站点访问权限'} />}
      </div>
    </div>
  );
}
