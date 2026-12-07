import React from 'react';
import { Btn, Dialog, Field, Select, toast } from '../primitives.jsx';
import { buildServerCommand, serverCommands } from '../../lib/serverops-commands.js';

const protocols = [{ value: 'tcp', label: 'TCP' }, { value: 'udp', label: 'UDP' }];
const firewalls = [
  { value: '', label: '请选择', disabled: true },
  { value: 'firewalld', label: 'firewalld' },
  { value: 'ufw', label: 'UFW' },
];
const presets = serverCommands.map(({ id, label }) => ({ value: id, label }));

export function CommandDialog({ onClose }) {
  const [id, setID] = React.useState('system');
  const [port, setPort] = React.useState('');
  const [text, setText] = React.useState('');
  const [protocol, setProtocol] = React.useState('tcp');
  const [firewall, setFirewall] = React.useState('');
  const [persistent, setPersistent] = React.useState(false);
  const [privileged, setPrivileged] = React.useState(false);
  const [reviewed, setReviewed] = React.useState(false);
  const outputRef = React.useRef(null);
  const preset = serverCommands.find((item) => item.id === id);
  let command = '';
  let error = '';
  try {
    command = buildServerCommand(id, { port, text, protocol, firewall, persistent, privileged });
  } catch (err) {
    error = err.message;
  }

  const update = (setter) => (value) => {
    setter(value);
    setReviewed(false);
  };

  async function copyCommand() {
    if (!command || (preset.change && !reviewed)) return;
    try {
      await navigator.clipboard.writeText(command);
      toast('已复制命令');
    } catch (_) {
      outputRef.current?.focus();
      outputRef.current?.select();
    }
  }

  return (
    <Dialog open width={530} title="常用命令" desc="预览后复制，在目标终端粘贴执行。" onClose={onClose}
      foot={<><Btn variant="ghost" onClick={onClose}>关闭</Btn>
        <Btn variant="primary" icon="copy" onClick={copyCommand}
          disabled={!command || (preset.change && !reviewed)}>复制命令</Btn></>}>
      <div className="serverops-connect-fields">
        <Field label="操作"><Select aria-label="操作" value={id} onChange={update(setID)} options={presets} /></Field>
        {preset.port ? <Field label="端口">
          <input className="input mono" inputMode="numeric" aria-label="端口" value={port} maxLength={5}
            onChange={(event) => update(setPort)(event.target.value)} />
        </Field> : null}
        {id === 'port' ? <label className="serverops-connect-option">
          <input type="checkbox" checked={privileged} onChange={(event) => setPrivileged(event.target.checked)} />
          <span>使用 sudo 查看其他用户的进程<small>需要目标主机授予 sudo 权限。</small></span>
        </label> : null}
        {preset.text ? <Field label={preset.text} hint={id === 'process' ? '按字面匹配进程名称和参数' : '支持通配符，搜索跳过 /proc、/sys、/dev、/run'}>
          <input className="input mono" aria-label={preset.text} value={text} maxLength={255}
            onChange={(event) => setText(event.target.value)} />
        </Field> : null}
        {preset.change ? <>
          <div className="serverops-command-fields">
            <Field label="防火墙"><Select aria-label="防火墙" value={firewall} onChange={update(setFirewall)} options={firewalls} /></Field>
            <Field label="协议"><Select aria-label="协议" value={protocol} onChange={update(setProtocol)} options={protocols} /></Field>
          </div>
          {firewall === 'firewalld' ? <label className="serverops-connect-option">
            <input type="checkbox" checked={persistent} onChange={(event) => update(setPersistent)(event.target.checked)} />
            <span>仅修改永久配置<small>针对默认区域，重新加载规则或服务重启后生效。</small></span>
          </label> : null}
        </> : null}
        <Field label="命令预览">
          <textarea readOnly rows={4} ref={outputRef} aria-label="命令预览" className="input mono serverops-command-preview"
            value={preset.change && !reviewed ? '' : command} placeholder={error || '勾选确认后显示命令'} />
        </Field>
        {preset.change ? <label className="serverops-connect-option">
          <input type="checkbox" disabled={!command} checked={reviewed} onChange={(event) => setReviewed(event.target.checked)} />
          <span>我确认目标主机和端口，执行后将修改此端口的放行规则。</span>
        </label> : null}
      </div>
    </Dialog>
  );
}
