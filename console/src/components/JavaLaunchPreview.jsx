import React from 'react';
import { Field } from './primitives.jsx';

export function JavaLaunchPreview({ path, runner, pm2Name, jvm, appArgs, status }) {
  if (runner === "pm2" && pm2Name?.trim()) {
    return <Field label="启动命令预览" hint="PM2 接管模式沿用已有进程的启动配置。" />;
  }
  const jarPath = path?.trim().split(/\s+/)[0] || "<JAR 路径>";
  const jar = /^[\w./-]+$/.test(jarPath) ? jarPath : "'" + jarPath.replace(/'/g, "'\\''") + "'";
  const command = [runner === "nohup" ? "nohup java" : "java", jvm?.trim(), "-jar", jar, appArgs?.trim()]
    .filter(Boolean).join(" ");
  return (
    <Field label="启动命令预览" hint={status}>
      <div className="input mono" style={{ height: "auto", minHeight: 34, padding: "8px 10px", overflowWrap: "anywhere" }}>
        {command}
      </div>
    </Field>
  );
}
