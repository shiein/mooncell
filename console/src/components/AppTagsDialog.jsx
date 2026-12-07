import React from 'react';
import { Btn, Dialog, Spinner } from './primitives.jsx';

export function AppTagsDialog({ app, onClose, onSave }) {
  const [draft, setDraft] = React.useState(() => {
    const tags = Array.isArray(app.tags) && app.tags.length ? app.tags : [''];
    return tags.map((name, id) => ({ id, name }));
  });
  const nextId = React.useRef(draft.length);
  const [saving, setSaving] = React.useState(false);
  const [error, setError] = React.useState('');

  const add = () => {
    const row = { id: nextId.current++, name: '', focus: true };
    setDraft((rows) => [...rows, row]);
  };
  const save = async () => {
    setSaving(true);
    setError('');
    try {
      await onSave(draft.map(({ name }) => name.trim()).filter(Boolean));
      onClose();
    } catch (err) {
      setError(err.message || '保存标签失败');
      setSaving(false);
    }
  };

  return (
    <Dialog open noClose={saving} onClose={onClose} title="管理应用标签" desc={app.name} width={440}
      foot={<>
        <Btn variant="ghost" disabled={saving} onClick={onClose}>取消</Btn>
        <Btn variant="primary" disabled={saving} onClick={save}>{saving ? <Spinner size={14} /> : '保存标签'}</Btn>
      </>}>
      <div className="app-tag-editor">
        {draft.map(({ id, name, focus }, index) => (
          <div key={id} className="app-tag-editor-row">
            <input className="input" aria-label={`标签 ${index + 1}`} placeholder="输入标签名称"
              autoFocus={index === 0 || focus} value={name} disabled={saving}
              onChange={(event) => {
                const value = event.target.value;
                setDraft((rows) => rows.map((row) => row.id === id ? { ...row, name: value } : row));
              }} />
            <Btn variant="ghost" icon="trash" title="移除标签" aria-label={`移除标签 ${index + 1}`} disabled={saving}
              onClick={() => setDraft((rows) => rows.filter((row) => row.id !== id))} />
          </div>
        ))}
        <Btn size="sm" icon="plus" disabled={saving} onClick={add}>添加标签</Btn>
        {error ? <p role="alert" style={{ color: 'var(--error)' }}>{error}</p> : null}
      </div>
    </Dialog>
  );
}
