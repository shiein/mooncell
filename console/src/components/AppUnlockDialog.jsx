import React from 'react';
import { appOperationLock, listAgentNodes } from '../lib/api.js';
import { Btn, Dialog, Select } from './primitives.jsx';

export function AppUnlockDialog({ app, action, onDone, onDelete, deleteMessage }) {
  const [key, setKey] = React.useState('');
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState('');
  const formID = React.useId();
  const keyID = React.useId();

  async function submit(e) {
    e.preventDefault();
    if (busy || !key) return;
    setBusy(true);
    setError('');
    try {
      if (onDelete) {
        await onDelete(key);
      } else {
        const result = await appOperationLock(app.id, 'unlock', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ key }),
        });
        if (result.locked && !result.unlocked) throw new Error('应用解锁未完成');
      }
      onDone(true);
    } catch (err) {
      setError(err.message);
    } finally {
      setKey('');
      setBusy(false);
    }
  }

  return (
    <Dialog open width={420} title={onDelete ? '删除应用' : `解锁 · ${app.name}`}
      desc={onDelete ? deleteMessage : action ? `解锁后继续${action}。本次登录期间有效。` : '本次登录期间有效。'}
      onClose={() => onDone(false)} noClose={busy}
      foot={<>
        <Btn variant="ghost" disabled={busy} onClick={() => onDone(false)}>取消</Btn>
        <Btn variant={onDelete ? 'destructive' : 'primary'} icon={onDelete ? 'trash' : 'lockOpen'}
          type="submit" form={formID} disabled={busy || !key}>
          {busy ? '验证中…' : onDelete ? '删除' : '验证并解锁'}
        </Btn>
      </>}>
      <form id={formID} onSubmit={submit}>
        <label className="field-label" htmlFor={keyID}>Agent 连接密钥</label>
        <input id={keyID} className="input mono" type="password" autoComplete="off"
          autoFocus spellCheck={false} value={key} disabled={busy} onChange={(e) => setKey(e.target.value)} />
        {error ? <div role="alert" style={{ color: 'var(--error)', marginTop: 8, fontSize: 12 }}>{error}</div> : null}
      </form>
    </Dialog>
  );
}

export function AppAgentRecoveryDialog({ name, requireKey, onSubmit, onClose }) {
  const [agents, setAgents] = React.useState([]);
  const [agent, setAgent] = React.useState('');
  const [key, setKey] = React.useState('');
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState('');
  const formID = React.useId();
  React.useEffect(() => {
    let active = true;
    listAgentNodes().then((items) => {
      if (!active) return;
      if (!items?.length) setError('当前没有可选择的 Agent');
      else setAgents(items);
    }).catch((err) => { if (active) setError(err.message); });
    return () => { active = false; };
  }, []);

  async function submit(event) {
    event.preventDefault();
    if (busy || !agent || (requireKey && !key)) return;
    setBusy(true);
    setError('');
    try {
      await onSubmit(agent, key);
    } catch (err) {
      setError(err.message);
    } finally {
      setKey('');
      setBusy(false);
    }
  }

  return <Dialog open width={450} title={`重新关联 Agent · ${name}`}
    desc={requireKey ? '请选择可用 Agent，并验证其连接密钥。应用会保持锁定。' : '原 Agent 已不可用。请选择还原后的应用管理目标。'}
    onClose={onClose} noClose={busy}
    foot={<>
      <Btn variant="ghost" disabled={busy} onClick={onClose}>取消</Btn>
      <Btn variant="primary" type="submit" form={formID} disabled={!agent || busy || (requireKey && !key)}>
        {busy ? '处理中…' : requireKey ? '验证并关联' : '关联并还原'}
      </Btn>
    </>}>
    <form id={formID} onSubmit={submit} style={{ display: "grid", gap: 10 }}>
      <label>目标 Agent
        <Select aria-label="目标 Agent" value={agent} onChange={setAgent} disabled={busy}
          options={[{ value: '', label: '请选择', disabled: true }, ...agents.map((item) => ({ value: item.id, label: item.name }))]} />
      </label>
      {requireKey ? <label>Agent 连接密钥
        <input className="input mono" type="password" autoComplete="off" value={key} disabled={busy}
          onChange={(e) => setKey(e.target.value)} />
      </label> : null}
      {error ? <div role="alert" style={{ color: 'var(--error)' }}>{error}</div> : null}
    </form>
  </Dialog>;
}
