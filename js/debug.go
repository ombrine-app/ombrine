package js

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"weak"

	"browser/js/syntax"
)

// DebugSession identifies one recording on one runtime. Its methods may
// be called from another goroutine and never wait for the interpreter.
type DebugSession struct {
	// BeforePause runs on the interpreter goroutine immediately before
	// publishing a live pause. Set it before starting the session. It
	// may snapshot host data but must never reenter JavaScript.
	BeforePause func()
	// AfterPause runs on the same goroutine before returning control to
	// JavaScript, even on timeout or interruption. The host can exclude
	// this wait from the current task's unresponsive-page timer.
	AfterPause func(time.Duration)

	points  atomic.Pointer[debugPointSet]
	stopped atomic.Bool
	pause   atomic.Pointer[debugPause]
}

// Stopped reports whether Stop, an interruption or a pause timeout
// has terminated this session.
func (s *DebugSession) Stopped() bool { return s.stopped.Load() }

// Stop ends capture while keeping the steps available for review.
func (s *DebugSession) Stop() {
	s.stopped.Store(true)
	s.Continue("resume")
}

// DebugStep contains no live JavaScript values. Line and Column are
// one-based, with columns measured in UTF-16 code units.
type DebugStep struct {
	Source, Stack, Arguments string
	Debugger                 bool
	Reason                   string       // "line", "debugger", "exception" or "" for ordinary steps
	Exception                string       // bounded message for exception stops
	Frames                   []DebugFrame // top first, available via Paused only
	Locals                   []DebugLocal // top frame, live pauses only
	Name                     string
	Line, Column             int
	SourceID                 [32]byte
	Sequence, Hits           uint64 // step number and breakpoint hits in this session
}

const (
	debugInstructions = 100_000
	debugMaxName      = 2048
	debugMaxText      = 512 << 10
	debugMaxSteps     = 64
	debugMaxSources   = 128
)

// DebugSourceID identifies a complete classic script by its execution name
// and original text. Scripts outside the inspector's limits have no ID (zero).
func DebugSourceID(name, text string) [32]byte {
	return debugSourceID(name, text, false)
}

// DebugModuleSourceID identifies a complete module. A classic script with
// the same name and text has a separate identity.
func DebugModuleSourceID(name, text string) [32]byte {
	return debugSourceID(name, text, true)
}

func debugSourceID(name, text string, module bool) [32]byte {
	if len(name) > debugMaxName || len(text) > debugMaxText {
		return [32]byte{}
	}
	length := uint32(len(name))
	if module {
		length |= 1 << 31 // the name limit leaves this bit free for the goal
	}
	h := sha256.New()
	h.Write(binary.LittleEndian.AppendUint32(nil, length))
	h.Write([]byte(name))
	h.Write([]byte(text))
	var id [32]byte
	h.Sum(id[:0])
	return id
}

func (fc *FuncCode) debugSourceID() [32]byte {
	return debugSourceID(fc.source.Name, fc.source.Text, fc.module != nil)
}

type debugRecording struct {
	session         *DebugSession
	waiting         bool
	live            bool
	mode            string
	remaining       int
	steps           []DebugStep
	last            weak.Pointer[FuncCode] // do not retain discarded scripts
	depth, line, pc int
	targetID        [32]byte
	targetLine      int
	point           *debugBreakpoint
	sequence, hits  uint64
	ids             map[weak.Pointer[syntax.Source]][32]byte
	current         weak.Pointer[syntax.Source]
	currentID       [32]byte
}

// StartDebugTrace records up to 64 line changes, optionally starting at
// the next debugger statement. Waiting adds no work to ordinary opcodes.
func (rt *Runtime) StartDebugTrace(s *DebugSession, wait bool) {
	if s == nil || s.stopped.Load() {
		return
	}
	rt.debug = &debugRecording{session: s, waiting: wait, remaining: debugInstructions}
	rt.setTracing(!wait)
}

// StartDebugLine searches up to 100,000 instructions in at most 128
// scripts for the first execution of a source line. A hit starts a normal
// trace with a fresh instruction budget. A miss leaves an empty trace.
func (rt *Runtime) StartDebugLine(s *DebugSession, id [32]byte, line int) {
	if s == nil || s.stopped.Load() || id == [32]byte{} || line < 1 {
		return
	}
	rt.debug = &debugRecording{session: s, remaining: debugInstructions, targetID: id, targetLine: line}
	rt.setTracing(true)
}

// Keep source identity local to the recording. Weak keys avoid retaining
// scripts, and repeated execution in the same source skips the map lookup.
func (d *debugRecording) sourceID(fc *FuncCode) [32]byte {
	src := fc.source
	if d.current.Value() == src {
		return d.currentID
	}
	d.current = weak.Make(src)
	id, ok := d.ids[d.current]
	if !ok {
		if d.ids == nil {
			d.ids = make(map[weak.Pointer[syntax.Source]][32]byte)
		}
		id = fc.debugSourceID()
		// A breakpoint can outlive any number of page callbacks. Make
		// room for new scripts so a busy page needn't hash every call
		// once the first 128 identities have been seen. For one-shot
		// searches the size is also a limit on scripts examined.
		if d.point != nil && len(d.ids) >= debugMaxSources {
			clear(d.ids)
		}
		if len(d.ids) < debugMaxSources {
			d.ids[d.current] = id
		}
	}
	d.currentID = id
	return id
}

// DebugTrace returns a snapshot for the requesting session only.
func (rt *Runtime) DebugTrace(s *DebugSession) (steps []DebugStep, active bool) {
	d := rt.debug
	if d == nil || d.session != s {
		return nil, false
	}
	steps = slices.Clone(d.steps)
	for i := range steps {
		steps[i].Locals = slices.Clone(steps[i].Locals)
	}
	return steps, (rt.tracing || d.waiting) && !s.stopped.Load()
}

// Superinstructions retain all the original operands and suffix opcodes.
// While tracing, dispatch their first operation alone so a following
// operation on another source line has its own stop. Never rewrite shared
// code or change the positions used for ordinary exception reporting.
var debugOpcode = func() (ops [numOps]int32) {
	for i := range ops {
		ops[i] = int32(i)
	}
	for pair, fused := range fusedOps {
		ops[fused] = pair[0]
	}
	// All longer sequences recognized by multiFuse start with getlocal.
	for op := opFLocalGetElem; op <= opFDecLocal; op++ {
		ops[op] = opGetLocal
	}
	return
}()

func (vm *vm) debugStep(f *frame, pc int) {
	rt := vm.rt
	d := rt.debug
	if d.session.stopped.Load() {
		rt.setTracing(false)
		d.waiting = false
		return
	}
	fc := f.code
	if d.point != nil && d.remaining == 0 {
		// Exhausting a step's instruction budget ends the step, not
		// the user's breakpoint. Keep listening in this same callback.
		rt.rearmBreakpoint(d)
	}
	reason := ""
	if d.point != nil {
		reason = d.point.visit(vm, d, f, pc)
		if d.mode == "" && reason == "" {
			return
		}
	}
	if d.point == nil || d.mode != "" {
		d.remaining--
		if d.remaining == 0 && d.point == nil {
			rt.setTracing(false)
		}
	}
	if fc.source == nil {
		return
	}
	if d.targetLine != 0 && d.sourceID(fc) != d.targetID {
		if len(d.ids) >= debugMaxSources {
			rt.setTracing(false)
		}
		return
	}
	depth := len(vm.frames)
	// An explicit breakpoint still takes priority while stepping.
	if reason == "" && (d.mode == "over" && depth > d.depth || d.mode == "out" && depth >= d.depth) {
		return
	}
	line, col := fc.position(pc)
	if d.targetLine != 0 {
		if line != d.targetLine {
			return
		}
		d.targetLine = 0
		d.remaining = debugInstructions - 1
		rt.setTracing(true)
	}
	marker := fc.code[pc] == opDebugger
	same := d.last.Value() == fc && d.depth == depth && d.line == line && pc > d.pc
	d.pc = pc
	if same && !marker && reason == "" {
		return
	}
	if d.live && d.point == nil && d.sequence == 0 {
		reason = "line"
		if marker && d.targetID == [32]byte{} {
			reason = "debugger"
		}
	}
	vm.recordDebugStep(d, f, pc, line, col, reason, "")
}

func (vm *vm) recordDebugStep(d *debugRecording, f *frame, pc, line, col int, reason, exception string) {
	rt, fc := vm.rt, f.code
	d.last, d.depth, d.line, d.pc = weak.Make(fc), len(vm.frames), line, pc
	d.sequence++
	if d.point != nil && reason != "" {
		d.hits++
	}

	step := DebugStep{
		Sequence: d.sequence, Hits: d.hits,
		Source: debugSource(fc, pc), Debugger: fc.code[pc] == opDebugger,
		Reason: reason, Exception: exception, Arguments: vm.debugArguments(f),
		Name:     strings.Clone(fc.source.Name[:min(len(fc.source.Name), debugMaxName)]),
		SourceID: d.sourceID(fc), Line: line, Column: col,
	}
	vm.debugStack(d, &step, pc)
	if d.live {
		d.waiting = false
		d.mode = rt.awaitDebugger(d.session, step)
		// Keep the full stack of bindings only while paused.
		step.Frames = nil
		rt.setTracing(d.mode != "resume" && !d.session.stopped.Load())
		d.remaining = debugInstructions
		if d.mode == "resume" && d.point != nil {
			rt.rearmBreakpoint(d)
		}
	}
	// Recording is finite. A persistent breakpoint keeps a sliding
	// history, so a busy event handler cannot grow the retained data.
	if len(d.steps) == debugMaxSteps {
		d.steps = d.steps[:copy(d.steps, d.steps[1:])]
	}
	d.steps = append(d.steps, step)
	if len(d.steps) == debugMaxSteps && d.point == nil {
		rt.setTracing(false)
	}
}

// Bound the scan even for a minified script on a single line.
func debugSource(fc *FuncCode, key int) string {
	src := fc.source.Text
	at := min(max(0, fc.sourceOffsetAt(key)), len(src))
	start, end := max(0, at-160), min(len(src), at+240)
	for start < at && !utf8.RuneStart(src[start]) {
		start++
	}
	for end > at && end < len(src) && !utf8.RuneStart(src[end]) {
		end--
	}
	left, right := src[start:at], src[at:end]
	const breaks = "\n\r\u2028\u2029"
	if i := strings.LastIndexAny(left, breaks); i >= 0 {
		_, size := utf8.DecodeRuneInString(left[i:])
		left = left[i+size:]
	}
	if i := strings.IndexAny(right, breaks); i >= 0 {
		right = right[:i]
	}
	return strings.Clone(strings.ToValidUTF8(left+right, "�"))
}

// An inline JS call saves the return address. For a reentrant call
// through native code the caller still points at the current instruction.
func (vm *vm) debugCallerKey(i int) int {
	f := &vm.frames[i]
	if !vm.frames[i+1].entry {
		return int(f.pc) - 1
	}
	return f.code.positionKey(int(f.pc))
}

func (vm *vm) debugStack(d *debugRecording, step *DebugStep, key int) {
	depth := len(vm.frames)
	var stack strings.Builder
	capture := debugPreviewCapture{vm: vm, remaining: debugPreviewNodes / 2}
	for i := depth - 1; i >= 0 && i >= depth-12; i-- {
		fr := &vm.frames[i]
		code := fr.code
		if code == nil || code.source == nil {
			continue
		}
		pos := key
		if i < depth-1 {
			pos = vm.debugCallerKey(i)
		}
		ln, col := code.position(pos)
		if stack.Len() > 0 {
			stack.WriteByte('\n')
		}
		name := code.name
		if name == "" {
			name = "(anonymous)"
		}
		name = name[:min(len(name), 96)]
		stack.WriteString(strconv.Quote(name))
		stack.WriteString("  ")
		file := code.source.Name
		stack.WriteString(strconv.Quote(file[:min(len(file), 256)]))
		stack.WriteString(":" + strconv.Itoa(ln) + ":" + strconv.Itoa(col))
		if d.live {
			frame := DebugFrame{Function: strings.Clone(name), Line: ln, Column: col}
			frame.Locals, frame.Previews = vm.debugLocals(fr, pos, &capture)
			if i == depth-1 {
				frame.Source, frame.Name, frame.SourceID, frame.Arguments = step.Source, step.Name, step.SourceID, step.Arguments
				step.Locals = frame.Locals
			} else {
				frame.Name = strings.Clone(file[:min(len(file), debugMaxName)])
				frame.SourceID = d.sourceID(code)
				frame.Source = debugSource(code, pos)
				frame.Arguments = vm.debugArguments(fr)
			}
			step.Frames = append(step.Frames, frame)
		}
	}
	step.Stack = stack.String()
}

// Avoid inspecting object properties or flattening unbounded strings.
func (vm *vm) debugArguments(f *frame) string {
	var args []string
	for j := 0; j < min(8, int(f.argc)); j++ {
		args = append(args, vm.debugValue(vm.stack[int(f.base)+j]))
	}
	if f.argc > 8 {
		args = append(args, "…")
	}
	return "(" + strings.Join(args, ", ") + ")"
}

func (vm *vm) debugValue(v Value) string {
	var a string
	switch v.kind {
	case KindString:
		a = "String(…)"
		if v.str().Len() <= 128 {
			a = strconv.Quote(v.str().GoString())
		}
	case KindObject:
		a = "Object"
	case KindSymbol:
		a = "Symbol"
	case kindEmpty:
		a = "<uninitialized>"
	case KindBigInt:
		a = "BigInt"
	default:
		a = Inspect(vm.rt, v)
	}
	return a
}

// ClearDebugTrace drops the recording if it still belongs to s.
func (rt *Runtime) ClearDebugTrace(s *DebugSession) {
	if rt.debug != nil && rt.debug.session == s {
		rt.setTracing(false)
		rt.debug = nil
	}
}
