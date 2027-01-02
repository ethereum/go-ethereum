// Copyright 2021 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package logger

import (
	"encoding/json"
	"io"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

//go:generate go run github.com/fjl/gencodec -type callFrame -field-override callFrameMarshaling -out gen_callframe.go

// overrides for gencodec
type callFrameMarshaling struct {
	Input hexutil.Bytes
	Gas   math.HexOrDecimal64
	Value *hexutil.Big
	Type  string `json:"type"` // adds call to Type() in MarshalJSON

	StateGasReservoir math.HexOrDecimal64
}

// callFrame is emitted every call frame entered.
type callFrame struct {
	op    vm.OpCode
	From  common.Address `json:"from"`
	To    common.Address `json:"to"`
	Input []byte         `json:"input,omitempty"`
	Gas   uint64         `json:"gas"`
	Value *big.Int       `json:"value"`

	// EIP-8037 state gas reservoir at frame entry, omitted when zero.
	StateGasReservoir uint64 `json:"stateGasReservoir,omitempty"`
}

// Type formats the call type in a human-readable format.
func (c *callFrame) Type() string {
	return c.op.String()
}

type jsonLogger struct {
	encoder *json.Encoder
	cfg     *Config
	env     *tracing.VMContext
	hooks   *tracing.Hooks
	written *countingWriter
	pending pendingJSONLog

	callFrames bool          // whether entered frames are written out
	frames     []tracing.Gas // entry budgets of the open frames
}

// pendingJSONLog owns an encoded pre-execution snapshot until it can be written
// with the opcode's final outcome.
type pendingJSONLog struct {
	data  json.RawMessage
	pc    uint64
	op    byte
	depth int
}

// NewJSONLogger creates a new EVM tracer that prints execution steps as JSON objects
// into the provided stream.
func NewJSONLogger(cfg *Config, writer io.Writer) *tracing.Hooks {
	cw := &countingWriter{w: writer}
	l := &jsonLogger{encoder: json.NewEncoder(cw), cfg: cfg, written: cw}
	if l.cfg == nil {
		l.cfg = &Config{}
	}
	l.hooks = &tracing.Hooks{
		OnTxStart:           l.OnTxStart,
		OnTxEnd:             l.OnTxEnd,
		OnSystemCallStartV2: l.onSystemCallStart,
		OnEnterV2:           l.OnEnter,
		OnExitV2:            l.OnExit,
		OnOpcodeV2:          l.OnOpcode,
		OnFaultV2:           l.OnFault,
	}
	return l.hooks
}

// NewJSONLoggerWithCallFrames creates a new EVM tracer that prints execution
// steps as JSON objects into the provided stream. It also includes call frames
// in the output.
func NewJSONLoggerWithCallFrames(cfg *Config, writer io.Writer) *tracing.Hooks {
	cw := &countingWriter{w: writer}
	l := &jsonLogger{
		encoder:    json.NewEncoder(cw),
		cfg:        cfg,
		written:    cw,
		callFrames: true,
	}
	if l.cfg == nil {
		l.cfg = &Config{}
	}
	l.hooks = &tracing.Hooks{
		OnTxStart:           l.OnTxStart,
		OnTxEnd:             l.OnTxEnd,
		OnSystemCallStartV2: l.onSystemCallStart,
		OnEnterV2:           l.OnEnter,
		OnExitV2:            l.OnExit,
		OnOpcodeV2:          l.OnOpcode,
		OnFaultV2:           l.OnFault,
	}
	return l.hooks
}

func (l *jsonLogger) OnFault(pc uint64, op byte, _ tracing.Gas, _ tracing.OpCost, _ tracing.OpContext, depth int, err error) {
	if err == nil || l.pending.data == nil || l.pending.pc != pc || l.pending.op != op || l.pending.depth != depth {
		return
	}
	var log StructLog
	if json.Unmarshal(l.pending.data, &log) != nil {
		return
	}
	log.Err = err
	log.GasCost = 0
	log.StateGasCost = 0
	l.pending.data, _ = log.MarshalJSON()
	l.flush()
}

func (l *jsonLogger) OnOpcode(pc uint64, op byte, gas tracing.Gas, cost tracing.OpCost, scope tracing.OpContext, rData []byte, depth int, err error) {
	l.flush()

	if l.cfg.Limit != 0 && l.written.n > l.cfg.Limit {
		return
	}
	memory := scope.MemoryData()
	stack := scope.StackData()

	log := StructLog{
		Pc:                pc,
		Op:                vm.OpCode(op),
		Gas:               gas.Execution,
		GasCost:           cost.Execution,
		MemorySize:        len(memory),
		Depth:             depth,
		RefundCounter:     scope.RefundBeforeOpcode(),
		Err:               err,
		StateGasCost:      cost.State,
		StateGasReservoir: gas.State,
	}
	if l.cfg.EnableMemory {
		log.Memory = memory
	}
	if !l.cfg.DisableStack {
		log.Stack = stack
	}
	if l.cfg.EnableReturnData {
		log.ReturnData = rData
	}
	entry, _ := log.MarshalJSON()
	l.pending = pendingJSONLog{
		data:  entry,
		pc:    pc,
		op:    op,
		depth: depth,
	}
	if err != nil {
		l.flush()
	}
}

func (l *jsonLogger) flush() {
	if l.pending.data == nil {
		return
	}
	entry := l.pending.data
	l.pending.data = nil
	l.encoder.Encode(entry)
}

func (l *jsonLogger) onSystemCallStart(*tracing.VMContext) {
	l.flush()

	// Process no events while in system call.
	hooks := *l.hooks
	*l.hooks = tracing.Hooks{
		OnSystemCallEnd: func() {
			*l.hooks = hooks
		},
	}
}

// OnEnter flushes the parent opcode before any child-frame output.
func (l *jsonLogger) OnEnter(depth int, typ byte, from common.Address, to common.Address, input []byte, gas tracing.Gas, value *big.Int) {
	l.flush()
	l.frames = append(l.frames, gas)

	if !l.callFrames || l.cfg.Limit != 0 && l.written.n > l.cfg.Limit {
		return
	}
	frame := callFrame{
		op:                vm.OpCode(typ),
		From:              from,
		To:                to,
		Gas:               gas.Execution,
		Value:             value,
		StateGasReservoir: gas.State,
	}
	if l.cfg.EnableMemory {
		frame.Input = input
	}
	l.encoder.Encode(frame)
}

func (l *jsonLogger) OnExit(depth int, output []byte, gasLeft tracing.Gas, _ tracing.FrameGasUsage, err error, reverted bool) {
	l.flush()

	var gasUsed uint64
	if n := len(l.frames); n > 0 {
		if entry := l.frames[n-1]; entry.Execution > gasLeft.Execution {
			gasUsed = entry.Execution - gasLeft.Execution
		}
		l.frames = l.frames[:n-1]
	}
	if l.cfg.Limit != 0 && l.written.n > l.cfg.Limit {
		return
	}
	type endLog struct {
		Output  string              `json:"output"`
		GasUsed math.HexOrDecimal64 `json:"gasUsed"`
		Err     string              `json:"error,omitempty"`
	}
	var errMsg string
	if err != nil {
		errMsg = err.Error()
	}
	l.encoder.Encode(endLog{common.Bytes2Hex(output), math.HexOrDecimal64(gasUsed), errMsg})
}

func (l *jsonLogger) OnTxStart(env *tracing.VMContext, tx *types.Transaction, from common.Address) {
	l.flush()
	l.env = env
}

func (l *jsonLogger) OnTxEnd(_ *types.Receipt, _ error) {
	l.flush()
}
