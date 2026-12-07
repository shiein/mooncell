// Mooncell — 应用列表 + 新建应用向导(JSON Schema 动态表单 + 预检)
import React from 'react';
import { useMC, DEPLOY_TYPES, isProcessType, timeAgo, fmtTime, STAGES, stageOf } from '../lib/data.js';
import { Dialog, Btn, Field, Select, Switch, Checkbox, Icon, Spinner, TypeBadge, StatusBadge, Badge, EmptyState, confirmDialog, toast } from '../components/primitives.jsx';
import { DeployDialog } from '../components/pipeline.jsx';
import { PageHead } from '../components/Shell.jsx';
import { JavaLaunchPreview } from '../components/JavaLaunchPreview.jsx';
import { AppAgentRecoveryDialog, AppUnlockDialog } from '../components/AppUnlockDialog.jsx';
import { AppTagsDialog } from '../components/AppTagsDialog.jsx';
import { listAgentNodes, precheckApp, getAgentCapabilities, appTrashPage } from '../lib/api.js';

// APP_SCHEMAS 只描述各 type 的「特有字段」;工作目录 / 健康检查这类进程类通用字段由下方
// 统一渲染(与编辑表单 ConfigTab 字段对齐,杜绝新建/编辑漂移)。
const APP_SCHEMAS = {
  "java-jar": [
    { key: "path", label: "JAR 目标路径(完整文件路径,含文件名)", ph: "/srv/apps/my-app/app.jar", mono: true, required: true },
    { key: "jvm", label: "JVM 参数", ph: "-Xms512m -Xmx2g", hint: "传给 Java，位于 -jar 之前。", mono: true },
    { key: "appArgs", label: "应用参数", ph: "--spring.config.location=file:/srv/apps/my-app/application.yml", hint: "传给应用，位于 JAR 路径之后。", mono: true },
    { key: "user", label: "启动用户", ph: "appuser" },
    { key: "logs", label: "日志文件路径(用于在线 tail,需具体文件、不支持通配/~)", ph: "/srv/apps/my-app/logs/app.log", mono: true },
  ],
  "tomcat-war": [
    { key: "path", label: "WAR 目标路径(webapps 下)", ph: "/opt/tomcat/webapps/report.war", mono: true, required: true },
    { key: "reload", label: "部署后 systemctl restart tomcat", type: "switch", def: false },
  ],
  "tongweb-war": [
    { key: "path", label: "WAR 目标路径(TongWeb deployment 下的完整文件路径)", ph: "/opt/TongWeb/deployment/frontend.war", mono: true, required: true, hint: "前端、后端分别创建应用并填写各自 WAR 文件路径" },
  ],
  "native-binary": [
    { key: "path", label: "二进制目标路径(完整文件路径)", ph: "/srv/apps/my-app/server", mono: true, required: true, hint: "任意语言(Go/Rust/C++…)为目标机编译的自包含可执行文件;部署前校验架构匹配" },
    { key: "args", label: "启动参数", ph: "--config config.toml", mono: true },
  ],
  "python": [
    { key: "interp", label: "解释器路径(支持 venv)", ph: "/srv/apps/my-app/venv/bin/python", mono: true },
    { key: "entry", label: "入口脚本", ph: "main.py", mono: true, required: true },
    { key: "args", label: "启动参数", ph: "--port 8090", mono: true },
  ],
  "node": [
    { key: "entry", label: "入口文件", ph: "server.js", mono: true, required: true },
    { key: "nodePath", label: "node 路径", ph: "/usr/local/bin/node", mono: true },
    { key: "args", label: "启动参数", ph: "--port 8090", mono: true },
  ],
  "static-nginx": [
    { key: "path", label: "目标目录", ph: "/data/web/my-app", mono: true, required: true },
    { key: "keepRoot", label: "整目录替换(否则仅 dist 内容)", type: "switch", def: true },
    { key: "reload", label: "部署后触发 reload 钩子", type: "switch", def: false },
    { key: "nginxContainer", label: "nginx 容器名(Docker 部署时填,留空=宿主机 nginx)", ph: "nginx-proxy", mono: true, hint: "填了则 reload 改为 docker restart <容器名>;留空走宿主机 nginx -s reload" },
  ],
};

// 健康检查方式取值,与编辑表单 ConfigTab 完全一致(后端 healthSpec 实际只看「目标」内容 + 端口,
// 方式仅作展示标签:HTTP 200=目标填 http(s) URL;端口探活=用端口 tcp 探活;进程存活/无=仅判进程托管态)。
const HEALTH_TYPES = ["HTTP 200", "端口探活", "进程存活", "无"];

function CreateAppDialog({ open, onClose }) {
  const store = useMC();
  const [step, setStep] = React.useState(0);
  const [type, setType] = React.useState(null);
  const [form, setForm] = React.useState({});
  const [checks, setChecks] = React.useState([]);
  const [agents, setAgents] = React.useState([{ id: "default", name: "本机 Agent" }]);
  const [caps, setCaps] = React.useState(null); // 选中 Agent 的真实能力清单;null=未知(Agent 不可达)
  const timers = React.useRef([]);
  React.useEffect(() => {
    if (open) {
      setStep(0); setType(null); setForm({}); setChecks([]);
      listAgentNodes().then((a) => { if (a && a.length) setAgents(a); });
    }
    return () => timers.current.forEach(clearTimeout);
  }, [open]);
  // 据选中的 Agent 拉真实能力清单(Runner 过滤用真实能力,不再用 mock AGENT.caps)。
  React.useEffect(() => {
    if (!open) return;
    setCaps(null);
    getAgentCapabilities(form.agentId).then((c) => setCaps(c && c.capabilities ? c.capabilities : null));
  }, [open, form.agentId]);

  // 由应用名派生 Agent 端合法 slug:Agent 的 nameRe 要求首字符为字母数字(见 deployer.go),
  // 故必须剥掉首尾连字符——纯中文名经 [^a-z0-9]→"-" 会塌成 "-",拼随机后缀后以 "-" 开头会被 Agent 判非法。
  // slice 后可能再造出尾部 "-",故二次剥除;全空(纯非 ASCII 名)兜底为 "app"。应用名本身可中文,id 只是内部 slug。
  const appId = () => (form.name || "").toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+/, "").slice(0, 24).replace(/-+$/, "") || "app";
  // 落盘路径:预检与创建共用同一计算,避免"预检校验 A 路径、实际部署落盘 B 路径"不一致。
  // python/node → 入口脚本;static → web root 目录(软链);go/java → 制品文件(不能是目录)。
  const binPathOf = (id) => {
    if (type === "python" || type === "node")
      return `/srv/apps/${id}/${form.entry || (type === "node" ? "server.js" : "app.py")}`;
    if (type === "static-nginx") return form.path || `/srv/apps/${id}`;
    return form.path || `/srv/apps/${id}/app`;
  };
  // 必填项缺失:进程类/static/tomcat 的落盘路径(python/node 是入口文件)必填,杜绝漏填后
  // 静默 fallback 到 /srv/apps/<id>/app 这类隐藏路径——用户填的制品"找不到"多由此而来。
  const requiredMissing = () => {
    if (type === "python" || type === "node") { if (!(form.entry || "").trim()) return true; }
    else if (isProcessType(type) || type === "static-nginx" || type === "tomcat-war" || type === "tongweb-war") { if (!(form.path || "").trim()) return true; }
    // 健康检查 fail-closed(与后端 validateAppConfig 一致):选了 HTTP/端口就必须给出可用目标,
    // 否则会被后端拒绝(且新建流程不回查结果会"假建")。
    if (isProcessType(type) || type === "tomcat-war" || type === "tongweb-war") {
      const ht = type === "tongweb-war" ? "HTTP 200" : (form.healthType || "端口探活");
      if (ht === "HTTP 200") {
        const h = (form.health || "").trim();
        if (!h.startsWith("http://") && !h.startsWith("https://")) return true;
      }
      if (ht === "端口探活" && !(Number(form.port) > 0)) return true;
    }
    return false;
  };

  const runPrecheck = async () => {
    setStep(2);
    setChecks([{ label: "正在向 Agent 预检…", st: "pending" }]);
    const id = appId();
    const binPath = binPathOf(id);
    // static-nginx 不传端口:端口由 nginx 占用属常态,空闲检查永远过不了(Agent 端同样会跳过,
    // 这里不传是兼容尚未自更新的旧 Agent)。
    const params = new URLSearchParams({
      binPath, port: type === "static-nginx" || type === "tongweb-war" ? "" : (form.port || ""), type,
      runner: selectedRunner(),
      agent: form.agentId || "default",
    });
    // pm2 接管模式:把被接管进程名带给预检,让 Agent 区分"端口被被接管进程占用(正常)"与"被别的进程占用(冲突)"。
    if (selectedRunner() === "pm2" && (form.pm2Name || "").trim()) {
      params.set("pm2Name", form.pm2Name.trim());
    }
    const res = await precheckApp(params.toString());
    if (!res || !res.checks) {
      setChecks([{ label: "Agent 不可达,无法预检(仍可创建,部署时再校验)", st: "warn" }]);
      return;
    }
    setChecks(res.checks.map((c) => ({ label: c.label, st: c.ok ? "ok" : "fail", note: c.detail || "" })));
  };
  const checksDone = checks.length > 0 && checks.every((c) => c.st !== "pending");
  // 预检有 fail(白名单外/端口占用/运行时缺失)禁止创建;warn(Agent 不可达)允许降级创建。
  const checksBlocked = checks.some((c) => c.st === "fail");

  const create = async () => {
    const id = appId();
    // path 即落盘路径,与预检完全一致(binPathOf);interp 是运行时(python 支持 venv、node 自定义路径)。
    const path = binPathOf(id);
    const interp = type === "python" ? (form.interp || "") : type === "node" ? (form.nodePath || "") : "";
    const workdir = type === "java-jar" ? (form.workdir || "").trim() : (form.workdir || `/srv/apps/${id}`);
    const res = await store.addApp({
      id: id + "-" + Math.random().toString(36).slice(2, 5),
      name: form.name || "未命名应用", type, runner: selectedRunner(),
      status: "stopped", version: "—", pid: null, port: +(form.port || (type === "tongweb-war" ? 0 : 8080)),
      path, interp, workdir: type === "tongweb-war" ? "" : workdir,
      // 健康检查默认按类型收敛:进程类/tomcat 无目标时默认「端口探活」;static-nginx 无独立进程,
      // 端口是 nginx 对外服务口——默认「无」(不探活),否则后端 validateAppConfig 会以「端口探活须填有效端口」拒绝落库。
      health: form.health || "", healthType: type === "tongweb-war" ? "HTTP 200" : (form.healthType || (form.health ? "HTTP 200" : (isProcessType(type) || type === "tomcat-war") ? "端口探活" : "无")),
      logPaths: type === "tongweb-war" ? [] : [form.logs || `/srv/apps/${id}/logs/app.log`],
      jvm: type === "tongweb-war" ? "" : (form.jvm || form.args || ""), user: type === "tongweb-war" || selectedRunner() === "nohup" ? "" : (form.user || "appuser"),
      ...(type === "java-jar" ? { appArgs: form.appArgs || "" } : {}),
      agentId: form.agentId || "default",
      stage: form.stage || "prod",
      reload: !!form.reload,
      nginxContainer: (form.nginxContainer || "").trim(),
      pm2Name: selectedRunner() === "pm2" ? (form.pm2Name || "").trim() : "",
      backupKeep: 10, lastDeploy: null, uptime: "—", mem: "—", cpu: "—",
      artifactName: id, extraFiles: [],
    });
    // 落库被拒:保留对话框,让用户按 toast 报错修正后重试;成功才关闭。
    if (res && res.error) return;
    onClose();
  };

  const typeEntries = Object.entries(DEPLOY_TYPES);
  const schema = type ? APP_SCHEMAS[type] : [];
  const runnersOf = type ? DEPLOY_TYPES[type].runners : [];
  // Runner 可用性据选中 Agent 的真实能力清单:仅静态类(无进程/软链)无运行时依赖恒可用;
  // tomcat/pm2/systemd 等均按 caps 判定。能力未知(caps===null=Agent 不可达)才降级不禁用、留预检兜底;
  // caps 已加载但缺该 key → fail-closed 视为不可用(与 Agent 预检一致,不放过未自检出的能力)。
  const capOk = (r) => {
    if (r === "无进程" || r === "软链" || r === "nohup" || r === "tongweb") return true; // TongWeb 由目标路径+部署后 HTTP 探活确认
    if (!caps) return true; // Agent 不可达降级
    const c = caps.find((x) => x.key === r);
    return c ? c.ok : false; // caps 已加载却无此 key → fail-closed
  };
  // selectedRunner:UI 显示值、预检、创建保存共用同一个 Runner——用户手选则用之,
  // 否则取首个能力可用的 Runner(没有则首个)。杜绝「UI 显示 systemd 却提交 pm2」。
  const selectedRunner = () => form.runner || runnersOf.find(capOk) || runnersOf[0] || "systemd";
  // 该类型在选中 Agent 上无任何可用 Runner:禁止预检/创建(否则只会在预检/部署阶段失败)。
  const noAvailableRunner = runnersOf.length > 0 && !runnersOf.some(capOk);
  // Runner 旧选择纠正:能力加载/切类型/换 Agent 后,若已手选的 form.runner 不再属于当前类型
  // 或能力不可用,清空它 → selectedRunner 自动回落首个可用 Runner(避免提交陈旧的不可用值)。
  React.useEffect(() => {
    if (!form.runner) return;
    const r = form.runner;
    const inType = (type ? DEPLOY_TYPES[type].runners : []).includes(r);
    let available = true;
    if (r !== "无进程" && r !== "软链" && r !== "nohup" && r !== "tongweb" && caps) {
      const c = caps.find((x) => x.key === r);
      available = c ? c.ok : false; // 与 capOk 一致:caps 已加载却缺 key → 不可用
    }
    if (!inType || !available) setForm((f) => ({ ...f, runner: undefined }));
  }, [caps, type, form.agentId, form.runner]);

  return (
    <Dialog open={open} onClose={onClose} width={620}
      title="新建应用"
      desc={["第 1 步 · 选择部署类型", "第 2 步 · 按 Schema 填写配置", "第 3 步 · Agent 端预检"][step]}
      foot={
        <React.Fragment>
          {step > 0 ? <Btn variant="ghost" icon="chevronL" onClick={() => setStep(step - 1)}>上一步</Btn> : <Btn variant="ghost" onClick={onClose}>取消</Btn>}
          {step === 0 ? <Btn variant="primary" disabled={!type} onClick={() => setStep(1)}>下一步</Btn> : null}
          {step === 1 ? <Btn variant="primary" disabled={!form.name || noAvailableRunner || requiredMissing()} onClick={runPrecheck}>执行预检</Btn> : null}
          {step === 2 ? <Btn variant="primary" icon="check" disabled={!checksDone || checksBlocked} onClick={create}>创建应用</Btn> : null}
        </React.Fragment>
      }>
      {step === 0 ? (
        <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 10 }}>
          {typeEntries.map(([k, t]) => (
            <button key={k} onClick={() => setType(k)} className="card" style={{
              padding: "13px 14px", cursor: "pointer", textAlign: "left", font: "inherit",
              borderColor: type === k ? "var(--primary)" : "var(--border)",
              boxShadow: type === k ? "0 0 0 3px var(--primary-soft)" : "var(--shadow-sm)",
            }}>
              <div style={{ display: "flex", alignItems: "center", gap: 8 }}>
                <TypeBadge type={k} />
                {type === k ? <Icon name="check" size={14} style={{ color: "var(--primary)", marginLeft: "auto" }} /> : null}
              </div>
              <div style={{ fontSize: 11.5, color: "var(--muted-fg)", marginTop: 7 }} className="mono">
                Runner: {t.runners.join(" / ")}
              </div>
            </button>
          ))}
        </div>
      ) : null}

      {step === 1 ? (
        <div style={{ display: "flex", flexDirection: "column", gap: 12 }}>
          <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12 }}>
            <Field label="应用名 *">
              <input className="input" placeholder="如:数据查询平台后端" value={form.name || ""} onChange={(e) => setForm({ ...form, name: e.target.value })} />
            </Field>
            <Field label="Runner" hint="按所选 Agent 真实能力清单过滤,不可用项置灰禁用">
              <Select value={selectedRunner()} onChange={(v) => setForm({ ...form, runner: v })}
                options={runnersOf.map((r) => ({ value: r, label: capOk(r) ? r : r + "(Agent 未检测到)", disabled: !capOk(r) }))} />
            </Field>
          </div>
          {noAvailableRunner ? (
            <div style={{ fontSize: 12, color: "var(--error)", display: "flex", alignItems: "center", gap: 6, background: "var(--error-soft)", borderRadius: 8, padding: "8px 12px" }}>
              <Icon name="alert" size={14} />所选 Agent 不支持该类型所需的任何 Runner,请换一台具备能力的 Agent 或安装对应运行时后再创建。
            </div>
          ) : null}
          {schema.map((f) => f.type === "switch" ? (
            <div key={f.key} style={{ display: "flex", alignItems: "center", gap: 10 }}>
              <Switch on={form[f.key] != null ? form[f.key] : f.def} onChange={(v) => setForm({ ...form, [f.key]: v })} />
              <span style={{ fontSize: 13 }}>{f.label}</span>
            </div>
          ) : (
            <Field key={f.key} label={f.label + (f.required ? " *" : "")} hint={f.key === "user" && selectedRunner() === "nohup" ? "nohup 不支持启动用户(进程继承 Agent 用户,不降权)" : f.hint}>
              <input className={"input" + (f.mono ? " mono" : "")} style={f.mono ? { fontSize: 12.5 } : undefined}
                disabled={f.key === "user" && selectedRunner() === "nohup"}
                placeholder={f.key === "user" && selectedRunner() === "nohup" ? "nohup 不支持" : f.ph}
                value={f.key === "user" && selectedRunner() === "nohup" ? "" : (form[f.key] || "")}
                onChange={(e) => setForm({ ...form, [f.key]: e.target.value })} />
            </Field>
          ))}
          {type === "java-jar" ? (
            <JavaLaunchPreview path={form.path} runner={selectedRunner()} pm2Name={form.pm2Name}
              jvm={form.jvm} appArgs={form.appArgs} status="首次部署时生效。" />
          ) : null}
          {/* 进程类通用字段:工作目录 + 健康检查(与编辑表单 ConfigTab 对齐)。 */}
          {isProcessType(type) ? (
            <Field label="工作目录" hint={type === "java-jar" ? "留空使用 JAR 所在目录。" : "留空使用 /srv/apps/<应用id>。"}>
              <input className="input mono" style={{ fontSize: 12.5 }} placeholder={type === "java-jar" ? "JAR 所在目录" : `/srv/apps/${appId()}`}
                value={form.workdir || ""} onChange={(e) => setForm({ ...form, workdir: e.target.value })} />
            </Field>
          ) : null}
          {isProcessType(type) || type === "tomcat-war" || type === "tongweb-war" ? (
            <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12 }}>
              <Field label="健康检查方式">
                <Select value={type === "tongweb-war" ? "HTTP 200" : (form.healthType || "端口探活")} onChange={(v) => setForm({ ...form, healthType: v })} options={type === "tongweb-war" ? ["HTTP 200"] : HEALTH_TYPES} />
              </Field>
              {(() => {
                const ht = type === "tongweb-war" ? "HTTP 200" : (form.healthType || "端口探活");
                if (ht === "HTTP 200") return (
                  <Field label="健康检查 URL" hint={type === "tongweb-war" ? "必须由目标应用直接返回 2xx；重定向不算通过" : "返回 2xx/3xx 即通过"}>
                    <input className="input mono" style={{ fontSize: 12.5 }} placeholder="http://127.0.0.1:8080/healthz"
                      value={form.health || ""} onChange={(e) => setForm({ ...form, health: e.target.value })} />
                  </Field>
                );
                if (ht === "端口探活") return (
                  <Field label="健康检查端口" hint="对下方「端口」做 TCP 探活,无需另填地址">
                    <input className="input mono" style={{ fontSize: 12.5 }} disabled value={form.port ? ":" + form.port : "(请先填写下方端口)"} />
                  </Field>
                );
                return (
                  <Field label="健康检查" hint="不做 HTTP/TCP 探活,仅确认进程处于托管运行态">
                    <input className="input" disabled value={ht === "无" ? "跳过探活(仅判进程存活)" : "仅判进程存活"} />
                  </Field>
                );
              })()}
            </div>
          ) : null}
          {/* 落盘路径预览:所见即所得,杜绝"文件落到没预期的地方"。 */}
          {isProcessType(type) || type === "static-nginx" || type === "tongweb-war" ? (
            <div style={{ fontSize: 11.5, color: "var(--muted-fg)", background: "var(--muted)", borderRadius: 8, padding: "8px 12px" }}>
              制品将落盘到 <span className="mono" style={{ color: "var(--fg)" }}>{binPathOf(appId())}</span>
              {(type === "python" || type === "node") ? "(由应用名与入口文件自动生成)" : ""}
            </div>
          ) : null}
          {/* 静态站点部署机制说明:相对软链原子切换 + 路径要求,避免误填真实目录被拒。 */}
          {type === "static-nginx" ? (
            <div style={{ fontSize: 11.5, color: "var(--muted-fg)", background: "var(--muted)", borderRadius: 8, padding: "8px 12px", lineHeight: 1.65 }}>
              <b style={{ color: "var(--fg)" }}>静态站点部署说明：</b>制品会解包到 <span className="mono" style={{ color: "var(--fg)" }}>&lt;目标目录&gt;-releases/&lt;时间戳&gt;/</span>，再把「目标目录」这条<b>相对软链</b>原子切换到新版本——切换瞬时生效、<b>无需 reload</b>；相对软链在 Docker 容器的路径映射下也能正确解析（宿主机与容器内都透明）。「目标目录」须是 Mooncell 托管的软链或尚不存在的新路径，<b>不能是已存在的真实目录/文件</b>（否则部署会被拒绝，以免覆盖你的数据）。nginx 的 root/alias 指向此路径即可。
            </div>
          ) : null}
          {type === "tongweb-war" ? (
            <div style={{ fontSize: 11.5, color: "var(--muted-fg)", background: "var(--muted)", borderRadius: 8, padding: "8px 12px", lineHeight: 1.65 }}>
              <b style={{ color: "var(--fg)" }}>TongWeb 部署说明：</b>Mooncell 只把 WAR 原子替换到配置的 <span className="mono" style={{ color: "var(--fg)" }}>deployment</span> 路径，<b>不会重启 TongWeb，也不会删除展开目录</b>。TongWeb 自动部署后以 HTTP 健康检查确认结果；失败自动还原旧 WAR。前端与后端请分别创建两个应用，填写不同 WAR 路径和健康地址。
            </div>
          ) : null}
          {selectedRunner() === "pm2" ? (
            <Field label="pm2 接管进程名(可选)" hint="填已有 pm2 进程名/ID → 部署自动定位该进程实际运行的制品并替换 + pm2 restart(Java 取启动参数里的 -jar 的 jar,node/python/原生取 pm_exec_path),无需手动对齐路径(上面填的目标路径在接管模式下被忽略);留空 = Mooncell 托管(deploy-<id>,写 ecosystem)">
              <input className="input mono" style={{ fontSize: 12.5 }} placeholder="如 my-app 或 0(留空=托管)"
                value={form.pm2Name || ""} onChange={(e) => setForm({ ...form, pm2Name: e.target.value })} />
            </Field>
          ) : null}
          <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12 }}>
            <Field label="端口" hint={type === "static-nginx" ? "静态站点填 nginx 对外端口,仅作记录展示,不参与预检与探活" : type === "tongweb-war" ? "可选，仅作列表记录；部署判定以完整健康检查 URL 为准" : undefined}>
              <input className="input mono" placeholder="8080" value={form.port || ""} onChange={(e) => setForm({ ...form, port: e.target.value })} />
            </Field>
            <Field label="备份保留份数" hint="固定滚动保留 10 份">
              <input className="input mono" value="10" disabled />
            </Field>
          </div>
          <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: 12 }}>
            <Field label="部署目标 Agent" hint="选择该应用部署到哪台 Agent">
              <Select value={form.agentId || "default"} onChange={(v) => setForm({ ...form, agentId: v })}
                options={agents.map((a) => ({ value: a.id, label: a.name + (a.addr ? " · " + a.addr : "") }))} />
            </Field>
            <Field label="环境分组" hint="仅用于分组/筛选与批量操作,不影响部署行为">
              <Select value={form.stage || "prod"} onChange={(v) => setForm({ ...form, stage: v })}
                options={Object.entries(STAGES).map(([k, s]) => ({ value: k, label: s.label }))} />
            </Field>
          </div>
          <div style={{ fontSize: 11.5, color: "var(--muted-fg)", background: "var(--muted)", borderRadius: 8, padding: "8px 12px" }}>
            配置由部署类型的 JSON Schema 约束,前端动态渲染、后端与 Agent 双重校验;钩子仅限白名单内置动作,不支持自由脚本。
          </div>
        </div>
      ) : null}

      {step === 2 ? (
        <div style={{ display: "flex", flexDirection: "column", gap: 8 }}>
          {checks.map((c, i) => (
            <div key={i} className="card" style={{ padding: "10px 14px", display: "flex", alignItems: "center", gap: 10 }}>
              {c.st === "pending" ? <Spinner size={14} style={{ color: "var(--muted-fg)" }} /> :
                c.st === "fail" ? <Icon name="alert" size={15} style={{ color: "var(--error)" }} /> :
                c.st === "warn" ? <Icon name="alert" size={15} style={{ color: "var(--warn)" }} /> :
                  <Icon name="check" size={15} style={{ color: "var(--success)" }} />}
              <span style={{ fontSize: 13, flex: 1 }} className="mono">{c.label}</span>
              {c.note ? <span style={{ fontSize: 11.5, color: c.st === "fail" ? "var(--error)" : "var(--warn)" }}>{c.note}</span> : null}
            </div>
          ))}
          {checksDone && checksBlocked ? <div className="fade-up" style={{ fontSize: 12.5, color: "var(--error)", display: "flex", alignItems: "center", gap: 6, marginTop: 4 }}><Icon name="alert" size={14} />预检未通过,请修正后重试(白名单/端口/运行时)</div> : null}
          {checksDone && !checksBlocked ? <div className="fade-up" style={{ fontSize: 12.5, color: "var(--success)", display: "flex", alignItems: "center", gap: 6, marginTop: 4 }}><Icon name="check" size={14} />预检通过,可以创建</div> : null}
        </div>
      ) : null}
    </Dialog>
  );
}

function AppTrash({ onBack }) {
  const store = useMC();
  const [offset, setOffset] = React.useState(0);
  const [page, setPage] = React.useState(null);
  const [revision, setRevision] = React.useState(0);
  const [error, setError] = React.useState("");
  const [restoring, setRestoring] = React.useState("");
  const [restoreTarget, setRestoreTarget] = React.useState(null);
  React.useEffect(() => {
    const request = new AbortController();
    setError("");
    setPage(null);
    appTrashPage(offset, request.signal).then((result) => {
      if (request.signal.aborted) return;
      if (offset && !result.items.length) setOffset(Math.max(0, offset - 50));
      else setPage(result);
    }).catch((err) => { if (!request.signal.aborted) setError(err.message); });
    return () => request.abort();
  }, [offset, revision]);

  const restore = async (item) => {
    const agreed = await confirmDialog({
      title: "还原应用",
      message: `将「${item.name}」的配置和部署记录恢复到应用列表。需要上线时，请重新部署或选择 Agent 上的备份。`,
      confirmText: "还原",
    });
    if (!agreed) return;
    setRestoring(item.id);
    setError("");
    try {
      await store.restoreDeletedApp(item.id);
      setRevision((v) => v + 1);
    } catch (err) {
      if (err.code === "APP_TRASH_AGENT_REQUIRED") setRestoreTarget(item);
      else setError(err.message);
    } finally {
      setRestoring("");
    }
  };

  return (
    <div className="table-page">
      <PageHead title="应用回收站" desc="查看已删除的应用配置和历史版本，按需还原到应用列表。"
        actions={<Btn onClick={onBack}>返回应用列表</Btn>} />
      {error ? <div className="card card-pad" role="alert">{error} <Btn size="sm" onClick={() => setRevision((v) => v + 1)}>刷新</Btn></div> : null}
      {page ? <>
        <div className="card table-scroll" tabIndex={0} role="region" aria-label="回收站应用表格">
          {page.items.length ? (
            <table className="table">
              <thead><tr><th>应用</th><th>类型</th><th>Runner</th><th>版本</th><th>删除时间</th><th>删除人</th><th>操作</th></tr></thead>
              <tbody>{page.items.map((item) => (
                <tr key={item.id}>
                  <td><div style={{ fontWeight: 600 }}>{item.name || item.id}</div><small className="mono">{item.id}</small></td>
                  <td><TypeBadge type={item.type} /></td>
                  <td>{item.runner || "—"}</td><td className="mono">{item.version || "—"}</td>
                  <td>{fmtTime(item.deletedAt)}</td><td>{item.deletedBy || "—"}</td>
                  <td><Btn size="sm" disabled={!!restoring} onClick={() => restore(item)}>
                    {restoring === item.id ? "正在还原…" : "还原"}
                  </Btn></td>
                </tr>
              ))}</tbody>
            </table>
          ) : <EmptyState icon="trash" title="回收站为空" />}
        </div>
        {offset || page.hasMore ? (
          <div style={{ display: "flex", justifyContent: "flex-end", gap: 8, marginTop: 14 }}>
            <Btn size="sm" disabled={!offset || !!restoring} onClick={() => setOffset(Math.max(0, offset - 50))}>上一页</Btn>
            <Btn size="sm" disabled={!page.hasMore || !!restoring} onClick={() => setOffset(offset + 50)}>下一页</Btn>
          </div>
        ) : null}
      </> : !error ? <Spinner /> : null}
      {restoreTarget ? <AppAgentRecoveryDialog name={restoreTarget.name}
        onClose={() => setRestoreTarget(null)}
        onSubmit={async (agentId) => {
          await store.restoreDeletedApp(restoreTarget.id, agentId);
          setRestoreTarget(null);
          setRevision((v) => v + 1);
        }} /> : null}
    </div>
  );
}

function AppAgentCell({ app }) {
  const id = app.agentId || "default";
  const name = app.agentName || (id === "default" ? "本机 Agent" : id);
  return <td><span className="app-agent-name" title={name === id ? id : `${name} · ${id}`}>{name}</span></td>;
}

const tagsOf = (app) => Array.isArray(app.tags) ? app.tags : [];

function AppRowTags({ app, onEdit }) {
  const tags = tagsOf(app);
  if (!tags.length && !onEdit) return null;
  return (
    <div className="app-row-tags">
      {tags.slice(0, 2).map((tag) => (
        <Badge key={tag}><span className="app-tag-text" title={tag}>{tag}</span></Badge>
      ))}
      {tags.length > 2 ? <span className="badge" title={tags.slice(2).join("、")}>+{tags.length - 2}</span> : null}
      {onEdit ? (
        <Btn size="sm" variant="ghost" icon="tag" title="管理标签" aria-label={`管理 ${app.name} 的标签`}
          onClick={(event) => { event.stopPropagation(); onEdit(app); }} />
      ) : null}
    </div>
  );
}

function AppsPage() {
  const store = useMC();
  const { apps } = store;
  const [q, setQ] = React.useState("");
  const [typeF, setTypeF] = React.useState("all");
  const [stageF, setStageF] = React.useState("all");
  const [tagF, setTagF] = React.useState(null);
  const [tagApp, setTagApp] = React.useState(null);
  const [sel, setSel] = React.useState(() => new Set());
  const [busy, setBusy] = React.useState(false);
  const [creating, setCreating] = React.useState(false);
  const [deployApp, setDeployApp] = React.useState(null);
  const [viewTrash, setViewTrash] = React.useState(false);
  const [lockOptions, setLockOptions] = React.useState(null);
  const canWrite = store.can("write");
  const canManage = store.can("manage");
  const tableRef = React.useRef(null);
  const tags = React.useMemo(() => [...new Set(apps.flatMap(tagsOf))]
    .sort((a, b) => a.localeCompare(b, "zh-CN")), [apps]);
  const activeTag = tags.includes(tagF) ? tagF : null;
  React.useEffect(() => {
    if (tagF && !activeTag) setTagF(null);
  }, [tagF, activeTag]);

  const list = apps.filter((a) =>
    (typeF === "all" || a.type === typeF) &&
    (stageF === "all" || stageOf(a) === stageF) &&
    (!activeTag || tagsOf(a).includes(activeTag)) &&
    (!q.trim() || a.name.includes(q) || a.id.includes(q.toLowerCase()))
  );
  // 批量启停仅对进程类应用(systemd/pm2/nohup 有真机 lifecycle);static/tomcat/tongweb 不可批量启停。
  const selectable = list.filter((a) => isProcessType(a.type));
  const selApps = apps.filter((a) => sel.has(a.id));
  const allSelected = selectable.length > 0 && selectable.every((a) => sel.has(a.id));
  const toggleSel = (id) => setSel((s) => { const n = new Set(s); n.has(id) ? n.delete(id) : n.add(id); return n; });
  const toggleAll = () => setSel((s) => {
    const n = new Set(s);
    if (allSelected) selectable.forEach((a) => n.delete(a.id));
    else selectable.forEach((a) => n.add(a.id));
    return n;
  });
  const clearSel = () => setSel(new Set());
  const toggleTagFilter = (tag) => {
    setTagF(activeTag === tag ? null : tag);
    clearSel();
    if (tableRef.current) tableRef.current.scrollTop = 0;
  };
  const editTags = async (app) => {
    if (await store.ensureAppUnlocked(app, "编辑标签")) setTagApp(app);
  };

  const [deleteTarget, setDeleteTarget] = React.useState(null);

  const onLock = async (a) => {
    if (a.operationLocked) {
      if (await store.ensureAppUnlocked(a)) {
        if (a.operationUnlocked) setLockOptions(a);
        else toast(`「${a.name}」本次登录已解锁`, { icon: "lockOpen" });
      }
      return;
    }
    if (await confirmDialog({
      title: "锁定应用",
      message: `是否使用 Agent 连接密钥锁定「${a.name}」？部署、还原、启停、暂停日志跟随和修改配置前需要解锁。解锁在本次登录期间有效。删除时单独验证密钥。`,
      confirmText: "确认锁定", icon: "lock",
    })) await store.lockApp(a);
  };

  const bulkLifecycle = async (on) => {
    const targets = selApps.filter((a) => isProcessType(a.type));
    if (!targets.length) return;
    const verb = on ? "启动" : "停止";
    const ok = await confirmDialog({
      title: `批量${verb}`,
      message: `确认${verb}选中的 ${targets.length} 个应用?将逐个经各自 Agent 执行真机${verb}。`,
      confirmText: verb,
    });
    if (!ok) return;
    setBusy(true);
    await store.bulkToggle(targets, on);
    setBusy(false);
    clearSel();
  };
  const counts = {
    running: apps.filter((a) => a.status === "running" || a.status === "static").length,
    failed: apps.filter((a) => a.status === "failed").length,
    stopped: apps.filter((a) => a.status === "stopped").length,
  };

  if (viewTrash && store.can("manage")) return <AppTrash onBack={() => setViewTrash(false)} />;

  return (
    <div className="table-page">
      <PageHead title="应用 Applications" desc={`${apps.length} 个应用 · ${counts.running} 运行 / ${counts.failed} 异常 / ${counts.stopped} 停止`}
        actions={store.can("manage") ? <>
          <Btn icon="trash" onClick={() => { clearSel(); setViewTrash(true); }}>回收站</Btn>
          <Btn variant="primary" icon="plus" onClick={() => setCreating(true)}>新建应用</Btn>
        </> : null} />

      <div style={{ display: "flex", flexWrap: "wrap", gap: 10, marginBottom: 14 }}>
        <div style={{ position: "relative", width: 280, maxWidth: "100%" }}>
          <Icon name="search" size={14} style={{ position: "absolute", left: 10, top: 10, color: "var(--muted-fg)" }} />
          <input className="input" style={{ paddingLeft: 32 }} placeholder="搜索应用名 / ID …" value={q} onChange={(e) => setQ(e.target.value)} />
        </div>
        <div style={{ width: 180 }}>
          <Select value={typeF} onChange={setTypeF}
            options={[{ value: "all", label: "全部类型" }, ...Object.entries(DEPLOY_TYPES).map(([k, t]) => ({ value: k, label: t.label }))]} />
        </div>
        <div style={{ width: 140 }}>
          <Select value={stageF} onChange={setStageF}
            options={[{ value: "all", label: "全部环境" }, ...Object.entries(STAGES).map(([k, s]) => ({ value: k, label: s.label }))]} />
        </div>
        {tags.length > 0 ? (
          <div className="app-tag-filters" role="group" aria-label="按标签筛选">
            {tags.map((tag) => (
              <Btn key={tag} size="sm" variant={activeTag === tag ? "primary" : "outline"}
                aria-pressed={activeTag === tag} title={tag} onClick={() => toggleTagFilter(tag)}>
                <span className="app-tag-text">{tag}</span>
              </Btn>
            ))}
          </div>
        ) : null}
      </div>

      {canWrite && selApps.length > 0 ? (
        <div className="card" style={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: 10, padding: "10px 14px", marginBottom: 14 }}>
          <span style={{ fontSize: 13, fontWeight: 600 }}>已选 {selApps.length} 个</span>
          <Btn size="sm" icon="play" disabled={busy} onClick={() => bulkLifecycle(true)}>批量启动</Btn>
          <Btn size="sm" icon="stop" disabled={busy} onClick={() => bulkLifecycle(false)}>批量停止</Btn>
          {busy ? <Spinner size={14} /> : null}
          <Btn size="sm" variant="ghost" onClick={clearSel} style={{ marginLeft: "auto" }}>清除选择</Btn>
        </div>
      ) : null}

      <div ref={tableRef} className="card table-scroll" tabIndex={0} role="region" aria-label="应用表格">
        <table className="table app-list-table">
          <thead><tr>
            {canWrite ? <th style={{ width: 34 }}><Checkbox checked={allSelected} onChange={toggleAll}
              disabled={selectable.length === 0} ariaLabel="全选可启停应用" /></th> : null}
            <th>应用</th><th>部署 Agent</th><th>类型</th><th>Runner</th><th>状态</th><th>版本</th><th>端口</th><th>最近部署</th><th style={{ width: 188 }}></th>
          </tr></thead>
          <tbody>
            {list.map((a) => (
              <tr key={a.id} className="app-row" onClick={() => store.nav("app-detail", { appId: a.id })}>
                {canWrite ? <td onClick={(e) => e.stopPropagation()}>
                  {isProcessType(a.type) ? <Checkbox checked={sel.has(a.id)} onChange={() => toggleSel(a.id)}
                    ariaLabel={`选择 ${a.name}`} /> : null}
                </td> : null}
                <td>
                  <div className="app-name-cell">
                    <div className="app-name-info">
                      <div style={{ display: "flex", alignItems: "center", flexWrap: "wrap", gap: 7 }}>
                        <span style={{ fontWeight: 600 }}>{a.name}</span>
                        <Badge tone={STAGES[stageOf(a)].tone}>{STAGES[stageOf(a)].label}</Badge>
                        {isProcessType(a.type) && a.status === "running" && a.lastCheckActive && a.lastCheck ? <>
                          {a.mem && a.mem !== "—" ? <span title={`常驻内存 RSS · 采样于 ${fmtTime(a.lastCheck)}`}>
                            <Badge>内存 <span className="mono">{a.mem}</span></Badge>
                          </span> : null}
                          {a.cpuHost && a.cpuHost !== "—" ? <span title={`进程平均占整机 CPU · 采样于 ${fmtTime(a.lastCheck)}`}>
                            <Badge>CPU <span className="mono">{a.cpuHost}</span></Badge>
                          </span> : null}
                        </> : null}
                      </div>
                      <div className="mono" style={{ fontSize: 11, color: "var(--muted-fg)", marginTop: 1 }}>{a.path?.split(" ")[0]}</div>
                    </div>
                    <AppRowTags app={a} onEdit={canManage ? editTags : null} />
                  </div>
                </td>
                <AppAgentCell app={a} />
                <td><TypeBadge type={a.type} /></td>
                <td><span className="code-chip">{a.runner}</span></td>
                <td><StatusBadge status={a.status} /></td>
                <td><span className="mono" style={{ fontSize: 12 }}>{a.version}</span></td>
                <td><span className="mono" style={{ fontSize: 12, color: "var(--fg-secondary)" }}>{a.port ? ":" + a.port : "—"}</span></td>
                <td><span style={{ fontSize: 12.5, color: "var(--muted-fg)" }}>{a.lastDeploy ? timeAgo(a.lastDeploy) : "从未部署"}</span></td>
                <td onClick={(e) => e.stopPropagation()}>
                  <div style={{ display: "flex", gap: 6, justifyContent: "flex-end" }}>
                    {store.can("write") ? <Btn size="sm" icon="upload" onClick={async () => { if (await store.ensureAppUnlocked(a, "部署")) setDeployApp(a); }}>部署</Btn> : null}
                    {store.can("manage") ? <Btn variant="ghost" size="sm" icon="trash" title="删除应用" onClick={() => setDeleteTarget(a)}></Btn> : null}
                    {store.can("manage") || a.operationLocked ? (
                      <Btn variant="ghost" size="sm" icon={a.operationLocked && !a.operationUnlocked ? "lock" : "lockOpen"}
                        style={a.operationUnlocked ? { color: "var(--success)" } : a.operationLocked ? { color: "var(--warn)" } : undefined}
                        title={a.operationUnlocked ? "管理应用锁" : a.operationLocked ? "解锁应用" : "锁定应用"}
                        aria-label={a.operationUnlocked ? "管理应用锁" : a.operationLocked ? "解锁应用" : "锁定应用"}
                        onClick={() => onLock(a)} />
                    ) : null}
                    <Btn variant="ghost" size="sm" icon="chevronR" onClick={() => store.nav("app-detail", { appId: a.id })}></Btn>
                  </div>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        {list.length === 0 ? <EmptyState icon="search" title="没有匹配的应用" desc="换个关键字或清空筛选条件试试" /> : null}
      </div>

      <CreateAppDialog open={creating} onClose={() => setCreating(false)} />
      <DeployDialog app={deployApp} open={!!deployApp} onClose={() => setDeployApp(null)} />
      {tagApp ? <AppTagsDialog app={tagApp} onClose={() => setTagApp(null)}
        onSave={(labels) => store.updateAppTags(tagApp.id, labels)} /> : null}
      {deleteTarget ? <AppUnlockDialog app={deleteTarget} onDone={() => setDeleteTarget(null)}
        onDelete={(key) => store.deleteApp(deleteTarget, key)}
        deleteMessage={deleteTarget.type === "tomcat-war" || deleteTarget.type === "tongweb-war"
          ? `将「${deleteTarget.name}」移入回收站，共享容器及在役 WAR 会保留。`
          : `将「${deleteTarget.name}」下线并移入回收站，可从回收站恢复配置和部署记录。`} /> : null}
      {lockOptions ? <Dialog open title={`应用锁 · ${lockOptions.name}`}
        desc="本次登录已解锁。重新锁定只影响当前会话。"
        width={465} onClose={() => setLockOptions(null)}
        foot={<>
          <Btn variant="ghost" onClick={() => setLockOptions(null)}>关闭</Btn>
          {store.can("manage") ? <Btn onClick={async () => {
            setLockOptions(null);
            if (await confirmDialog({ title: "取消应用锁定", message: "确认关闭此应用的密钥保护？", confirmText: "取消锁定" })) {
              await store.changeAppLock(lockOptions, true);
            }
          }}>取消锁定</Btn> : null}
          <Btn variant="primary" icon="lock" onClick={async () => {
            if (await store.changeAppLock(lockOptions, false)) setLockOptions(null);
          }}>重新锁定</Btn>
        </>} /> : null}
    </div>
  );
}

export { AppsPage, CreateAppDialog, APP_SCHEMAS };
