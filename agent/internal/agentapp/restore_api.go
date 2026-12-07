package agentapp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// RestoreRequest 是还原请求体。Agent 无状态:Console 下发全量应用配置 + 要还原到的备份目录名。
// 还原即「用某个历史备份制品重跑部署流水线」——还原前自动备份当前版本,失败自动回滚,无需另写一套逻辑。
type RestoreRequest struct {
	Config DeployConfig `json:"config"`
	Backup string       `json:"backup"` // 备份时间戳目录名(BackupDir/<id>/<backup>/)
}

// BackupInfo 是一条备份的元信息,供 Console 列出可还原版本与展示。
type BackupInfo struct {
	Dir     string `json:"dir"`     // 时间戳目录名(即还原时回传的 backup 标识)
	Version string `json:"version"` // 备份时记录的版本
	Sha256  string `json:"sha256"`
	Time    int64  `json:"time"` // UnixMilli
	Size    int64  `json:"size"` // 备份制品字节数
}

// backupArtifact 定位并校验备份制品路径:backup 必须是单层目录名(防路径穿越),
// 且 BackupDir/<id>/<backup>/app 须真实存在。返回制品文件绝对路径。
func (a *agent) backupArtifact(id, backup string) (string, error) {
	if backup == "" || backup == "." || backup != filepath.Base(backup) || strings.Contains(backup, "..") {
		return "", fmt.Errorf("非法备份名: %q", backup)
	}
	dir := filepath.Join(a.cfg.Paths.BackupDir, id, backup)
	// 单文件备份为 app,多文件备份为 app.tar.gz;还原时按内容(魔数)自动判断解包与否。
	for _, name := range []string{"app", "app.tar.gz"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("备份制品不存在: %s", dir)
}

// backupMeta 读取备份目录 meta.json,返回记录的权威版本与 sha256(缺失/损坏返回空串)。
// backup 由 prepareRestore 校验为单层目录名,无路径穿越面。
func (a *agent) backupMeta(id, backup string) (version, sha256hex string) {
	mb, err := os.ReadFile(filepath.Join(a.cfg.Paths.BackupDir, id, backup, "meta.json"))
	if err != nil {
		return "", "" // 老备份可能无 meta:回退客户端 version(保持旧行为),不阻断还原
	}
	var m struct {
		Version string `json:"version"`
		Sha256  string `json:"sha256"`
	}
	json.Unmarshal(mb, &m)
	return m.Version, m.Sha256
}

// resolveBackupVersion 据备份 meta 解析还原应写入的权威版本,并对单文件备份校验制品完整性。
//   - authVer:meta.version 存在即以其为准(被备份时的真实版本),否则回退 clientVersion(老备份无 meta)。
//   - checked:是否实际比对了 sha256(仅单文件 app 备份;多文件 app.tar.gz 的 meta.sha256 记的是
//     内部入口文件 sha、与 tar 不同,无可比真值,跳过)。
//   - err:sha256 不一致(备份损坏/被篡改)——调用方须据此拒绝还原,不拿坏字节重跑流水线。
func (a *agent) resolveBackupVersion(id, backup, artifact, clientVersion string) (authVer string, checked bool, err error) {
	metaVer, metaSha := a.backupMeta(id, backup)
	authVer = clientVersion
	if metaVer != "" {
		authVer = metaVer
	}
	if metaSha != "" && filepath.Base(artifact) == "app" {
		if got := sha256File(artifact); got != metaSha {
			return authVer, false, fmt.Errorf("备份制品 sha256 与元数据不符,拒绝还原(meta=%s got=%s)", metaSha, got)
		}
		checked = true
	}
	return authVer, checked, nil
}

// prepareRestore 解析还原请求并做安全校验;失败已写好响应,ok=false。返回 cfg 与备份标识(进程类=备份目录名、static=release 时间戳)。
func (a *agent) prepareRestore(w http.ResponseWriter, r *http.Request) (DeployConfig, string, bool) {
	var zero DeployConfig
	id := r.PathValue("id")
	var req RestoreRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体解析失败"})
		return zero, "", false
	}
	cfg := req.Config
	cfg.ID = id // 以路径为准
	if msg, ok := validIDAndRelease(cfg.ID, cfg.ReleaseID); !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return zero, "", false
	}
	if !withinRoots(cfg.BinPath, a.cfg.Paths.DeployRoots) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "制品路径不在白名单内: " + cfg.BinPath})
		return zero, "", false
	}
	if b := req.Backup; b == "" || b == "." || b != filepath.Base(b) || strings.Contains(b, "..") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "非法备份名"})
		return zero, "", false
	}
	return cfg, req.Backup, true
}

// runRestore 按类型还原:static-nginx 切换软链到历史 release;进程类用备份制品重跑流水线。
func (a *agent) runRestore(cfg DeployConfig, backup string, emit func(Step)) DeployResult {
	if emit == nil {
		emit = func(Step) {}
	}
	if cfg.Type == "static-nginx" {
		// static 还原也走 releaseId 幂等(防重复切软链/reload);runIdempotent 内部已加同应用串行锁。
		// 恢复源(releaseTS=backup)纳入指纹:同 releaseId 还原到不同 release 不会被误判为已成功跳过。
		return a.runIdempotent("restore", cfg, "src="+backup, emit, func(e func(Step)) DeployResult { return a.restoreStatic(cfg, backup, e) })
	}
	// 在同应用串行锁内完成备份查找、完整性校验与拷贝到临时文件，防止并发部署的 rotateBackups 清掉还原源。
	var tmp string
	return a.runIdempotentPrepared("restore", cfg, "src="+backup, emit,
		func(cur DeployConfig) (DeployConfig, func(), []Step, error) {
			var prepSteps []Step
			addPrep := func(name string, ok bool, logs ...string) {
				s := Step{Name: name, OK: ok, Logs: logs}
				prepSteps = append(prepSteps, s)
				emit(s)
			}
			artifact, err := a.backupArtifact(cur.ID, backup)
			if err != nil {
				addPrep("校验备份", false, err.Error())
				return cur, nil, prepSteps, err
			}
			// 权威版本/完整性以备份 meta 为准:防止「还原旧字节却把 .ver/UI/发布记录写成客户端提交的任意新版本」。
			authVer, sha256checked, integErr := a.resolveBackupVersion(cur.ID, backup, artifact, cur.Version)
			if integErr != nil {
				cur.Version = authVer
				addPrep("校验备份完整性", false, integErr.Error())
				return cur, nil, prepSteps, integErr
			}
			if authVer != cur.Version {
				addPrep("版本校准", true, "客户端请求版本 "+cur.Version+",以备份记录 "+authVer+" 为准")
			}
			if sha256checked {
				addPrep("校验备份完整性", true, "sha256 一致")
			}
			cur.Version = authVer // 权威:后续 .ver 旁车、DeployResult.Version、Console 发布记录均据此
			// 拷到临时文件:流水线 backupCurrent 滚动清理可能删掉还原源,拷出来即免疫。
			tpath, cleanup, err := copyToTemp(artifact)
			if err != nil {
				addPrep("准备还原源", false, err.Error())
				return cur, nil, prepSteps, err
			}
			tmp = tpath
			return cur, cleanup, prepSteps, nil
		},
		func(cur DeployConfig, e func(Step)) DeployResult { return a.runDeploy(cur, tmp, e) },
	)
}

// restoreStatic 把静态站点软链切回指定历史 release(<BinPath>-releases/<ts>/),失败回滚软链。
func (a *agent) restoreStatic(cfg DeployConfig, releaseTS string, emit func(Step)) DeployResult {
	res := DeployResult{Version: cfg.Version}
	add := func(name string, ok bool, logs ...string) {
		s := Step{Name: name, OK: ok, Logs: logs}
		res.Steps = append(res.Steps, s)
		emit(s)
	}
	if a.staticBinPathIsDeployRoot(cfg.BinPath) {
		add("校验目标", false, "static-nginx BinPath 不能等于 deploy_root: "+cfg.BinPath)
		res.Result = "failed"
		return res
	}
	releaseDir := filepath.Join(cfg.BinPath+"-releases", releaseTS)
	if !fileExists(releaseDir) {
		add("校验 release", false, "历史 release 不存在: "+releaseDir)
		res.Result = "failed"
		return res
	}
	add("校验 release", true, releaseDir)

	prevTarget, _ := os.Readlink(cfg.BinPath)
	prevTarget = resolveSymlinkTarget(cfg.BinPath, prevTarget) // 相对软链→绝对,供回滚 switchSymlink 使用
	add("记录当前指向", true, "当前 → "+prevTarget)

	if err := switchSymlink(releaseDir, cfg.BinPath); err != nil {
		add("切换软链", false, err.Error())
		res.Result = "failed"
		return res
	}
	add("切换软链", true, cfg.BinPath+" → "+releaseDir)
	// reload 失败即视为还原失败,触发回滚——不再丢弃错误、不再无条件标成功。
	reloadOK := true
	if ran, log, err := runReload(cfg.ReloadCmd, cfg.ReloadArg); ran {
		reloadOK = err == nil
		add("reload", reloadOK, log)
	}

	var hlog []string
	if reloadOK && healthCheck(cfg.Health, stepOutput(&hlog, "健康检查", emit)) {
		add("健康检查", true, hlog...)
		res.Result = "success"
		return res
	}
	if !reloadOK {
		hlog = append(hlog, "reload 失败,跳过健康检查直接回滚")
	}
	add("健康检查", false, hlog...)
	// 回滚:切回原 release
	if prevTarget == "" {
		add("回滚", false, "无原 release 指向可回滚")
		res.Result = "failed"
		return res
	}
	// 切回失败必须如实反映——否则切回没成功却因 reload/health 没报错被误记为已回滚。
	swErr := switchSymlink(prevTarget, cfg.BinPath)
	rlogs := []string{"切回 " + prevTarget}
	if swErr != nil {
		rlogs = append(rlogs, "切回失败: "+swErr.Error())
		add("回滚 · 软链", false, rlogs...)
		res.Result = "failed"
		return res
	}
	_, rloadLog, rerr := runReload(cfg.ReloadCmd, cfg.ReloadArg)
	if rloadLog != "" {
		rlogs = append(rlogs, rloadLog)
	}
	var rh []string
	ok := rerr == nil && healthCheck(cfg.Health, stepOutput(&rh, "回滚 · 软链", emit))
	add("回滚 · 软链", ok, append(rlogs, rh...)...)
	if ok {
		res.Result = "rolledback"
	} else {
		res.Result = "failed"
	}
	return res
}

// restore 处理 POST /api/apps/{id}/restore(同步)。
func (a *agent) restore(w http.ResponseWriter, r *http.Request) {
	cfg, backup, ok := a.prepareRestore(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, a.runRestore(cfg, backup, nil))
}

// restoreStream 处理 POST /api/apps/{id}/restore/stream(SSE)。
func (a *agent) restoreStream(w http.ResponseWriter, r *http.Request) {
	cfg, backup, ok := a.prepareRestore(w, r)
	if !ok {
		return
	}
	runSSE(w, func(emit func(Step)) DeployResult { return a.runRestore(cfg, backup, emit) })
}

// releaseStatus 处理 GET /api/apps/{id}/release?op=deploy|restore&releaseId= :
// 返回该 (op,app,releaseId) 的权威幂等记录(仅成功才记录)。Console 在 SSE 断流时据此对账,
// 避免把 Agent 实际已完成的部署/还原误记为失败、并漏记幂等导致重试重复执行。
func (a *agent) releaseStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !requireValidID(w, id) {
		return
	}
	op := r.URL.Query().Get("op")
	if op != "deploy" && op != "restore" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "op 仅支持 deploy|restore"})
		return
	}
	rid := r.URL.Query().Get("releaseId")
	if rid == "" || !validName(rid) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "非法 releaseId"})
		return
	}
	if res, _, ok := a.releaseDone(op, id, rid); ok {
		writeJSON(w, http.StatusOK, map[string]any{"recorded": true, "result": res.Result, "version": res.Version})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recorded": false})
}

// listReleases 处理 GET /api/apps/{id}/releases?binPath= :列出静态站点历史 release(<binPath>-releases/,新→旧)。
// binPath 经白名单校验;复用 BackupInfo 形态,Dir 为 release 时间戳(还原时回传)。
func (a *agent) listReleases(w http.ResponseWriter, r *http.Request) {
	binPath := r.URL.Query().Get("binPath")
	if !withinRoots(binPath, a.cfg.Paths.DeployRoots) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "路径不在白名单内"})
		return
	}
	if a.staticBinPathIsDeployRoot(binPath) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "static-nginx BinPath 不能等于 deploy_root"})
		return
	}
	entries, err := os.ReadDir(binPath + "-releases")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"backups": []BackupInfo{}})
		return
	}
	cur, _ := os.Readlink(binPath) // 当前指向的 release(标注用)
	list := []BackupInfo{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		bi := BackupInfo{Dir: e.Name()}
		if t, perr := time.Parse("20060102_150405.000000000", e.Name()); perr == nil {
			bi.Time = t.UnixMilli()
		}
		if filepath.Base(cur) == e.Name() {
			bi.Version = "当前"
		}
		list = append(list, bi)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Dir > list[j].Dir })
	writeJSON(w, http.StatusOK, map[string]any{"backups": list})
}

// listBackups 处理 GET /api/apps/{id}/backups:列出该应用 BackupDir 下的真实备份(新→旧)。
// 备份目录不存在(尚未部署过)返回空列表,而非错误。
func (a *agent) listBackups(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !requireValidID(w, id) {
		return
	}
	dir := filepath.Join(a.cfg.Paths.BackupDir, id)
	entries, err := os.ReadDir(dir)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"backups": []BackupInfo{}})
		return
	}
	list := []BackupInfo{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		bi := BackupInfo{Dir: e.Name()}
		for _, name := range []string{"app", "app.tar.gz"} { // 单文件 / 多文件备份
			if fi, err := os.Stat(filepath.Join(dir, e.Name(), name)); err == nil {
				bi.Size = fi.Size()
				break
			}
		}
		if mb, err := os.ReadFile(filepath.Join(dir, e.Name(), "meta.json")); err == nil {
			var m struct {
				Version string `json:"version"`
				Sha256  string `json:"sha256"`
				Time    int64  `json:"time"`
			}
			json.Unmarshal(mb, &m)
			bi.Version, bi.Sha256, bi.Time = m.Version, m.Sha256, m.Time
		}
		list = append(list, bi)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Dir > list[j].Dir }) // 时间戳命名,字典序倒排即新→旧
	writeJSON(w, http.StatusOK, map[string]any{"backups": list})
}
