// SSH 密码与本地加密口令仅在处理这次连接期间保留在组件内存。
import React from 'react';
import { Btn, Field, Spinner, Dialog } from '../primitives.jsx';
import { canEncryptServerPassword, readServerPassword } from '../../lib/serverops-credentials.js';

export function PasswordDialog({ open, resource, user, saved, hasLease, previousKeepAlive, busy, error, onConnect, onForget, onClose }) {
  const [password, setPassword] = React.useState('');
  const [passphrase, setPassphrase] = React.useState('');
  const [keepAlive, setKeepAlive] = React.useState(false);
  const [remember, setRemember] = React.useState(false);
  const [mode, setMode] = React.useState('password');
  const [decrypting, setDecrypting] = React.useState(false);
  const [localError, setLocalError] = React.useState('');
  const inputRef = React.useRef(null);
  const formID = React.useId();
  const encryptionReady = canEncryptServerPassword();
  const working = busy || decrypting;
  const useSaved = mode === 'saved';
  const preferredMode = hasLease ? 'lease' : saved && encryptionReady ? 'saved' : 'password';

  React.useEffect(() => {
    setPassword('');
    setPassphrase('');
    setKeepAlive(previousKeepAlive);
    setRemember(false);
    setMode(preferredMode);
    setLocalError('');
    if (!open) return;
    const timer = setTimeout(() => inputRef.current?.focus(), 50);
    return () => clearTimeout(timer);
  }, [open]);

  function switchMode(next) {
    setMode(next);
    setPassword('');
    setPassphrase('');
    setRemember(false);
    setLocalError('');
  }

  const canSubmit = mode === 'lease' ? hasLease
    : useSaved ? !!passphrase : !!password && (!remember || passphrase.length >= 12);
  const submit = async (event) => {
    event.preventDefault();
    if (working || !canSubmit) return;
    setLocalError('');
    setPassword('');
    setPassphrase('');
    if (!useSaved) {
      const code = await onConnect(password, { keepAlive, passphrase: remember ? passphrase : '' });
      if (mode === 'lease' && code === 'PASSWORD_REQUIRED') switchMode(saved && encryptionReady ? 'saved' : 'password');
      return;
    }
    setDecrypting(true);
    try {
      const savedPassword = await readServerPassword(user, resource, passphrase);
      if (await onConnect(savedPassword, { keepAlive }) === 'SSH_AUTH_FAILED') switchMode('password');
    } catch (err) {
      setLocalError(err.message);
    } finally {
      setDecrypting(false);
    }
  };

  return (
    <Dialog open={open} onClose={onClose} noClose={working} width={420}
      title="连接服务器"
      desc={resource ? `${resource.username}@${resource.host}:${resource.port}` : ''}
      foot={<React.Fragment>
        <Btn variant="ghost" disabled={working} onClick={onClose}>取消</Btn>
        <Btn variant="primary" icon="terminal" disabled={working || !canSubmit} type="submit" form={formID}>
          {working ? <Spinner size={12} /> : '连接'}
        </Btn>
      </React.Fragment>}>
      <form id={formID} onSubmit={submit} className="serverops-connect-fields">
        {saved || hasLease ? <div className="serverops-credential-actions">
          {hasLease && mode !== 'lease' ? <Btn size="sm" variant="outline" type="button" disabled={working}
            onClick={() => switchMode('lease')}>使用本次登录的凭据</Btn> : null}
          {saved && !useSaved ? <Btn size="sm" variant="outline" type="button" disabled={working || !encryptionReady}
            onClick={() => switchMode('saved')}>使用已保存的密码</Btn> : null}
          {mode !== 'password' ? <Btn size="sm" variant="outline" type="button" disabled={working}
            onClick={() => switchMode('password')}>输入 SSH 密码</Btn> : null}
          {saved ? <Btn size="sm" variant="ghost" type="button" disabled={working}
            onClick={() => { if (onForget() && useSaved) switchMode(hasLease ? 'lease' : 'password'); }}>忘记已保存密码</Btn> : null}
        </div> : null}
        {mode === 'lease' ? <div className="field-hint">将使用本次 Mooncell 登录的 SSH 凭据。</div> : null}
        {mode === 'password' ? <Field label="SSH 密码">
          <input ref={inputRef} className="input" type="password" autoComplete="off"
            aria-label="SSH 密码"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            disabled={working}
            placeholder="输入远端 SSH 密码" />
        </Field> : null}
        <label className="serverops-connect-option">
          <input type="checkbox" checked={keepAlive} disabled={working} onChange={(e) => setKeepAlive(e.target.checked)} />
          <span>保持连接<small>免除 SSH 闲置超时。Mooncell 登录仍会在闲置超时或到达最长时长后结束。</small></span>
        </label>
        {mode === 'password' ? <label className="serverops-connect-option">
          <input type="checkbox" checked={remember} disabled={working || !encryptionReady}
            onChange={(e) => { setRemember(e.target.checked); setPassphrase(''); }} />
          <span>在此浏览器加密保存 SSH 密码<small>{encryptionReady ? '请仅在个人浏览器使用。退出后密文仍留在此浏览器，可在这里主动清除。' : '需通过 HTTPS 或 localhost 打开 Mooncell'}</small></span>
        </label> : null}
        {useSaved || remember ? <Field label="本地加密口令" hint={useSaved ? undefined : '至少 12 个字符，口令只在本次加解密期间使用'}>
          <input ref={useSaved ? inputRef : undefined} className="input" type="password" autoComplete={useSaved ? "off" : "new-password"}
            value={passphrase} disabled={working} minLength={remember ? 12 : undefined}
            onChange={(e) => setPassphrase(e.target.value)} aria-label="本地加密口令" />
        </Field> : null}
        {localError || error ? (
          <div role="alert" className="serverops-field-error">{localError || error}</div>
        ) : null}
      </form>
    </Dialog>
  );
}
