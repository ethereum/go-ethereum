package gethclient

import (
	"encoding/json"
	"testing"
)

func TestCallFrameGasBreakdown(t *testing.T) {
	var frame CallFrame
	if err := json.Unmarshal([]byte(`{"regularGasUsed":"0x0","stateGasUsed":"0x2","gasRefund":"0x3","stateGasReservoir":"0x4","calls":[{"regularGasUsed":"0x5"},{}]}`), &frame); err != nil {
		t.Fatal(err)
	}
	if frame.RegularGasUsed == nil || *frame.RegularGasUsed != 0 || frame.StateGasUsed == nil || *frame.StateGasUsed != 2 || frame.GasRefund == nil || *frame.GasRefund != 3 || frame.StateGasReservoir == nil || *frame.StateGasReservoir != 4 {
		t.Fatalf("missing gas breakdown: %+v", frame)
	}
	if len(frame.Calls) != 2 || frame.Calls[0].RegularGasUsed == nil || *frame.Calls[0].RegularGasUsed != 5 || frame.Calls[1].RegularGasUsed != nil {
		t.Fatalf("unexpected nested call data: %+v", frame.Calls)
	}
	data, err := json.Marshal(frame)
	if err != nil { t.Fatal(err) }
	var again CallFrame
	if err := json.Unmarshal(data, &again); err != nil { t.Fatal(err) }
	if again.RegularGasUsed == nil || *again.RegularGasUsed != 0 || again.Calls[1].RegularGasUsed != nil {
		t.Fatalf("optional values lost in round trip: %+v", again)
	}
}
