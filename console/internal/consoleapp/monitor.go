package consoleapp

import (
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"
)

// 部署后持续健康巡检 + Agent 资源指标留存。Console 单后台 goroutine 周期性:
//  1. 采各 Agent 资源水位落 metrics 表(供总览画真实历史曲线),并按窗口裁剪;
//  2. 对进程类应用经其 Agent 查真机运行态,把权威 status/pid 写回应用实体,
//     发生掉线/恢复迁移时记审计(本平台面向内网离线,不外发通知)。
//
// 巡检不与「服务端权威写」模型打架:在飞操作(部署/还原/启停/下线)的应用经 busy 集跳过;
// Agent 不可达时绝不臆造 failed(掉线判定只在拿到确定 not-active 响应时成立);
// 只做保守迁移:running→failed(掉线)/ failed|stopped→running(恢复),手动 stopped 不被翻动。

// monitorRunners 是「有真机运行态可查」的进程 runner;static-nginx(软链)/tomcat 不在内。
var monitorRunners = map[string]bool{"systemd": true, "pm2": true, "nohup": true}

// markBusy/unmarkBusy/isBusy:在飞操作引用计数,健康巡检据此跳过,避免把部署/重启中的应用误判掉线。
// incBusyLocked 在持有 busyMu 时推进 busy 计数与操作代际。调用方必须已加锁。
func (a *api) incBusyLocked(id string) {
	a.busy[id]++
	if a.appEpoch == nil { // 惰性初始化:裸 &api{}(测试)也安全
		a.appEpoch = map[string]uint64{}
	}
	a.appEpoch[id]++ // 操作开始即推进代际:巡检若在此之前派发,其回写将因代际不符被丢弃
}

func (a *api) markBusy(id string) {
	a.busyMu.Lock()
	a.incBusyLocked(id)
	a.busyMu.Unlock()
}

// tryBeginOp 是状态变更操作(部署/还原/启停/下线)的统一入口:自更新 draining 时拒绝新操作、
// 否则占用 busy 额度并推进代际。与 beginDrain 在同一把 busyMu 下互斥,杜绝"自更新门禁检查通过后
// 新操作又进来、最终被 self-exec 重启打断"的竞态。返回 false 表示正在自更新,应回 409。
func (a *api) tryBeginOp(id string) bool {
	return a.beginAppOp(id, false)
}

func (a *api) beginAppOp(id string, exclusive bool) bool {
	a.busyMu.Lock()
	defer a.busyMu.Unlock()
	if a.draining || a.exclusiveAppOps[id] || (exclusive && a.busy[id] != 0) {
		return false
	}
	a.incBusyLocked(id)
	if exclusive {
		if a.exclusiveAppOps == nil {
			a.exclusiveAppOps = make(map[string]bool)
		}
		a.exclusiveAppOps[id] = true
	}
	return true
}

// beginDrain 进入自更新 draining 态:此后 tryBeginOp 拒绝新操作。已在 draining 返回 false。
func (a *api) beginDrain() bool {
	a.busyMu.Lock()
	defer a.busyMu.Unlock()
	if a.draining {
		return false
	}
	a.draining = true
	return true
}

// endDrain 退出 draining 态(自更新失败/未重启时恢复接受操作)。
func (a *api) endDrain() {
	a.busyMu.Lock()
	a.draining = false
	a.busyMu.Unlock()
}

func (a *api) isDraining() bool {
	a.busyMu.Lock()
	defer a.busyMu.Unlock()
	return a.draining
}

// waitDrained 在超时内等待在飞操作清零。draining 已置时新操作进不来,故 busy 只减不增,必然收敛。
func (a *api) waitDrained(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if !a.anyBusy() {
			return true
		}
		if !time.Now().Before(deadline) {
			return !a.anyBusy()
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// appEpochOf 读取某 app 当前操作代际。巡检派发时捕获、回写前比对:不等即期间有操作介入,丢弃陈旧回写。
func (a *api) appEpochOf(id string) uint64 {
	a.busyMu.Lock()
	defer a.busyMu.Unlock()
	return a.appEpoch[id]
}

func (a *api) unmarkBusy(id string) {
	a.busyMu.Lock()
	if a.busy[id] <= 1 {
		delete(a.busy, id)
		delete(a.exclusiveAppOps, id)
	} else {
		a.busy[id]--
	}
	a.busyMu.Unlock()
}

// lockAppEntity 取某 app 实体的写锁,串行化其"读实体—改字段—写回"。部署结果/启停/巡检/配置四条链路
// 并发读改写同一 JSON 文档时,最后写入者会用旧快照覆盖先前更新(丢 version/status/pid 或刚存的配置)。
// Console 单实例,进程内锁即足够(与 busy 计数同约束)。返回解锁函数,调用方 defer 执行。
func (a *api) lockAppEntity(id string) func() {
	a.appMuMu.Lock()
	if a.appMu == nil { // 惰性初始化:裸 &api{}(测试/未走构造器)也安全,不 panic
		a.appMu = map[string]*sync.Mutex{}
	}
	mu, ok := a.appMu[id]
	if !ok {
		mu = &sync.Mutex{}
		a.appMu[id] = mu
	}
	a.appMuMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (a *api) isBusy(id string) bool {
	a.busyMu.Lock()
	defer a.busyMu.Unlock()
	return a.busy[id] > 0
}

// anyBusy 判定是否有任意应用处于在飞操作(部署/还原/启停/下线)。供自更新门禁使用:
// self-exec 重启会丢内存状态,在飞操作期间重启会留下半完成部署/孤儿临时文件。
func (a *api) anyBusy() bool {
	a.busyMu.Lock()
	defer a.busyMu.Unlock()
	for _, n := range a.busy {
		if n > 0 {
			return true
		}
	}
	return false
}

// hasActiveUploads 判定是否有活跃分块上传会话。供自更新门禁使用:
// self-exec 重启会丢内存里的 uploads map,活跃上传的临时文件成孤儿、续传 404。
func (a *api) hasActiveUploads() bool {
	a.uploadsMu.Lock()
	defer a.uploadsMu.Unlock()
	return len(a.uploads) > 0
}

// runMonitor 启动巡检循环(阻塞,应在独立 goroutine 调用)。intervalSec<=0 关闭巡检。
func (a *api) runMonitor(intervalSec, keepHours int) {
	if intervalSec <= 0 {
		log.Printf("[monitor] 健康巡检已关闭(monitor.interval_seconds<=0)")
		return
	}
	if keepHours <= 0 {
		keepHours = 24
	}
	interval := time.Duration(intervalSec) * time.Second
	log.Printf("[monitor] 健康巡检启动:周期 %ds,指标保留 %dh", intervalSec, keepHours)
	for {
		a.monitorTick(keepHours)
		time.Sleep(interval)
	}
}

// monitorTick 单轮:采指标 + 巡检应用健康 + 裁剪过期指标。
func (a *api) monitorTick(keepHours int) {
	a.sampleMetrics()
	a.checkAppsHealth()
	a.store.trimMetrics(time.Now().UnixMilli() - int64(keepHours)*3600*1000)
}

// monitorAgentIDs 返回需采集/路由的 Agent id 列表:内置 default + 已注册远端。
func (a *api) monitorAgentIDs() []string {
	ids := []string{"default"}
	if rows, err := a.store.listAgents(); err == nil {
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// sampleMetrics 对每台 Agent 并发采一次资源水位落库;不可达则跳过(不写 0 值污染曲线)。
// HTTP 慢调用(5s 超时)并发,落库在主 goroutine 串行(SQLite 单连接,避免连接争用)。
func (a *api) sampleMetrics() {
	now := time.Now().UnixMilli()
	type job struct {
		id string
		cl *agentClient
	}
	var jobs []job
	for _, id := range a.monitorAgentIDs() {
		if cl := a.resolveAgentByID(id); cl != nil {
			jobs = append(jobs, job{id, cl})
		}
	}
	type result struct {
		id             string
		cpu, mem, disk float64
		ok             bool
	}
	resCh := make(chan result, len(jobs))
	monitorWorkerPool(len(jobs), monitorConcurrency, func(i int) {
		j := jobs[i]
		status, body, err := j.cl.get("/api/system")
		if err != nil || status != http.StatusOK {
			resCh <- result{id: j.id}
			return
		}
		var s struct {
			CPUPercent  float64 `json:"cpuPercent"`
			MemPercent  float64 `json:"memPercent"`
			DiskPercent float64 `json:"diskPercent"`
		}
		if json.Unmarshal(body, &s) != nil {
			resCh <- result{id: j.id}
			return
		}
		resCh <- result{id: j.id, cpu: s.CPUPercent, mem: s.MemPercent, disk: s.DiskPercent, ok: true}
	})
	close(resCh)
	for r := range resCh {
		if r.ok {
			a.store.insertMetric(r.id, now, r.cpu, r.mem, r.disk)
		}
	}
}

// monApp 是巡检关心的应用字段子集。
type monApp struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Runner     string `json:"runner"`
	AgentID    string `json:"agentId"`
	Status     string `json:"status"`
	LastDeploy int64  `json:"lastDeploy"`
}

// checkAppsHealth 并发巡检所有进程类应用的真机运行态,主 goroutine 串行权威写回。
// HTTP 慢调用并发;applyMonitorState 是 read-modify-write(改 app 实体),在主 goroutine 串行执行,
// 既避免 SQLite 单连接争用,也避免并发改同一实体(虽然单轮内每 app 只处理一次,串行更稳妥)。
func (a *api) checkAppsHealth() {
	raws, err := a.store.appsRaw()
	if err != nil {
		return
	}
	// path 在收集阶段(主 goroutine)预算好:appStatusPath 内部会 getEntity 查 SQLite(单连接),
	// 放进 worker 并发跑会被串行化、抵消并发收益。worker 只跑纯 HTTP。
	type job struct {
		app   monApp
		cl    *agentClient
		path  string
		epoch uint64 // 派发时捕获的操作代际:回写前比对,期间有启停/部署介入则丢弃陈旧结果
	}
	var jobs []job
	for _, raw := range raws {
		var app monApp
		if json.Unmarshal(raw, &app) != nil || app.ID == "" {
			continue
		}
		if !monitorRunners[app.Runner] {
			continue // 无真机运行态可查(static 软链 / tomcat 容器)
		}
		if a.isBusy(app.ID) {
			continue // 部署/还原/启停/下线在飞,跳过避免误判
		}
		cl := a.resolveAgentByID(app.AgentID)
		if cl == nil {
			continue
		}
		// 代际须在 isBusy 通过后、发起请求前捕获:此后若有操作 markBusy 会推进代际,回写将被丢弃。
		jobs = append(jobs, job{app, cl, a.appStatusPath(app.ID, app.Runner), a.appEpochOf(app.ID)})
	}
	type result struct {
		app   monApp
		state agentLifecycleState
		epoch uint64
	}
	resCh := make(chan result, len(jobs))
	monitorWorkerPool(len(jobs), monitorConcurrency, func(i int) {
		j := jobs[i]
		status, body, err := j.cl.get(j.path)
		if err != nil || status != http.StatusOK {
			return // Agent/应用不可达:不臆造掉线(可能只是 Agent 网络问题)
		}
		var st agentLifecycleState
		if json.Unmarshal(body, &st) != nil || st.Active == nil {
			return
		}
		resCh <- result{app: j.app, state: st, epoch: j.epoch}
	})
	close(resCh)
	for r := range resCh {
		a.applyMonitorState(r.app, r.state, r.epoch)
	}
}

// monitorConcurrency 是巡检并发度上限:单轮时间从「Agent 数 + 应用数 之和 × 超时」
// 收敛到「最慢那一个 × ceil(任务数/并发度)」。8 对内网几十台规模够用且不压垮 Agent。
const monitorConcurrency = 8

// monitorWorkerPool 把 n 个任务按下标分发给最多 concurrency 个 worker 并发执行,等待全部完成。
// n<=0 时直接返回;concurrency>n 时按 n 起 worker。任务函数不得 panic(由调用方保证)。
func monitorWorkerPool(n, concurrency int, task func(i int)) {
	if n <= 0 {
		return
	}
	if concurrency < 1 || concurrency > n {
		concurrency = n
	}
	idx := make(chan int, n)
	for i := 0; i < n; i++ {
		idx <- i
	}
	close(idx)
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				task(i)
			}
		}()
	}
	wg.Wait()
}

// applyMonitorState 据巡检到的真机运行态保守更新应用实体的权威 status/pid/cpu/mem + lastCheck,
// 仅在 running→failed(掉线)、failed|stopped→running(恢复)两类迁移时改 status 并记审计。
func (a *api) applyMonitorState(app monApp, state agentLifecycleState, epoch uint64) {
	defer a.lockAppEntity(app.ID)() // 与部署/启停/配置写回串行,防读改写丢更新
	// 代际校验:派发本次巡检后若有启停/部署/还原/下线介入(markBusy 推进代际),
	// 本次结果已是陈旧观测,丢弃——否则较晚返回的旧巡检会把刚落库的 stopped 又改回 running。
	if a.appEpochOf(app.ID) != epoch {
		return
	}
	raw, ok := a.store.getEntity("app", app.ID)
	if !ok {
		return
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	prev, _ := m["status"].(string)
	active := *state.Active
	now := time.Now().UnixMilli()
	m["lastCheck"] = now
	m["lastCheckActive"] = active

	transition := "" // 非空则记审计
	if active {
		if state.Pid != "" && state.Pid != "0" {
			m["pid"] = state.Pid
		}
		m["cpu"] = orDash(state.Cpu)
		m["cpuHost"] = orDash(state.CPUHost)
		m["mem"] = orDash(state.Mem)
		if prev == "failed" || prev == "stopped" {
			m["status"] = "running"
			transition = "恢复运行"
		} else {
			m["status"] = "running" // 已 running:幂等,不记审计
		}
	} else {
		delete(m, "cpuHost")
		// 仅「本以为在跑」却探到不活动才判掉线;手动 stopped / 已 failed / static 不翻动。
		if prev == "running" {
			m["status"] = "failed"
			m["pid"] = nil
			m["cpu"] = "—"
			m["mem"] = "—"
			transition = "掉线"
		}
	}

	if b, err := json.Marshal(m); err == nil {
		a.store.putEntity("app", app.ID, b)
	}
	if transition != "" {
		name := app.Name
		if name == "" {
			name = app.ID
		}
		a.store.appendAudit("system", "健康巡检", name+" "+transition, boolStr(transition == "恢复运行", "成功", "失败"))
		log.Printf("[monitor] %s(%s)%s", name, app.ID, transition)
	}
}

// listAgentMetrics 处理 GET /api/agents/{id}/metrics?minutes=:返回某 Agent 近 N 分钟资源时序。
func (a *api) listAgentMetrics(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		id = "default"
	}
	minutes := atoiDefault(r.URL.Query().Get("minutes"), 60)
	if minutes < 1 {
		minutes = 60
	}
	if minutes > 1440 {
		minutes = 1440
	}
	since := time.Now().UnixMilli() - int64(minutes)*60*1000
	points, err := a.store.listMetrics(id, since)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取指标失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"points": points})
}
