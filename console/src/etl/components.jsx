// 数据集成模块共享组件：菜单、连接/表/字段选择器、列表编辑器。
import React from 'react';
import { createPortal } from 'react-dom';
import { Icon, Btn, Badge, Select, Spinner } from '../components/primitives.jsx';
import { etlApi } from './api.js';
import { KIND_LABEL, KIND_OPTIONS, KIND_SHORT, RUN_STATUS } from './util.js';

// ---------------------------------------------------------------- 菜单 / 浮层

// usePopover：锚定按钮的浮层，自动避让视口边缘，点击外部或 Esc 关闭。
export function usePopover() {
  const [anchor, setAnchor] = React.useState(null);
  const open = (e) => setAnchor(e.currentTarget.getBoundingClientRect());
  const close = () => setAnchor(null);
  React.useEffect(() => {
    if (!anchor) return;
    const onKey = (e) => { if (e.key === 'Escape') close(); };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [anchor]);
  return { anchor, open, close, isOpen: !!anchor };
}

export function Popover({ anchor, onClose, width = 220, height, align = 'left', children, className = 'etl-menu' }) {
  const ref = React.useRef(null);
  React.useEffect(() => {
    if (!anchor) return;
    const onDown = (e) => { if (ref.current && !ref.current.contains(e.target)) onClose(); };
    const t = setTimeout(() => window.addEventListener('mousedown', onDown), 0);
    return () => { clearTimeout(t); window.removeEventListener('mousedown', onDown); };
  }, [anchor, onClose]);
  if (!anchor) return null;
  const vw = window.innerWidth, vh = window.innerHeight;
  let left = align === 'right' ? anchor.right - width : anchor.left;
  left = Math.max(8, Math.min(left, vw - width - 8));
  let top = anchor.bottom + 6;
  const h = height || 260;
  if (top + h > vh - 8) top = Math.max(8, anchor.top - h - 6);
  return createPortal(
    <div ref={ref} className={className} style={{ left, top, width }} role="menu">{children}</div>,
    document.body,
  );
}

export function MenuItem({ icon, label, sub, danger, onClick, disabled }) {
  return (
    <button type="button" role="menuitem" data-danger={danger ? 'true' : undefined} disabled={disabled} onClick={onClick}
      style={disabled ? { opacity: .5, cursor: 'not-allowed' } : undefined}>
      {icon ? <Icon name={icon} size={15} style={{ color: danger ? 'var(--error)' : 'var(--muted-fg)', flex: 'none' }} /> : null}
      <span style={{ minWidth: 0 }}>
        <div>{label}</div>
        {sub ? <div className="etl-menu-sub">{sub}</div> : null}
      </span>
    </button>
  );
}

// ---------------------------------------------------------------- 状态

export function RunStatus({ status, size }) {
  const m = RUN_STATUS[status] || { label: status, tone: 'default' };
  const live = status === 'running' || status === 'queued';
  return (
    <Badge tone={m.tone} style={size === 'lg' ? { height: 26, fontSize: 13, padding: '0 10px' } : undefined}>
      <span className={'dot' + (live ? ' pulse-dot' : '')}></span>{m.label}
    </Badge>
  );
}

export function KindTag({ kind }) {
  return <span className="etl-kind-tag" title={KIND_LABEL[kind] || kind}>{KIND_SHORT[kind] || '?'}</span>;
}

export function FieldChip({ field }) {
  return (
    <span className="etl-field-chip" title={`${field.name}：${KIND_LABEL[field.kind] || field.kind}${field.nativeType ? `（${field.nativeType}）` : ''}`}>
      <KindTag kind={field.kind} />
      <span style={{ overflow: 'hidden', textOverflow: 'ellipsis' }}>{field.name}</span>
    </span>
  );
}

// ---------------------------------------------------------------- 选择器

let connCache = null;
export const ReadOnlyContext = React.createContext(false);

export function useConnections() {
  const readOnly = React.useContext(ReadOnlyContext);
  const [list, setList] = React.useState(connCache);
  React.useEffect(() => {
    if (readOnly) { setList((cur) => cur || []); return undefined; }
    let alive = true;
    etlApi.connections().then((l) => { connCache = l; if (alive) setList(l); }).catch(() => { if (alive) setList([]); });
    return () => { alive = false; };
  }, [readOnly]);
  return list;
}
export function forgetConnections() { connCache = null; }

export function ConnectionSelect({ value, onChange }) {
  const list = useConnections();
  if (!list) return <div className="input" style={{ display: 'flex', alignItems: 'center' }}><Spinner size={12} /></div>;
  const missing = value && !list.find((c) => c.id === value);
  const opts = [{ value: '', label: list.length ? '选择连接…' : '尚无连接，请先在「连接」中新建' },
    ...list.map((c) => ({ value: c.id, label: `${c.name} · ${dialectShort(c.dbType)}` })),
    ...(missing ? [{ value, label: '（连接已删除）' }] : [])];
  return <Select options={opts} value={value || ''} onChange={onChange} />;
}

export function dialectShort(t) {
  return { postgres: 'PostgreSQL', mysql: 'MySQL', dm: '达梦', kingbase: 'Kingbase', sqlite: 'SQLite' }[t] || t;
}

// TablePicker：schema + 表（来自连接元数据）；可手输。
export function TablePicker({ connection, schema, table, onChange }) {
  const readOnly = React.useContext(ReadOnlyContext);
  const [schemas, setSchemas] = React.useState(null);
  const [tables, setTables] = React.useState(null);
  const [err, setErr] = React.useState('');
  React.useEffect(() => {
    setSchemas(null); setErr('');
    if (!connection || readOnly) return;
    etlApi.schemas(connection).then((d) => setSchemas(d)).catch((e) => setErr(e.message));
  }, [connection, readOnly]);
  React.useEffect(() => {
    setTables(null);
    if (!connection || readOnly) return;
    etlApi.tables(connection, schema).then((d) => setTables(d.tables || [])).catch((e) => setErr(e.message));
  }, [connection, schema, readOnly]);
  if (!connection) return <div className="field-hint">先选择连接</div>;
  const schemaOpts = [{ value: '', label: readOnly ? (schema || '默认') : (schemas ? `默认（${schemas.default || '—'}）` : '加载中…') },
    ...((schemas && schemas.schemas) || []).map((s) => ({ value: s, label: s }))];
  if (readOnly && schema && !schemaOpts.some((o) => o.value === schema)) {
    schemaOpts.push({ value: schema, label: schema });
  }
  return (
    <div className="etl-row2">
      <div>
        <label className="field-label">模式</label>
        <Select options={schemaOpts} value={schema || ''} onChange={(v) => onChange({ schema: v, table })} />
      </div>
      <div>
        <label className="field-label">表</label>
        <input className="input" list={`etl-tables-${connection}-${schema}`} value={table || ''} placeholder={readOnly ? '' : (tables ? `${tables.length} 张表` : '加载中…')}
          onChange={(e) => onChange({ schema, table: e.target.value })} />
        <datalist id={`etl-tables-${connection}-${schema}`}>
          {(tables || []).map((t) => <option key={t.name} value={t.name}>{t.kind === 'view' ? '视图' : '表'}</option>)}
        </datalist>
      </div>
      {err ? <div className="field-hint" style={{ color: 'var(--error)', gridColumn: '1 / -1' }}>{err}</div> : null}
    </div>
  );
}

export function useColumns(connection, schema, table) {
  const readOnly = React.useContext(ReadOnlyContext);
  const [state, setState] = React.useState({ cols: null, indexes: [], error: '' });
  React.useEffect(() => {
    if (!connection || !table || readOnly) { setState({ cols: null, indexes: [], error: '' }); return; }
    let alive = true;
    const t = setTimeout(() => {
      etlApi.columns(connection, schema, table)
        .then((d) => { if (alive) setState({ cols: d.columns || [], indexes: d.indexes || [], error: '' }); })
        .catch((e) => { if (alive) setState({ cols: null, indexes: [], error: e.message }); });
    }, 300);
    return () => { alive = false; clearTimeout(t); };
  }, [connection, schema, table, readOnly]);
  return state;
}

export function FieldSelect({ fields, value, onChange, placeholder, allowEmpty }) {
  const list = fields || [];
  const missing = value && !list.find((f) => f.name === value);
  const opts = [
    ...(allowEmpty || !value ? [{ value: '', label: placeholder || '选择字段…' }] : []),
    ...list.map((f) => ({ value: f.name, label: f.name })),
    ...(missing ? [{ value, label: `${value}（不存在）` }] : []),
  ];
  return <Select options={opts} value={value || ''} onChange={onChange} />;
}

export function KindSelect({ value, onChange, allowAuto, autoLabel }) {
  const opts = [...(allowAuto ? [{ value: '', label: autoLabel || '自动推导' }] : []), ...KIND_OPTIONS];
  return <Select options={opts} value={value || ''} onChange={onChange} />;
}

// ListEditor：等宽网格行编辑器（字段映射、赋值、常量字段等）。
export function ListEditor({ columns, rows, onChange, renderRow, empty, addLabel = '添加', onAdd, extraActions }) {
  const tpl = columns.map((c) => c.width || '1fr').join(' ') + ' 24px';
  const update = (i, patch) => onChange(rows.map((r, j) => (j === i ? { ...r, ...patch } : r)));
  const remove = (i) => onChange(rows.filter((_, j) => j !== i));
  return (
    <div className="etl-list">
      <div className="etl-list-head" style={{ gridTemplateColumns: tpl }}>
        {columns.map((c) => <div key={c.label}>{c.label}</div>)}<div></div>
      </div>
      {rows.length === 0 ? <div className="etl-list-empty">{empty || '暂无'}</div> : null}
      {rows.map((r, i) => (
        <div key={i} className="etl-list-row" style={{ gridTemplateColumns: tpl }}>
          {renderRow(r, (patch) => update(i, patch), i)}
          <button type="button" className="etl-list-x" title="移除" onClick={() => remove(i)}><Icon name="x" size={13} /></button>
        </div>
      ))}
      <div className="etl-list-foot">
        <Btn variant="ghost" size="sm" icon="plus" onClick={onAdd}>{addLabel}</Btn>
        {extraActions}
      </div>
    </div>
  );
}
