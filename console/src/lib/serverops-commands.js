const quote = (value) => "'" + value.replaceAll("'", "'\\''") + "'";
const shell = (script) => 'sh -c ' + quote(script);
const admin = 'run_admin() { if [ "$(id -u)" = 0 ]; then "$@"; else sudo "$@"; fi; }; ';
const linuxOnly = 'if [ "$(uname -s)" != Linux ]; then printf "%s\\n" "此命令仅适用于 Linux" >&2; exit 1; fi; ';
const unavailable = 'printf "%s\\n" "当前系统缺少对应工具" >&2; exit 1';

export const serverCommands = [
  { id: 'system', label: '系统与内核' },
  { id: 'cpu', label: 'CPU 与负载' },
  { id: 'memory', label: '内存占用' },
  { id: 'disk', label: '磁盘占用' },
  { id: 'port', label: '查询端口关联进程', port: true },
  { id: 'process', label: '按名称或参数查进程', text: '进程关键字' },
  { id: 'file', label: '全机搜索文件', text: '文件名或通配符' },
  { id: 'directory', label: '全机搜索目录', text: '目录名或通配符' },
  { id: 'firewall-list', label: '查询防火墙规则' },
  { id: 'firewall-add', label: '新增放行端口', port: true, change: true },
  { id: 'firewall-remove', label: '移除放行端口', port: true, change: true },
];

export function buildServerCommand(id, input = {}) {
  const preset = serverCommands.find((item) => item.id === id);
  if (!preset) return '';
  const port = String(input.port ?? '').trim();
  const text = String(input.text ?? '').trim();
  if (preset.port && (!/^\d{1,5}$/.test(port) || +port < 1 || +port > 65535)) {
    throw new Error('端口须为 1–65535 的整数');
  }
  if (preset.text && (!text || text.length > 255 || /[\x00-\x1f\x7f]/.test(text))) {
    throw new Error('请输入 1–255 个字符，避免控制字符');
  }
  switch (id) {
    case 'system':
      return 'uname -a';
    case 'cpu':
      return shell('uname -sr; uptime; if command -v mpstat >/dev/null; then mpstat 1 1; ' +
        'else ps -Ao pid,comm,pcpu,pmem | sort -k3,3nr | head -n 15; fi');
    case 'memory':
      return shell('case "$(uname -s)" in Linux) free -h ;; Darwin) vm_stat ;; ' +
        'FreeBSD) sysctl hw.physmem vm.stats.vm.v_free_count hw.pagesize ;; *) ' + unavailable + ' ;; esac');
    case 'disk':
      return 'df -h';
    case 'port':
      return shell(admin + 'if [ "$(uname -s)" = Linux ] && command -v ss >/dev/null; then ' +
        (input.privileged ? 'run_admin ' : '') + 'ss -lntup ' +
        quote('sport = :' + Number(port)) + '; elif command -v lsof >/dev/null; then ' +
        (input.privileged ? 'run_admin ' : '') + 'lsof -nP -iTCP:' +
        Number(port) + ' -iUDP:' + Number(port) + '; elif command -v sockstat >/dev/null; then ' +
        (input.privileged ? 'run_admin ' : '') + 'sockstat -l -P tcp,udp -p ' +
        Number(port) + '; else ' + unavailable + '; fi');
    case 'process':
      return shell('ps -Ao pid=,comm=,command= | MC_MATCH=' + quote(text) +
        ' MC_SHELL=$$ awk \'$1 != ENVIRON["MC_SHELL"] && index($0, ENVIRON["MC_MATCH"])\'');
    case 'file':
    case 'directory': {
      const find = 'find / \\( -path /proc -o -path /sys -o -path /dev -o -path /run \\) -prune -o -type ' +
        (id === 'file' ? 'f' : 'd') + ' -name ' + quote(text) + ' -print';
      // Keep find's exit status and surface diagnostics other than repeated permission errors.
      const filter = 'awk \'/^find: .*: Permission denied$/ { denied++; next } /^find: / { print > "/dev/stderr"; next } { print } END { if (denied) printf "因权限跳过 %d 个路径\\n", denied > "/dev/stderr" }\'';
      return shell('if command -v bash >/dev/null; then exec bash -o pipefail -c ' +
        quote('LC_ALL=C ' + find + ' 2>&1 | ' + filter) + '; else exec ' + find + '; fi');
    }
    case 'firewall-list':
      return shell(linuxOnly + admin + 'firewalld_active() { if command -v systemctl >/dev/null && [ -d /run/systemd/system ]; ' +
        'then systemctl is-active --quiet firewalld; else run_admin firewall-cmd --state >/dev/null; fi; }; ' +
        'if command -v firewall-cmd >/dev/null && firewalld_active; ' +
        'then run_admin firewall-cmd --list-all-zones; elif command -v ufw >/dev/null; then run_admin ufw status verbose; ' +
        'elif command -v nft >/dev/null; then run_admin nft list ruleset; elif command -v iptables >/dev/null; ' +
        'then run_admin iptables -S; else ' + unavailable + '; fi');
    default: {
      if (!['tcp', 'udp'].includes(input.protocol)) throw new Error('请选择 TCP 或 UDP');
      const rule = Number(port) + '/' + input.protocol;
      const remove = id === 'firewall-remove';
      if (input.firewall === 'firewalld') {
        const persistent = input.persistent ? ' --permanent' : '';
        return shell(linuxOnly + admin + 'run_admin firewall-cmd' + persistent +
          ' --' + (remove ? 'remove' : 'add') + '-port=' + rule);
      }
      if (input.firewall === 'ufw') {
        return shell(linuxOnly + admin + 'run_admin ufw ' + (remove ? 'delete ' : '') + 'allow ' + rule);
      }
      throw new Error('请选择主机上正在使用的防火墙');
    }
  }
}
