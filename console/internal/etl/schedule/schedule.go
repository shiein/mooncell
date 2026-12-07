// Package schedule 是数据集成的定时调度。
//
// robfig/cron/v3 只用其解析器（5 段 / 可选秒 / @daily 等描述符）；触发循环自研，
// 以完全掌控重叠（skip/queue/parallel）与错过（skip/run_once）语义，并用 CAS 防止重复触发。
package schedule

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"

	"mooncell/console/internal/etl/store"
)

var parser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// Location 解析时区，空 = Console 本地时区。
func Location(tz string) (*time.Location, error) {
	if strings.TrimSpace(tz) == "" {
		return time.Local, nil
	}
	return time.LoadLocation(tz)
}

// Parse 校验 cron 表达式并返回其调度。
func Parse(spec, tz string) (cron.Schedule, *time.Location, error) {
	loc, err := Location(tz)
	if err != nil {
		return nil, nil, fmt.Errorf("时区无效：%w", err)
	}
	s, err := parser.Parse(strings.TrimSpace(spec))
	if err != nil {
		return nil, nil, fmt.Errorf("cron 表达式无效：%w", err)
	}
	return s, loc, nil
}

// NextN 返回 after 之后的 n 次触发时间。
func NextN(spec, tz string, after time.Time, n int) ([]time.Time, error) {
	s, loc, err := Parse(spec, tz)
	if err != nil {
		return nil, err
	}
	out := make([]time.Time, 0, n)
	t := after.In(loc)
	for i := 0; i < n; i++ {
		t = s.Next(t)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	return out, nil
}

// Next 返回 after 之后的下一次触发（Unix 毫秒；无下次返回 0）。
func Next(spec, tz string, after time.Time) (int64, error) {
	ts, err := NextN(spec, tz, after, 1)
	if err != nil || len(ts) == 0 {
		return 0, err
	}
	return ts[0].UnixMilli(), nil
}

// Describe 把常见 cron 表达式翻译成中文；复杂表达式返回通用描述。
func Describe(spec string) string {
	spec = strings.TrimSpace(spec)
	switch spec {
	case "@yearly", "@annually":
		return "每年 1 月 1 日 00:00"
	case "@monthly":
		return "每月 1 日 00:00"
	case "@weekly":
		return "每周日 00:00"
	case "@daily", "@midnight":
		return "每天 00:00"
	case "@hourly":
		return "每小时整点"
	}
	if strings.HasPrefix(spec, "@every ") {
		return "每隔 " + strings.TrimPrefix(spec, "@every ")
	}
	f := strings.Fields(spec)
	if len(f) == 6 { // 带秒：秒为 0 时按 5 段描述
		if f[0] != "0" {
			return "自定义（含秒）：" + spec
		}
		f = f[1:]
	}
	if len(f) != 5 {
		return spec
	}
	min, hour, dom, mon, dow := f[0], f[1], f[2], f[3], f[4]
	num := func(s string) (int, bool) { n, err := strconv.Atoi(s); return n, err == nil }
	at := func() string {
		h, ok1 := num(hour)
		m, ok2 := num(min)
		if ok1 && ok2 {
			return fmt.Sprintf("%02d:%02d", h, m)
		}
		return ""
	}
	weekdays := map[string]string{"0": "日", "1": "一", "2": "二", "3": "三", "4": "四", "5": "五", "6": "六", "7": "日",
		"SUN": "日", "MON": "一", "TUE": "二", "WED": "三", "THU": "四", "FRI": "五", "SAT": "六"}
	switch {
	case strings.HasPrefix(min, "*/") && hour == "*" && dom == "*" && mon == "*" && dow == "*":
		return "每 " + strings.TrimPrefix(min, "*/") + " 分钟"
	case min == "*" && hour == "*" && dom == "*" && mon == "*" && dow == "*":
		return "每分钟"
	case hour == "*" && dom == "*" && mon == "*" && dow == "*":
		if m, ok := num(min); ok {
			return fmt.Sprintf("每小时第 %d 分", m)
		}
	case strings.HasPrefix(hour, "*/") && dom == "*" && mon == "*" && dow == "*":
		if m, ok := num(min); ok {
			return fmt.Sprintf("每 %s 小时（第 %d 分）", strings.TrimPrefix(hour, "*/"), m)
		}
	case at() != "" && dom == "*" && mon == "*" && dow == "*":
		return "每天 " + at()
	case at() != "" && dom == "*" && mon == "*" && (dow == "1-5" || strings.EqualFold(dow, "MON-FRI")):
		return "工作日（周一至周五）" + at()
	case at() != "" && dom == "*" && mon == "*":
		var names []string
		for _, d := range strings.Split(dow, ",") {
			if w, ok := weekdays[strings.ToUpper(d)]; ok {
				names = append(names, "周"+w)
			} else {
				return "自定义：" + spec
			}
		}
		return "每" + strings.Join(names, "、") + " " + at()
	case at() != "" && mon == "*" && dow == "*":
		if dom == "L" {
			return "每月最后一天 " + at()
		}
		return "每月 " + dom + " 日 " + at()
	}
	return "自定义：" + spec
}

// ---------------------------------------------------------------- 触发循环

// FireFunc 原子推进调度并创建运行，或按重叠策略只推进调度。
type FireFunc func(ctx context.Context, fire store.ScheduleFire) error

// Scheduler 周期扫描到期调度并触发。单 Console 实例假设下用 CAS 防止同一时刻重复触发。
type Scheduler struct {
	st     *store.Store
	fire   FireFunc
	tick   time.Duration
	paused atomic.Bool

	scanMu   sync.Mutex
	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
	ctxMu    sync.Mutex
	loopCtx  context.Context
	retries  map[string]scheduleRetry
}

type scheduleRetry struct {
	due, updated int64
	at           time.Time
	failures     int
	firedAt      int64
	advanceOnly  bool
}

// New 创建调度器。
func New(st *store.Store, fire FireFunc) *Scheduler {
	return &Scheduler{st: st, fire: fire, tick: 5 * time.Second, stop: make(chan struct{}), done: make(chan struct{}), retries: map[string]scheduleRetry{}}
}

// Pause / Resume 用于 Console 自更新 draining：Pause 等待进行中的扫描退出，Resume 恢复后补查期间错过触发。
func (s *Scheduler) Pause() {
	s.scanMu.Lock()
	s.paused.Store(true)
	s.scanMu.Unlock()
}

func (s *Scheduler) Resume() {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	if !s.paused.Swap(false) {
		return
	}
	s.ctxMu.Lock()
	ctx := s.loopCtx
	s.ctxMu.Unlock()
	if ctx != nil && ctx.Err() == nil {
		// 补跑完成前，普通扫描不得抢先处理暂停期间到期的记录。
		s.recoverMisfiresLocked(ctx)
	}
}

// Start 启动循环：先处理停机期间错过的触发，再周期扫描。
func (s *Scheduler) Start(ctx context.Context) {
	s.ctxMu.Lock()
	s.loopCtx = ctx
	s.ctxMu.Unlock()
	go func() {
		defer close(s.done)
		s.recoverMisfires(ctx)
		t := time.NewTicker(s.tick)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if !s.paused.Load() {
					s.scan(ctx, time.Now())
				}
			case <-s.stop:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
}

// Stop 停止循环并等待退出。
func (s *Scheduler) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	<-s.done
}

// recoverMisfires：Console 停机期间错过的触发——run_once 补跑一次，skip 直接跳到下一次。
func (s *Scheduler) recoverMisfires(ctx context.Context) {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	s.recoverMisfiresLocked(ctx)
}

func (s *Scheduler) recoverMisfiresLocked(ctx context.Context) {
	if s.paused.Load() {
		return
	}
	list, err := s.st.ListSchedules("")
	if err != nil {
		log.Printf("[etl] 读取调度失败：%v", err)
		return
	}
	now := time.Now()
	for _, sc := range list {
		if !sc.Enabled || s.paused.Load() || sc.NextFireAt > now.UnixMilli() {
			continue
		}
		next, err := Next(sc.Cron, sc.Timezone, now)
		if err != nil {
			log.Printf("[etl] 调度 %s 的 cron 无效：%v", sc.ID, err)
			continue
		}
		missed := sc.NextFireAt > 0
		fire := store.ScheduleFire{Schedule: sc, FiredAt: sc.LastFireAt, Next: next}
		if missed && sc.Misfire == "run_once" {
			fire.FiredAt = now.UnixMilli()
			log.Printf("[etl] 调度「%s」在停机期间错过触发，按策略补跑一次", sc.Name)
			s.processFire(ctx, now, fire, false)
		} else {
			s.processFire(ctx, now, fire, true)
		}
	}
}

func (s *Scheduler) scan(ctx context.Context, now time.Time) {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	if s.paused.Load() {
		return
	}
	list, err := s.st.ListSchedules("")
	if err != nil {
		log.Printf("[etl] 读取调度失败：%v", err)
		return
	}
	live := make(map[string]bool, len(list))
	for _, sc := range list {
		if s.paused.Load() {
			return
		}
		if !sc.Enabled || sc.NextFireAt == 0 || sc.NextFireAt > now.UnixMilli() {
			continue
		}
		live[sc.ID] = true
		next, err := Next(sc.Cron, sc.Timezone, now)
		if err != nil {
			continue
		}
		s.processFire(ctx, now, store.ScheduleFire{Schedule: sc, FiredAt: now.UnixMilli(), Next: next}, false)
	}
	for id := range s.retries {
		if !live[id] {
			delete(s.retries, id)
		}
	}
}

// processFire 在 scanMu 下串行处理到期点。存储失败有退避，耗尽后只推进该到期点。
func (s *Scheduler) processFire(ctx context.Context, now time.Time, fire store.ScheduleFire, skip bool) {
	sc := fire.Schedule
	retry, ok := s.retries[sc.ID]
	if !ok || retry.due != sc.NextFireAt || retry.updated != sc.UpdatedAt {
		retry = scheduleRetry{due: sc.NextFireAt, updated: sc.UpdatedAt, firedAt: fire.FiredAt}
	}
	retry.advanceOnly = retry.advanceOnly || skip
	if now.Before(retry.at) {
		return
	}
	fire.FiredAt = retry.firedAt
	var err error
	if retry.advanceOnly {
		err = s.st.MarkFired(fire)
	} else {
		err = s.fire(ctx, fire)
	}
	if err == nil || errors.Is(err, store.ErrConflict) {
		delete(s.retries, sc.ID)
		return
	}
	retry.failures = min(retry.failures+1, 5)
	retry.at = now.Add(s.tick * (1 << (retry.failures - 1)))
	if retry.failures == 5 && !retry.advanceOnly {
		retry.advanceOnly = true
		retry.firedAt = sc.LastFireAt
		log.Printf("[etl] 调度「%s」已用尽触发重试，存储恢复后将跳过本次：%v", sc.Name, err)
	} else {
		log.Printf("[etl] 调度「%s」处理失败，将在 %s 后重试：%v", sc.Name, retry.at.Sub(now), err)
	}
	s.retries[sc.ID] = retry
}
