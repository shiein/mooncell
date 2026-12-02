package steps

import (
	"testing"

	"mooncell/console/internal/etl/core"
)

func TestSyncWriterBatchesIdenticalRows(t *testing.T) {
	ctx := t.Context()
	next := make(chan core.Batch, 1)
	out := core.NewOutPort(nil, "", []core.Target{{Chans: []chan<- core.Batch{next}}}, &core.Metrics{})
	w := &syncWriter{rc: &core.RunContext{}, flagIdx: 0, commitSize: 2}
	for i := 0; i < w.commitSize; i++ {
		if err := w.add(ctx, core.Row{FlagIdentical, int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if w.size() != w.commitSize {
		t.Fatalf("两个 identical 行应填满批次，计数为 %d", w.size())
	}
	// 无变更的批次应直接透传，不取数据库连接。
	if err := w.flush(ctx, out); err != nil {
		t.Fatal(err)
	}
	batch := <-next
	if len(batch.Rows) != 2 || batch.Rows[0][1] != int64(0) || batch.Rows[1][1] != int64(1) || w.size() != 0 {
		t.Fatalf("批次内容或顺序错误：%v", batch.Rows)
	}
}
