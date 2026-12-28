package script

import (
	"testing"
	"time"

	"github.com/piotrnar/gocoin/lib/btc"
)

func evalTapscript(scr []byte) bool {
	var st scrStack
	var ex btc.ScriptExecutionData
	return evalScript(scr, &st, &SigChecker{Tx: new(btc.Tx)}, 0, SIGVERSION_TAPSCRIPT, &ex)
}

func TestConditionals(t *testing.T) {
	prev := DBG_ERR
	DBG_ERR = false
	defer func() { DBG_ERR = prev }()

	const (
		f, tr, iff, els, end, ret = 0x00, 0x51, 0x63, 0x67, 0x68, 0x6a
	)
	for i, v := range []struct {
		scr []byte
		ok  bool
	}{
		{[]byte{tr, iff, end}, true},
		{[]byte{f, iff, ret, end}, true},
		{[]byte{f, iff, ret, els, end}, true},
		{[]byte{tr, iff, els, ret, end}, true},
		{[]byte{tr, iff, els, ret, els, end}, true},
		{[]byte{f, iff, iff, ret, els, ret, end, ret, end}, true}, // nothing inside is executed
		{[]byte{f, iff, iff, els, end, els, tr, iff, ret, end, end}, false},
		{[]byte{tr, iff, f, iff, ret, end, ret, end}, false},
		{[]byte{tr, iff}, false},
		{[]byte{els}, false},
		{[]byte{end}, false},
	} {
		if res := evalTapscript(v.scr); res != v.ok {
			t.Error("Script", i, "returned", res)
		}
	}
}

// Deeply nested conditionals must not make the execution time grow with the square of the script's length.
func TestConditionalsPerformance(t *testing.T) {
	const cnt = 200e3
	scr := make([]byte, 0, 3*int(cnt))
	for i := 0; i < cnt; i++ {
		scr = append(scr, 0x51, 0x63) // OP_1 OP_IF
	}
	for i := 0; i < cnt; i++ {
		scr = append(scr, 0x68) // OP_ENDIF
	}
	sta := time.Now()
	if !evalTapscript(scr) {
		t.Error("Script failed")
	}
	if d := time.Since(sta); d > 5*time.Second {
		t.Error("It took too long:", d)
	}
}
