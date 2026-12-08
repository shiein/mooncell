// 数据集成设计器中的表达式和 SQL 编辑器。
import React from 'react';
import CodeMirror from '@uiw/react-codemirror';
import { EditorView, keymap, placeholder as cmPlaceholder } from '@codemirror/view';
import { autocompletion } from '@codemirror/autocomplete';
import { sql as sqlLang } from '@codemirror/lang-sql';
import { Btn } from '../components/primitives.jsx';
import { KindTag, Popover, usePopover } from './components.jsx';
import { KIND_LABEL } from './util.js';

const NO_FUNCTIONS = [];
const EXPRESSION_SETUP = { lineNumbers: false, foldGutter: false, highlightActiveLine: false, autocompletion: false };
const SQL_SETUP = { lineNumbers: true, foldGutter: false, highlightActiveLine: false };
const SQL_EXTENSIONS = [sqlLang(), EditorView.lineWrapping];

// ---------------------------------------------------------------- 主题

const themeListeners = new Set();
let themeObserver;

function readDarkTheme() {
  return document.documentElement.getAttribute('data-theme') === 'dark';
}

function subscribeToTheme(listener) {
  themeListeners.add(listener);
  if (!themeObserver) {
    themeObserver = new MutationObserver(() => themeListeners.forEach((notify) => notify()));
    themeObserver.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] });
  }
  return () => {
    themeListeners.delete(listener);
    if (themeListeners.size === 0) {
      themeObserver.disconnect();
      themeObserver = undefined;
    }
  };
}

function useDark() {
  return React.useSyncExternalStore(subscribeToTheme, readDarkTheme);
}

// ---------------------------------------------------------------- 表达式编辑器

// 光标标记：catalog.insert 中的 "|" 是插入后光标位置。
function insertSnippet(view, snippet) {
  const text = snippet.replace('|', '');
  const caret = snippet.indexOf('|');
  const { from, to } = view.state.selection.main;
  view.dispatch({
    changes: { from, to, insert: text },
    selection: { anchor: from + (caret >= 0 ? caret : text.length) },
    scrollIntoView: true,
  });
  view.focus();
}

const IDENT_RE = /^[\p{L}_][\p{L}\p{N}_]*$/u;

function buildCompletions(fields, vars, functions) {
  return (ctx) => {
    const word = ctx.matchBefore(/[\p{L}\p{N}_]+/u);
    if (!word && !ctx.explicit) return null;
    const opts = [];
    (fields || []).forEach((f) => {
      const ok = IDENT_RE.test(f.name);
      opts.push({
        label: ok ? f.name : `field("${f.name}")`, type: 'variable', detail: KIND_LABEL[f.kind] || f.kind, boost: 3,
        info: f.nativeType ? `源类型 ${f.nativeType}` : undefined,
      });
    });
    Object.entries(vars || {}).forEach(([name, kind]) => {
      opts.push({ label: `var("${name}")`, displayLabel: name, type: 'constant', detail: `变量 · ${KIND_LABEL[kind] || kind}`, boost: 2 });
    });
    (functions || []).filter((f) => !f.operator).forEach((f) => {
      opts.push({
        label: f.name, type: 'function', detail: f.signature, info: f.description,
        apply: (view, c, from, to) => {
          view.dispatch({ changes: { from, to, insert: '' } });
          insertSnippet(view, f.insert);
        },
      });
    });
    return { from: word ? word.from : ctx.pos, options: opts, validFor: /^[\p{L}\p{N}_]*$/u };
  };
}

/**
 * ExpressionEditor：单行/多行表达式输入，带字段/变量/函数补全与可点选的函数目录。
 * props: value, onChange, fields（可用字段）, vars（变量 → 类型）, functions/categories（目录）, error, hint, placeholder, multiline
 */
export function ExpressionEditor({ value, onChange, fields, vars, catalog, error, hint, placeholder, multiline, autoFocus }) {
  const dark = useDark();
  const viewRef = React.useRef(null);
  const pop = usePopover();
  const functions = catalog?.functions || NO_FUNCTIONS;
  const ext = React.useMemo(() => [
    autocompletion({ override: [buildCompletions(fields, vars, functions)], icons: false }),
    EditorView.lineWrapping,
    cmPlaceholder(placeholder || '输入表达式，如 upper(trim(name))'),
    ...(multiline ? [] : [keymap.of([{ key: 'Enter', run: () => true }])]),
    EditorView.theme({ '&': { backgroundColor: 'transparent' }, '.cm-gutters': { display: 'none' } }),
  ], [fields, vars, functions, placeholder, multiline]);
  return (
    <div>
      <div className="etl-expr" data-invalid={error ? 'true' : undefined}>
        <CodeMirror value={value || ''} onChange={(v) => onChange(multiline ? v : v.replace(/\n/g, ' '))}
          theme={dark ? 'dark' : 'light'} basicSetup={EXPRESSION_SETUP}
          extensions={ext} autoFocus={autoFocus}
          minHeight={multiline ? '60px' : undefined}
          onCreateEditor={(v) => { viewRef.current = v; }} />
        <button type="button" className="etl-expr-fx" data-open={pop.isOpen ? 'true' : undefined} title="函数目录" onClick={pop.open}>ƒx</button>
      </div>
      {error ? <div className="etl-expr-msg" data-tone="error">{error}</div>
        : hint ? <div className="etl-expr-msg" data-tone="muted">{hint}</div> : null}
      <Popover anchor={pop.anchor} onClose={pop.close} width={600} height={420} align="right" className="etl-fncat">
        <FunctionCatalog catalog={catalog} fields={fields} vars={vars}
          onInsert={(snippet) => { if (viewRef.current) insertSnippet(viewRef.current, snippet); pop.close(); }} />
      </Popover>
    </div>
  );
}

function FunctionCatalog({ catalog, fields, vars, onInsert }) {
  const [cat, setCat] = React.useState('字段与变量');
  const [kw, setKw] = React.useState('');
  const fns = (catalog && catalog.functions) || [];
  const cats = (catalog && catalog.functionCategories) || [];
  const list = React.useMemo(() => {
    const k = kw.trim().toLowerCase();
    return fns.filter((f) => (k ? (f.name + f.description + f.signature).toLowerCase().includes(k) : f.category === cat));
  }, [fns, cat, kw]);
  const [sel, setSel] = React.useState(null);
  const cur = list.find((f) => f.name === sel) || list[0];
  const refItems = cat === '字段与变量' && !kw ? [
    ...(fields || []).map((f) => ({ key: 'f:' + f.name, label: f.name, kind: f.kind, insert: IDENT_RE.test(f.name) ? f.name : `field("${f.name}")`, from: '字段' })),
    ...Object.entries(vars || {}).map(([n, k]) => ({ key: 'v:' + n, label: n, kind: k, insert: `var("${n}")`, from: '变量' })),
  ] : [];
  return (
    <React.Fragment>
      <div className="etl-fncat-col" style={{ paddingTop: 6 }}>
        {cats.map((c) => (
          <button key={c} type="button" className="etl-fncat-cat" data-active={String(!kw && c === cat)} onClick={() => { setCat(c); setKw(''); setSel(null); }}>{c}</button>
        ))}
      </div>
      <div className="etl-fncat-col" style={{ display: 'flex', flexDirection: 'column' }}>
        <div className="etl-fncat-search">
          <input className="input input-sm" placeholder="搜索函数…" value={kw} onChange={(e) => { setKw(e.target.value); setSel(null); }} autoFocus />
        </div>
        <div style={{ flex: 1, overflowY: 'auto' }}>
          {refItems.map((r) => (
            <button key={r.key} type="button" className="etl-fncat-fn" onClick={() => onInsert(r.insert)} title={`插入${r.from} ${r.label}`}
              style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
              <KindTag kind={r.kind} /><span style={{ overflow: 'hidden', textOverflow: 'ellipsis' }}>{r.label}</span>
              <span style={{ marginLeft: 'auto', fontFamily: 'var(--font-ui)', fontSize: 11, color: 'var(--muted-fg)' }}>{r.from}</span>
            </button>
          ))}
          {list.map((f) => (
            <button key={f.name} type="button" className="etl-fncat-fn" data-active={String(cur && f.name === cur.name)}
              onClick={() => setSel(f.name)} onDoubleClick={() => onInsert(f.insert)}>{f.name}</button>
          ))}
          {!list.length && !refItems.length ? <div className="etl-list-empty">没有匹配的函数</div> : null}
        </div>
      </div>
      <div className="etl-fncat-col etl-fncat-detail">
        {cur ? (
          <React.Fragment>
            <div>
              <div className="etl-fncat-sig">{cur.signature}</div>
              <div style={{ fontSize: 11.5, color: 'var(--muted-fg)', marginTop: 4 }}>
                {cur.operator ? '运算符' : '返回'} {cur.returns && !cur.operator ? <b style={{ fontWeight: 600 }}>{KIND_LABEL[cur.returns] || (cur.returns === 'any' ? '随参数' : cur.returns)}</b> : null}
              </div>
            </div>
            <div className="etl-fncat-desc">{cur.description}</div>
            {(cur.examples || []).map((e, i) => (
              <div key={i} className="etl-fncat-ex"><div>{e.expr}</div><span>→ {e.result}</span></div>
            ))}
            <div style={{ marginTop: 'auto' }}>
              <Btn variant="primary" size="sm" icon="plus" onClick={() => onInsert(cur.insert)}>插入</Btn>
              <span style={{ fontSize: 11.5, color: 'var(--muted-fg)', marginLeft: 10 }}>双击函数名也可插入</span>
            </div>
          </React.Fragment>
        ) : <div className="etl-muted">选择一个函数查看释义与示例</div>}
      </div>
    </React.Fragment>
  );
}

// ---------------------------------------------------------------- SQL 编辑器

export function SqlEditor({ value, onChange, height = 160, vars }) {
  const dark = useDark();
  const names = Object.keys(vars || {}).filter((n) => !['RUN_ID', 'RUN_START', 'TRIGGER'].includes(n));
  return (
    <div>
      <div className="etl-expr" style={{ overflow: 'hidden' }}>
        <CodeMirror value={value || ''} onChange={onChange} height={`${height}px`} theme={dark ? 'dark' : 'light'}
          basicSetup={SQL_SETUP} extensions={SQL_EXTENSIONS} />
      </div>
      <div className="etl-expr-msg" data-tone="muted">
        {'${变量} 作为绑定参数（安全，推荐）；#{变量} 只能替换表名/模式名'}
        {names.length ? <span>　可用：{names.map((n) => <code key={n} className="code-chip" style={{ marginLeft: 4 }}>{'${' + n + '}'}</code>)}</span> : null}
      </div>
    </div>
  );
}
