package formula

import (
	"fmt"
	"math/rand/v2"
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
		{"=BASE(1,2,1E+11)", "#NUM!"},
		{"=LEN(BASE(1,2,255))", "255"},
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

func TestTextFunctionsStopAtLimit(t *testing.T) {
	s := newSheet(t)
	long := strings.Repeat("x", 32767)
	for row := 0; row < 3; row++ {
		s.wb.Sheets[0].Set(row, 0, model.StringCell(long))
	}
	s.set("B1", "a")
	s.set("B2", "b")
	for _, tc := range []struct{ formula, want string }{
		{"=CONCAT(A1:A3)", "#VALUE!"},
		{"=CONCATENATE(A1,A2)", "#VALUE!"},
		{`=TEXTJOIN("",TRUE,A1:A3)`, "#VALUE!"},
		{`=SUBSTITUTE(A1,"x",A2)`, "#VALUE!"},
		{`=LEN(SUBSTITUTE(A1,"x","y"))`, "32767"},
		{`=LEN(SUBSTITUTE(A1,"xx",""))`, "1"},
		{"=LEN(CONCAT(A1))", "32767"},
		{"=CONCAT(B1:B2)", "ab"},
		{`=TEXTJOIN("-",FALSE,"",B1:B2,"")`, "-a-b-"},
		{`=TEXTJOIN("-",TRUE,"",B1:B2,"")`, "a-b"},
	} {
		s.set("C1", tc.formula)
		if got := s.get("C1"); got != tc.want {
			t.Errorf("%s = %.20q, want %q", tc.formula, got, tc.want)
		}
	}
}

func TestNamesReferringToNamesStayBounded(t *testing.T) {
	s := newSheet(t)
	name := func(n, f string) { s.wb.Names = append(s.wb.Names, &model.DefinedName{Name: n, Formula: f}) }
	name("Loop", "Loop+Loop+Loop+$A$1")
	// 沒有循環，但逐層倍增：展開後有 8^12 項
	for i := 1; i <= 12; i++ {
		name(fmt.Sprintf("L%d_", i), strings.TrimSuffix(strings.Repeat(fmt.Sprintf("L%d_+", i-1), 8), "+"))
	}
	name("L0_", "$A$1")
	name("Twice", "Once*2")
	name("Once", "$A$1+1")
	s.set("A1", "1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.set("B1", "=Loop")
		s.set("B2", "=L12_")
		s.set("B3", "=Twice+Once")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("names did not finish")
	}
	if a, b := s.get("B1"), s.get("B2"); a != "#NAME?" || b != "#NAME?" {
		t.Errorf("B1=%q B2=%q", a, b)
	}
	c := s.wb.Sheets[0].Get(0, 1).F.Compiled.(*compiled)
	if len(c.areas) != 1 {
		t.Errorf("Loop has %d areas, want 1", len(c.areas))
	}
	// 透過名稱的依賴仍會更新
	s.set("A1", "4")
	if got := s.get("B3"); got != "15" {
		t.Errorf("B3 = %q, want 15", got)
	}
}

func TestSharedRangeCycleStaysLinear(t *testing.T) {
	const n = 20_000 // 逐條儲存邊時需要 4 億條
	s := newSheet(t)
	f, err := s.e.Compile(fmt.Sprintf("SUM($A$1:$A$%d)", n), 0)
	if err != nil {
		t.Fatal(err)
	}
	for row := 0; row < n; row++ {
		s.wb.Sheets[0].Set(row, 0, model.Cell{F: f})
	}
	done := make(chan struct{})
	go func() { s.e.Rebuild(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("rebuild did not finish")
	}
	if got := len(s.e.Circular()); got != n {
		t.Fatalf("circular = %d, want %d", got, n)
	}
}

// 隨機公式與簡單的參考實作比對：遞移閉包找循環，遞迴求值。
func TestRecalcMatchesReference(t *testing.T) {
	const size = 5
	rng := rand.New(rand.NewPCG(1, 2))
	type ref struct{ r0, c0, r1, c1 int }
	for round := 0; round < 400; round++ {
		s := newSheet(t)
		var refs [size * size][]ref
		var nums [size * size]float64
		for step := 0; step < 30; step++ {
			i := rng.IntN(size * size)
			refs[i], nums[i] = nil, float64(rng.IntN(9))
			text := fmt.Sprint(nums[i])
			if rng.IntN(3) > 0 {
				text = "=" + text
				for k := rng.IntN(3); k >= 0; k-- {
					r := ref{rng.IntN(size), rng.IntN(size), 0, 0}
					r.r1, r.c1 = r.r0, r.c0
					if rng.IntN(2) == 0 {
						r.r1, r.c1 = r.r0+rng.IntN(size-r.r0), r.c0+rng.IntN(size-r.c0)
					}
					refs[i] = append(refs[i], r)
					text += fmt.Sprintf("+SUM(%c%d:%c%d)", 'A'+r.c0, r.r0+1, 'A'+r.c1, r.r1+1)
				}
			}
			s.set(fmt.Sprintf("%c%d", 'A'+i%size, i/size+1), text)
		}
		var reach [size * size][size * size]bool
		each := func(i int, fn func(j int)) {
			for _, r := range refs[i] {
				for row := r.r0; row <= r.r1; row++ {
					for col := r.c0; col <= r.c1; col++ {
						fn(row*size + col)
					}
				}
			}
		}
		for i := range reach {
			each(i, func(j int) { reach[i][j] = true })
		}
		for k := range reach {
			for i := range reach {
				for j := range reach {
					reach[i][j] = reach[i][j] || reach[i][k] && reach[k][j]
				}
			}
		}
		var value func(i int) float64
		value = func(i int) float64 {
			if reach[i][i] {
				return 0
			}
			v := nums[i]
			each(i, func(j int) { v += value(j) })
			return v
		}
		circular := 0
		for i := range reach {
			if reach[i][i] {
				circular++
			}
			if got := s.wb.Sheets[0].Get(i/size, i%size).Num; got != value(i) {
				t.Fatalf("round %d cell %d = %v, want %v", round, i, got, value(i))
			}
		}
		if got := len(s.e.Circular()); got != circular {
			t.Fatalf("round %d: %d circular cells, want %d", round, got, circular)
		}
	}
}
