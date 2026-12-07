import React from 'react';
import { isProcessType, fmtTime } from '../lib/data.js';
import { readLogHistory } from '../lib/api.js';
import { Btn, Dialog, EmptyState, Select, Spinner } from './primitives.jsx';

function sourcesFor(app) {
  const options = [];
  if (isProcessType(app.type)) {
    if (app.runner === 'pm2') {
      options.push({ kind: 'pm2-out', label: 'PM2 stdout' }, { kind: 'pm2-err', label: 'PM2 stderr' });
    } else if (app.runner === 'nohup') {
      options.push({ kind: 'nohup', label: 'nohup 进程日志' });
    } else {
      options.push({ kind: 'journal', label: 'journald 进程日志' });
    }
  }
  for (const path of new Set(app.logPaths || [])) {
    if (typeof path === 'string' && path.startsWith('/') && !/[*?[]/.test(path)) options.push({ kind: 'file', path, label: path });
  }
  return options.map((option) => ({ ...option, value: option.path || option.kind }));
}

function highlight(text, keyword) {
  if (!keyword || !text.includes(keyword)) return text;
  const parts = [];
  let start = 0;
  for (let i = 0; i < 32; i++) {
    const match = text.indexOf(keyword, start);
    if (match < 0) break;
    parts.push(text.slice(start, match), <mark key={match}>{keyword}</mark>);
    start = match + keyword.length;
  }
  parts.push(text.slice(start));
  return parts;
}

function LogRows({ rows, keyword, context = false, onContext }) {
  return (
    <div className="history-log-rows" tabIndex={0} aria-label={context ? '日志上下文行' : '历史日志结果'}>
      {rows.map((row, index) => (
        <div className="history-log-row" data-target={row.target ? 'true' : undefined}
          key={row.anchor || index}>
          <span className="history-log-location" title={row.file}>
            {row.file ? <><span>{row.file}</span><strong>#{row.line}</strong></> : row.ts ? fmtTime(row.ts) : '—'}
          </span>
          <span className={`history-log-level lv-${row.level}`}>{row.level}</span>
          <span className="history-log-text">
            {highlight(row.text, keyword)}
            {row.truncated ? <span className="history-log-note"> · 内容过长，显示前段</span> : null}
          </span>
          {onContext && row.anchor ? <Btn className="history-context-btn" size="sm" variant="ghost"
            onClick={() => onContext(row)}>上下文</Btn> : null}
        </div>
      ))}
    </div>
  );
}

const ranges = [
  { value: '3600', label: '最近 1 小时' },
  { value: '86400', label: '最近 24 小时' },
  { value: '604800', label: '最近 7 天' },
  { value: 'all', label: '全部可用历史' },
  { value: 'custom', label: '指定时间范围' },
];

export function HistoryLogViewer({ app, modeSwitch }) {
  const options = sourcesFor(app);
  const [sourceValue, setSourceValue] = React.useState('');
  const source = options.find((s) => s.value === sourceValue) || options[0];
  const sourceKind = source?.kind;
  const sourcePath = source?.path;
  const journal = sourceKind === 'journal';
  const [catalog, setCatalog] = React.useState(null);
  const [catalogError, setCatalogError] = React.useState('');
  const [catalogWarnings, setCatalogWarnings] = React.useState([]);
  const [catalogRevision, refreshCatalog] = React.useReducer((n) => n + 1, 0);
  const [file, setFile] = React.useState('');
  const [keyword, setKeyword] = React.useState('');
  const [limit, setLimit] = React.useState('100');
  const [range, setRange] = React.useState('3600');
  const [since, setSince] = React.useState('');
  const [until, setUntil] = React.useState('');
  const [afterLine, setAfterLine] = React.useState('');
  const [result, setResult] = React.useState(null);
  const [loading, setLoading] = React.useState(false);
  const [error, setError] = React.useState('');
  const [context, setContext] = React.useState(null);
  const request = React.useRef(null);
  const contextRequest = React.useRef(null);
  const sinceID = React.useId();
  const untilID = React.useId();
  const afterID = React.useId();

  React.useEffect(() => {
    setCatalog(null);
    setCatalogError('');
    setCatalogWarnings([]);
    if (!sourceKind || sourceKind === 'journal') return;
    const controller = new AbortController();
    readLogHistory(app.id, { kind: sourceKind, path: sourcePath }, {}, { files: true, signal: controller.signal })
      .then((data) => {
        if (controller.signal.aborted) return;
        setCatalog(data.files);
        setCatalogWarnings(data.warnings || []);
        setFile((current) => data.files.some((f) => f.id === current) ? current : '');
      })
      .catch((err) => { if (!controller.signal.aborted) setCatalogError(err.message); });
    return () => controller.abort();
  }, [app.id, app.agentId, app.runner, app.pm2Name, app.path, catalogRevision, sourceKind, sourcePath]);

  React.useEffect(() => {
    setResult(null);
    setFile('');
    setAfterLine('');
    setError('');
    setContext(null);
    setLoading(false);
    return () => {
      request.current?.abort();
      contextRequest.current?.abort();
    };
  }, [app.id, app.agentId, app.runner, app.pm2Name, app.path, sourceKind, sourcePath]);

  function cancelSearch() {
    request.current?.abort();
    request.current = null;
    setLoading(false);
  }

  function closeContext() {
    contextRequest.current?.abort();
    contextRequest.current = null;
    setContext(null);
  }

  function switchSource(value) {
    cancelSearch();
    closeContext();
    setSourceValue(value);
    setFile('');
    setAfterLine('');
    setCatalog(null);
    setCatalogError('');
    setResult(null);
    setError('');
  }

  async function browse(query, source, snapshot, cursor, trail, scannedBefore) {
    cancelSearch();
    const controller = new AbortController();
    request.current = controller;
    setLoading(true);
    setError('');
    const position = { cursor, scannedBefore };
    let scanned = scannedBefore;
    try {
      for (;;) {
        const params = snapshot ? { snapshot, ...(cursor ? { cursor } : {}) } : query;
        const page = await readLogHistory(app.id, source, params, { signal: controller.signal });
        if (controller.signal.aborted) return;
        scanned += page.scanned || 0;
        setResult({ page, source, query, trail, position, scanned });
        if (page.items.length || !page.next) return;
        snapshot = page.snapshot;
        cursor = page.next;
      }
    } catch (err) {
      if (!controller.signal.aborted) setError(err.message);
    } finally {
      if (request.current === controller) {
        request.current = null;
        setLoading(false);
      }
    }
  }

  function search(event) {
    event.preventDefault();
    if (!source || (!journal && !catalog?.length)) return;
    const query = { q: keyword.trim(), limit };
    if (journal && range !== 'all') {
      if (range === 'custom') {
        const from = since ? new Date(since).getTime() : 0;
        const to = until ? new Date(until).getTime() : 0;
        if ((since && !(from > 0)) || (until && !(to > 0)) || (from && to && from > to)) {
          setError('请输入有效的开始和结束时间');
          return;
        }
        if (since) query.since = Math.floor(from / 1000);
        if (until) query.until = Math.floor(to / 1000);
      } else {
        query.since = Math.floor(Date.now() / 1000) - Number(range);
      }
    }
    if (!journal && file) {
      query.file = file;
      if (afterLine !== '') query.afterLine = String(Number(afterLine));
    }
    setResult(null);
    browse(query, source, '', '', [], 0);
  }

  async function openContext(row) {
    closeContext();
    const controller = new AbortController();
    contextRequest.current = controller;
    setContext({ row, loading: true });
    try {
      const data = await readLogHistory(app.id, result.source, {
        snapshot: result.page.snapshot, anchor: row.anchor,
      }, { signal: controller.signal });
      if (!controller.signal.aborted) setContext({ row, rows: data.items });
    } catch (err) {
      if (!controller.signal.aborted) setContext({ row, error: err.message });
    }
  }

  if (!source) {
    return <>{modeSwitch}<EmptyState icon="terminal" title="无历史日志源" desc="可在应用配置中声明具体日志文件。" /></>;
  }
  const files = [{ value: '', label: '当前文件及可用归档' },
    ...(catalog || []).map((item) => ({ value: item.id, label: item.name + (item.current ? ' · 当前文件' : '') }))];
  const page = result?.page;
  const scope = page?.fileCount ? `${page.fileCount} 个文件`
    : page?.until ? (page.since > page.until ? '开始时间晚于 Agent 当前时间'
      : `${page.since ? fmtTime(page.since) : '可用历史起点'} 至 ${fmtTime(page.until)}`) : '';
  const ready = journal || Boolean(catalog?.length);
  const warnings = [...new Set([...(page?.warnings || []), ...catalogWarnings])];
  return (
    <div className="history-log-view">
      <form className="history-log-controls" onSubmit={search}>
        {modeSwitch}
        <label>日志源
          <Select aria-label="历史日志源" value={source.value} options={options} onChange={switchSource} />
        </label>
        {journal ? (
          <label>时间范围
            <Select aria-label="历史日志时间范围" value={range} options={ranges} onChange={setRange} />
          </label>
        ) : (
          <label>文件范围
            <Select aria-label="历史日志文件" value={file} options={files} disabled={!catalog?.length}
              onChange={(next) => { setFile(next); setAfterLine(''); }} />
          </label>
        )}
        {journal && range === 'custom' ? <>
          <label htmlFor={sinceID}>开始时间
            <input id={sinceID} className="input" type="datetime-local" step="1" value={since} onChange={(e) => setSince(e.target.value)} />
          </label>
          <label htmlFor={untilID}>结束时间
            <input id={untilID} className="input" type="datetime-local" step="1" value={until} onChange={(e) => setUntil(e.target.value)} />
          </label>
        </> : null}
        {!journal && file ? (
          <label htmlFor={afterID}>从第 N 行之后
            <input id={afterID} className="input mono" type="number" min="0" max={Number.MAX_SAFE_INTEGER} step="1"
              placeholder="0 表示从首行" value={afterLine} onChange={(e) => setAfterLine(e.target.value)} />
          </label>
        ) : null}
        <label className="history-log-keyword">关键词
          <input className="input mono" placeholder="留空浏览全部" maxLength={512} value={keyword}
            onChange={(e) => setKeyword(e.target.value)} />
        </label>
        <label>每页
          <Select aria-label="历史日志每页行数" value={limit} options={['50', '100', '200'].map((value) => ({ value, label: `${value} 行` }))}
            onChange={setLimit} />
        </label>
        {loading ? <Btn type="button" icon="stop" onClick={cancelSearch}>停止搜索</Btn>
          : <Btn type="submit" variant="primary" icon="search" disabled={!ready}>查询</Btn>}
        {!journal ? <Btn type="button" variant="ghost" icon="rotate" title="刷新日志文件"
          onClick={refreshCatalog} aria-label="刷新日志文件" /> : null}
      </form>

      {catalogError ? <div className="history-log-feedback" role="alert">{catalogError}</div> : null}
      {!journal && !catalogError && catalog?.length === 0 ? <div className="history-log-feedback">该日志源暂无可读文件。</div> : null}
      {error ? <div className="history-log-feedback" role="alert">{error}</div> : null}
      {warnings.length ? <div className="history-log-feedback" role="status">
        {warnings.slice(0, 4).join('。')}{warnings.length > 4 ? `。另有 ${warnings.length - 4} 个归档已跳过。` : ''}
      </div> : null}

      <div className="history-log-meta" aria-live="polite">
        {loading ? <><Spinner size={13} />正在扫描</> : null}
        {page ? <span>本页 {page.items.length} 条 · 已扫描 {result.scanned.toLocaleString()} 行{scope ? ` · ${scope}` : ''}</span> : null}
        {!journal && catalog ? <span className="history-log-note">按行定位时选择单个文件。</span> : null}
      </div>

      {page?.items.length > 0 ? <LogRows rows={page.items} keyword={result.query.q} onContext={openContext} /> : null}
      {page && !page.items.length && !loading ? <EmptyState icon="search" title={page.next ? '本段暂无匹配' : '未找到日志'} /> : null}
      {page && (result.trail.length > 0 || page.next) ? (
        <div className="history-log-pages">
          <Btn size="sm" icon="chevronL" disabled={loading || !result.trail.length} onClick={() => {
            const previous = result.trail[result.trail.length - 1];
            browse(result.query, result.source, page.snapshot, previous.cursor, result.trail.slice(0, -1), previous.scannedBefore);
          }}>上一页</Btn>
          <Btn size="sm" icon="chevronR" disabled={loading || !page.next} onClick={() =>
            browse(result.query, result.source, page.snapshot, page.next,
              page.items.length ? [...result.trail, result.position] : result.trail, result.scanned)
          }>{page.items.length ? '下一页' : '继续扫描'}</Btn>
        </div>
      ) : null}

      {context ? <Dialog open onClose={closeContext} width={900} title="日志上下文"
        desc={context.row.file ? `${context.row.file} · 第 ${context.row.line} 行` : fmtTime(context.row.ts)}>
        {context.loading ? <Spinner /> : context.error ? <div role="alert">{context.error}</div>
          : <LogRows rows={context.rows} keyword={result.query.q} context />}
      </Dialog> : null}
    </div>
  );
}
