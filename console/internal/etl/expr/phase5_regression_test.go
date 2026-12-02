package expr_test

import (
	"testing"

	"github.com/shopspring/decimal"

	"mooncell/console/internal/etl/core"
	"mooncell/console/internal/etl/expr"
)

func TestPhase5ExprRegressions(t *testing.T) {
	t.Run("decimal == and != handle nil cleanly", func(t *testing.T) {
		s := core.MustSchema(core.NewField("d", core.KindDecimal), core.NewField("e", core.KindDecimal))
		env := expr.Env{Schema: s}
		pEq, err := expr.Compile("d == nil", env)
		if err != nil {
			t.Fatal(err)
		}
		pNe, err := expr.Compile("d != nil", env)
		if err != nil {
			t.Fatal(err)
		}
		pPairEq, err := expr.Compile("d == e", env)
		if err != nil {
			t.Fatal(err)
		}
		if v, err := pEq.NewEvaluator(nil).Eval(core.Row{nil, nil}); err != nil || v != true {
			t.Fatalf("nil == nil got v=%v err=%v", v, err)
		}
		if v, err := pNe.NewEvaluator(nil).Eval(core.Row{nil, nil}); err != nil || v != false {
			t.Fatalf("nil != nil got v=%v err=%v", v, err)
		}
		if v, err := pPairEq.NewEvaluator(nil).Eval(core.Row{decimal.NewFromInt(1), nil}); err != nil || v != false {
			t.Fatalf("1 == nil got v=%v err=%v", v, err)
		}
		if v, err := pNe.NewEvaluator(nil).Eval(core.Row{decimal.NewFromInt(1), nil}); err != nil || v != true {
			t.Fatalf("1 != nil got v=%v err=%v", v, err)
		}
	})

	t.Run("lpad huge width and abs MinInt64 fail cleanly", func(t *testing.T) {
		s := core.MustSchema(core.NewField("n", core.KindInteger))
		pAbs, err := expr.Compile("abs(n)", expr.Env{Schema: s})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pAbs.NewEvaluator(nil).Eval(core.Row{int64(-9223372036854775808)}); err == nil {
			t.Fatal("abs(MinInt64) must error instead of wrapping")
		}
		pPad, err := expr.Compile(`lpad("a", 5000000, "0")`, expr.Env{Schema: s})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pPad.NewEvaluator(nil).Eval(core.Row{int64(1)}); err == nil {
			t.Fatal("oversized lpad must error")
		}
	})
}
