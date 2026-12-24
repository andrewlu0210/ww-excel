package formula

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"ww-excel/internal/model"
)

func TestConcatOperatorLimitsText(t *testing.T) {
	s := newSheet(t)
	for _, tc := range []struct{ name, a, b, want string }{
		{"boundary", strings.Repeat("x", 32766), "y", strings.Repeat("x", 32766) + "y"},
		{"too long", strings.Repeat("x", 32767), "y", "#VALUE!"},
		// 字數上限以字元計算，不是位元組
		{"Unicode boundary", strings.Repeat("中", 32766), "文", strings.Repeat("中", 32766) + "文"},
		{"Unicode too long", strings.Repeat("中", 32767), "文", "#VALUE!"},
	} {
		s.wb.Sheets[0].Set(0, 0, model.StringCell(tc.a))
		s.wb.Sheets[0].Set(1, 0, model.StringCell(tc.b))
		s.set("B1", "=A1&A2")
		if got := s.get("B1"); got != tc.want {
			t.Errorf("%s: result lengths got=%d want=%d", tc.name, len(got), len(tc.want))
		}
	}
}

func TestConcatDoublingChainStaysBounded(t *testing.T) {
	s := newSheet(t)
	s.set("A1", "abcdefghij")
	// 沒有上限時，第 21 列就會有 10 MB
	for row := 2; row <= 21; row++ {
		s.set(fmt.Sprintf("A%d", row), fmt.Sprintf("=A%d&A%d", row-1, row-1))
	}
	if got := len(s.get("A12")); got != 20480 {
		t.Fatalf("A12 length = %d", got)
	}
	if a13, a21 := s.get("A13"), s.get("A21"); a13 != "#VALUE!" || a21 != "#VALUE!" {
		t.Fatalf("lengths A13=%d A21=%d, want #VALUE!", len(a13), len(a21))
	}
}

// 這些公式曾經無法結束或執行極久，期間文件一直鎖住。
func TestFunctionsTerminateOnHugeArguments(t *testing.T) {
	for _, tc := range []struct{ formula, want string }{
		{"=ODD(1E+16)", "#NUM!"},
		{"=ODD(-1E+20)", "#NUM!"},
		{"=ODD(9007199254740991)=9007199254740991", "TRUE"},
		{"=EVEN(1E+20)=1E+20", "TRUE"},
		{"=FACTDOUBLE(1E+17)", "#NUM!"},
		{"=FACTDOUBLE(300)>8E+306", "TRUE"},
		{"=FACTDOUBLE(301)", "#NUM!"},
		{"=LCM(1E+308,3,2)", "#NUM!"},
		{"=LCM(9007199254740991,2)", "#NUM!"},
		{"=GCD(1E+20,10)", "#NUM!"},
		{"=GCD(9007199254740990,10)", "10"},
		{"=WORKDAY(1,1E+14)", "#NUM!"},
		{"=WORKDAY(1E+20,1)", "#NUM!"},
		{"=WORKDAY(1,-1E+14)", "#NUM!"},
		{"=NETWORKDAYS(1,1E+14)", "#NUM!"},
		{"=NETWORKDAYS(1E+20,1E+20)", "#NUM!"},
		{"=NETWORKDAYS(DATE(9999,12,31),DATE(9999,12,31))", "1"},
		{"=YEARFRAC(1,1E+14,1)", "#NUM!"},
		{"=YEAR(2958465.5)", "9999"},
		{"=YEAR(2958466)", "#NUM!"},
		{"=CUMIPMT(1,1E+20,2,1E+20,1E+20,0)", "#NUM!"},
		{"=CUMPRINC(0.01,1E+14,2,1,1E+14,0)", "#NUM!"},
		{"=DDB(100,1,1E+14,1E+14)", "#NUM!"},
		{"=DB(100,1,1E+14,1E+14)", "#NUM!"},
		{"=ROUND(POISSON.DIST(1E+14,5,TRUE),12)", "1"},
		{"=POISSON.DIST(1E+20,1E+20,TRUE)", "#NUM!"},
		{"=BINOM.DIST(1E+14,1E+20,0.5,TRUE)", "0"},
		{"=BINOM.DIST(1E+20,1E+20,0.5,TRUE)", "#NUM!"},
	} {
		s := newSheet(t)
		done := make(chan string, 1)
		go func() {
			s.set("A1", tc.formula)
			done <- s.get("A1")
		}()
		select {
		case got := <-done:
			if got != tc.want {
				t.Errorf("%s = %q, want %q", tc.formula, got, tc.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not finish", tc.formula)
		}
	}
}
