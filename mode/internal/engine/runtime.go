package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

const clearInterruptGrace = 25 * time.Millisecond

// ErrRuntimeClosed indicates that the engine Runtime has been closed.
var ErrRuntimeClosed = errors.New("engine runtime is closed")

// ExecResult represents the outcome of evaluating one turn of JS code.
type ExecResult struct {
	HasResult bool
	Value     any
	Preview   bool
	Truncated bool
	IsNull    bool
	IsUndef   bool
}

// RuntimeOptions configures an engine Runtime.
type RuntimeOptions struct {
	// Modules provides an optional controlled module registry for require(name).
	// When nil, require(name) rejects all module requests without touching the OS filesystem.
	Modules modules.Registry

	// InputLimits bounds nesting depth and estimated byte size for turn inputs,
	// native module exports, host function arguments, and host function return values.
	// Zero values use DefaultMaxInputDepth (32) and DefaultMaxInputBytes (1 MiB).
	InputLimits InputLimits

	// ModuleLimits bounds CommonJS module loading depth, distinct module count,
	// and total source bytes loaded per session. Zero values use package defaults.
	ModuleLimits modules.Limits

	// MaxResultBytes bounds serialized JSON results and preview strings returned
	// from Eval. Zero uses DefaultMaxResultBytes (64 KiB).
	MaxResultBytes int

	// MaxCallStackSize bounds maximum JS function call depth per runtime.
	// Zero or negative values use DefaultMaxCallStackSize (256).
	MaxCallStackSize int

	// OnConsole receives console.log/info/warn/error/debug entries.
	// When set, Runtime does not retain entries in its internal Logs() buffer.
	OnConsole func(entry ConsoleEntry)

	// OnTimerError receives uncaught errors thrown inside setTimeout/setInterval/setImmediate.
	OnTimerError func(err *EvalError)

	// OnUnhandledRejection receives unhandled Promise rejections remaining after a job completes.
	OnUnhandledRejection func(evt PromiseRejectionEvent)
}

// Runtime hosts a single JS execution environment backed by a dedicated EventLoop.
type Runtime struct {
	loop        *EventLoop
	defFn       goja.Value
	varFn       goja.Value
	noResSym    goja.Value
	objectProto *goja.Object
	mapProto    *goja.Object
	setProto    *goja.Object
	mapForEach  goja.Callable
	setForEach  goja.Callable
	dateToISO   goja.Callable
	jsonParseFn goja.Callable
	modLoader   *moduleLoader

	turnSeq   atomic.Int64
	turnLines sync.Map // filename -> userLineCount (int)

	// Loop-goroutine-only state for tracking unhandled rejections within a job.
	pendingRejections []PromiseRejectionEvent
	rejectionTracker  map[*goja.Promise]PromiseRejectionEvent

	onConsole            func(ConsoleEntry)
	onTimerError         func(*EvalError)
	onUnhandledRejection func(PromiseRejectionEvent)

	inputLimits    InputLimits
	maxResultBytes int
	baseCtx        context.Context
	baseCancel     context.CancelFunc
	ctxMu          sync.RWMutex
	activeCtx      context.Context

	logMu  sync.Mutex
	logs   []ConsoleEntry
	closed atomic.Bool
}

const slotBootstrapJS = `(function() {
  const slots = Object.create(null);
  function install(name, slot) {
    Object.defineProperty(globalThis, name, {
      configurable: true,
      enumerable: true,
      get: function() { return slot.value; },
      set: function(v) {
        if (slot.isConst) {
          throw new TypeError("Assignment to constant variable '" + name + "'.");
        }
        slot.value = v;
      }
    });
  }
  function def(name, value, isConst) {
    let slot = slots[name];
    if (!slot) {
      slot = { value: value, isConst: !!isConst };
      slots[name] = slot;
      install(name, slot);
    } else {
      slot.value = value;
      slot.isConst = !!isConst;
      if (!Object.prototype.hasOwnProperty.call(globalThis, name)) {
        install(name, slot);
      }
    }
  }
  function ensureVar(name) {
    if (slots[name]) {
      slots[name].isConst = false;
      if (!Object.prototype.hasOwnProperty.call(globalThis, name)) {
        install(name, slots[name]);
      }
      return;
    }
    if (Object.prototype.hasOwnProperty.call(globalThis, name)) {
      const existing = globalThis[name];
      const slot = { value: existing, isConst: false };
      slots[name] = slot;
      install(name, slot);
      return;
    }
    const slot = { value: undefined, isConst: false };
    slots[name] = slot;
    install(name, slot);
  }
  return { def: def, ensureVar: ensureVar, noResult: Symbol("doro.no_result") };
})()`

// NewRuntime creates and initializes a new JS Runtime and its single-goroutine EventLoop.
func NewRuntime(opts RuntimeOptions) (*Runtime, error) {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	r := &Runtime{
		onConsole:            opts.OnConsole,
		onTimerError:         opts.OnTimerError,
		onUnhandledRejection: opts.OnUnhandledRejection,
		rejectionTracker:     make(map[*goja.Promise]PromiseRejectionEvent),
		inputLimits:          opts.InputLimits.normalize(),
		maxResultBytes:       normalizeMaxResultBytes(opts.MaxResultBytes),
		baseCtx:              baseCtx,
		baseCancel:           baseCancel,
	}

	r.loop = NewEventLoop(EventLoopConfig{
		MaxCallStackSize: opts.MaxCallStackSize,
		OnTimerError: func(err *EvalError) {
			if r.onTimerError != nil {
				r.onTimerError(err)
			}
		},
		OnJobComplete: r.flushUnhandledRejections,
		MapError: func(err error) *EvalError {
			return r.mapRuntimeError("<timer>", err)
		},
		MapRejection: func(reason goja.Value) *EvalError {
			return r.mapRejectedReason("<promise>", reason)
		},
	})

	initErr := make(chan error, 1)
	ok := r.loop.RunOnLoop(func(vm *goja.Runtime) {
		installConsole(vm, r.loop.IsBackgroundExecution, func(entry ConsoleEntry) {
			if r.loop.IsClosing() {
				return
			}
			if r.onConsole != nil {
				r.onConsole(entry)
				return
			}
			r.logMu.Lock()
			r.logs = append(r.logs, entry)
			r.logMu.Unlock()
		})

		// Track per-promise unhandled rejections on the loop goroutine and flush
		// any rejections still unhandled after the current job finishes.
		vm.SetPromiseRejectionTracker(func(p *goja.Promise, op goja.PromiseRejectionOperation) {
			if r.loop.IsClosing() || p == nil {
				return
			}
			if op == goja.PromiseRejectionHandle {
				delete(r.rejectionTracker, p)
				return
			}
			reason := p.Result()
			r.rejectionTracker[p] = PromiseRejectionEvent{
				Handled: false,
				Reason:  safeValueString(reason),
				Err:     r.mapRejectedReason("<promise>", reason),
			}
		})

		if objCtor := vm.Get("Object"); objCtor != nil && !goja.IsUndefined(objCtor) && !goja.IsNull(objCtor) {
			if pVal, ok := safeGetProp(objCtor.ToObject(vm), "prototype"); ok && pVal != nil {
				if pObj, ok := pVal.(*goja.Object); ok {
					r.objectProto = pObj
				}
			}
		}
		if mapCtor := vm.Get("Map"); mapCtor != nil && !goja.IsUndefined(mapCtor) && !goja.IsNull(mapCtor) {
			if pVal, ok := safeGetProp(mapCtor.ToObject(vm), "prototype"); ok && pVal != nil {
				if pObj, ok := pVal.(*goja.Object); ok {
					r.mapProto = pObj
					if fe, ok := safeGetProp(pObj, "forEach"); ok {
						if fn, ok := goja.AssertFunction(fe); ok {
							r.mapForEach = fn
						}
					}
				}
			}
		}
		if setCtor := vm.Get("Set"); setCtor != nil && !goja.IsUndefined(setCtor) && !goja.IsNull(setCtor) {
			if pVal, ok := safeGetProp(setCtor.ToObject(vm), "prototype"); ok && pVal != nil {
				if pObj, ok := pVal.(*goja.Object); ok {
					r.setProto = pObj
					if fe, ok := safeGetProp(pObj, "forEach"); ok {
						if fn, ok := goja.AssertFunction(fe); ok {
							r.setForEach = fn
						}
					}
				}
			}
		}
		if dateCtor := vm.Get("Date"); dateCtor != nil && !goja.IsUndefined(dateCtor) && !goja.IsNull(dateCtor) {
			if pVal, ok := safeGetProp(dateCtor.ToObject(vm), "prototype"); ok && pVal != nil {
				if pObj, ok := pVal.(*goja.Object); ok {
					if iso, ok := safeGetProp(pObj, "toISOString"); ok {
						if fn, ok := goja.AssertFunction(iso); ok {
							r.dateToISO = fn
						}
					}
				}
			}
		}
		if jsonObjVal := vm.Get("JSON"); jsonObjVal != nil && !goja.IsUndefined(jsonObjVal) && !goja.IsNull(jsonObjVal) {
			if parseVal, ok := safeGetProp(jsonObjVal.ToObject(vm), "parse"); ok {
				if parseFn, ok := goja.AssertFunction(parseVal); ok {
					r.jsonParseFn = parseFn
				}
			}
		}

		r.modLoader = newModuleLoader(r, opts.Modules, opts.ModuleLimits)
		_ = vm.Set("require", r.modLoader.makeRequireFunc(vm, nil))

		val, err := vm.RunString(slotBootstrapJS)
		if err != nil {
			initErr <- err
			return
		}
		obj := val.ToObject(vm)
		r.defFn = obj.Get("def")
		r.varFn = obj.Get("ensureVar")
		r.noResSym = obj.Get("noResult")
		initErr <- nil
	})
	if !ok {
		r.Close()
		return nil, errors.New("failed to initialize engine runtime")
	}
	if err := <-initErr; err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func (r *Runtime) flushUnhandledRejections() {
	if len(r.rejectionTracker) == 0 {
		return
	}
	if r.loop.IsClosing() {
		clear(r.rejectionTracker)
		return
	}
	r.pendingRejections = r.pendingRejections[:0]
	for p, evt := range r.rejectionTracker {
		r.pendingRejections = append(r.pendingRejections, evt)
		delete(r.rejectionTracker, p)
	}
	if r.onUnhandledRejection != nil {
		for _, evt := range r.pendingRejections {
			r.onUnhandledRejection(evt)
		}
	}
	r.pendingRejections = r.pendingRejections[:0]
}

// Loop returns the underlying EventLoop.
func (r *Runtime) Loop() *EventLoop {
	return r.loop
}

// Logs returns a snapshot of all captured console entries (when OnConsole is nil).
func (r *Runtime) Logs() []ConsoleEntry {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	out := make([]ConsoleEntry, len(r.logs))
	copy(out, r.logs)
	return out
}

// ClearLogs clears the captured console buffer.
func (r *Runtime) ClearLogs() {
	r.logMu.Lock()
	r.logs = nil
	r.logMu.Unlock()
}

// Eval compiles and evaluates one turn of JS code with per-turn inputs.
// Syntax errors are returned before any JS execution occurs.
func (r *Runtime) Eval(ctx context.Context, code string, inputs map[string]any) (ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.closed.Load() {
		return ExecResult{}, ErrRuntimeClosed
	}

	preparedInputs, err := prepareInputs(inputs, r.inputLimits)
	if err != nil {
		return ExecResult{}, err
	}

	seq := r.turnSeq.Add(1)
	filename := fmt.Sprintf("turn-%d.js", seq)
	compiled, err := CompileTurn(filename, code)
	if err != nil {
		return ExecResult{}, err
	}
	r.turnLines.Store(filename, compiled.LineCount)

	if err := ctx.Err(); err != nil {
		return ExecResult{}, &EvalError{
			Kind:     ErrKindInterrupted,
			Message:  err.Error(),
			Filename: filename,
			Cause:    err,
		}
	}

	r.loop.SetActiveScope(seq)
	defer r.loop.SetActiveScope(0)
	r.setActiveContext(ctx)
	defer r.clearActiveContext()

	type outcome struct {
		res ExecResult
		err error
	}
	doneCh := make(chan outcome, 1)
	sendOutcome := func(out outcome) {
		select {
		case doneCh <- out:
		default:
		}
	}

	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	var interrupted atomic.Bool
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			interrupted.Store(true)
			r.loop.Interrupt(ctx.Err())
		case <-stopWatch:
		}
	}()

	scheduled := r.loop.RunOnLoop(func(vm *goja.Runtime) {
		if !interrupted.Load() {
			r.loop.ClearInterruptIfActive()
		}

		fnVal, err := vm.RunProgram(compiled.Program)
		if err != nil {
			sendOutcome(outcome{err: r.mapRuntimeError(filename, err)})
			return
		}
		fn, ok := goja.AssertFunction(fnVal)
		if !ok {
			sendOutcome(outcome{err: &EvalError{
				Kind:     ErrKindRuntime,
				Message:  "rewritten program did not evaluate to function",
				Filename: filename,
			}})
			return
		}

		jsInputs := r.materializeInputs(vm, preparedInputs)

		retVal, err := fn(goja.Undefined(), jsInputs, r.defFn, r.varFn, r.noResSym)
		if err != nil {
			sendOutcome(outcome{err: r.mapRuntimeError(filename, err)})
			return
		}

		sendResult := func(v goja.Value) {
			res := r.buildResult(vm, v)
			r.flushUnhandledRejections()
			sendOutcome(outcome{res: res})
		}

		if retVal == nil || goja.IsUndefined(retVal) || goja.IsNull(retVal) {
			sendResult(retVal)
			return
		}
		pObj := retVal.ToObject(vm)
		thenVal, ok := safeGetProp(pObj, "then")
		if !ok {
			sendResult(retVal)
			return
		}
		thenFn, ok := goja.AssertFunction(thenVal)
		if !ok {
			sendResult(retVal)
			return
		}

		onFulfilled := vm.ToValue(func(call goja.FunctionCall) goja.Value {
			sendResult(call.Argument(0))
			return goja.Undefined()
		})
		onRejected := vm.ToValue(func(call goja.FunctionCall) goja.Value {
			r.flushUnhandledRejections()
			sendOutcome(outcome{err: r.mapRejectedReason(filename, call.Argument(0))})
			return goja.Undefined()
		})

		if _, err := thenFn(pObj, onFulfilled, onRejected); err != nil {
			sendOutcome(outcome{err: r.mapRuntimeError(filename, err)})
		}
	})

	if !scheduled {
		close(stopWatch)
		<-watchDone
		return ExecResult{}, ErrRuntimeClosed
	}

	finalizeOutcome := func(out outcome) (ExecResult, error) {
		if r.closed.Load() {
			var ev *EvalError
			if errors.As(out.err, &ev) && ev.Kind == ErrKindInterrupted {
				return ExecResult{}, ErrRuntimeClosed
			}
		}
		if out.err != nil && ctx.Err() != nil && errors.Is(out.err, ctx.Err()) {
			if !r.closed.Load() {
				r.clearInterruptSync(clearInterruptGrace)
			}
			return ExecResult{}, &EvalError{
				Kind:     ErrKindInterrupted,
				Message:  ctx.Err().Error(),
				Filename: filename,
				Cause:    ctx.Err(),
			}
		}
		if interrupted.Load() && !r.closed.Load() {
			r.clearInterruptSync(clearInterruptGrace)
		}
		return out.res, out.err
	}

	select {
	case out := <-doneCh:
		close(stopWatch)
		<-watchDone
		return finalizeOutcome(out)

	case <-ctx.Done():
		close(stopWatch)
		<-watchDone
		// Prefer an already-completed successful result if doneCh raced with ctx.Done().
		select {
		case out := <-doneCh:
			if out.err == nil {
				return finalizeOutcome(out)
			}
		default:
		}
		if r.closed.Load() {
			return ExecResult{}, ErrRuntimeClosed
		}
		r.loop.Interrupt(ctx.Err())
		r.clearInterruptSync(clearInterruptGrace)
		return ExecResult{}, &EvalError{
			Kind:     ErrKindInterrupted,
			Message:  ctx.Err().Error(),
			Filename: filename,
			Cause:    ctx.Err(),
		}

	case <-r.baseCtx.Done():
		close(stopWatch)
		<-watchDone
		return ExecResult{}, ErrRuntimeClosed

	case <-r.loop.doneCh:
		close(stopWatch)
		<-watchDone
		return ExecResult{}, ErrRuntimeClosed
	}
}

func (r *Runtime) clearInterruptSync(maxWait time.Duration) {
	if r.closed.Load() || r.loop.IsClosing() {
		return
	}
	cleared := make(chan struct{})
	if r.loop.RunOnLoop(func(*goja.Runtime) {
		r.loop.ClearInterruptIfActive()
		close(cleared)
	}) {
		timer := time.NewTimer(maxWait)
		defer timer.Stop()
		select {
		case <-cleared:
		case <-r.loop.doneCh:
		case <-r.baseCtx.Done():
		case <-timer.C:
		}
	}
}

func (r *Runtime) mapRuntimeError(defaultFile string, err error) *EvalError {
	var intErr *goja.InterruptedError
	if errors.As(err, &intErr) {
		cause := err
		if c, ok := intErr.Value().(error); ok {
			cause = c
		}
		return &EvalError{
			Kind:     ErrKindInterrupted,
			Message:  fmt.Sprint(intErr.Value()),
			Filename: defaultFile,
			Cause:    cause,
		}
	}

	var stackErr *goja.StackOverflowError
	if errors.As(err, &stackErr) {
		frames := r.mapStackFrames(stackErr.Stack())
		msg := safeValueString(stackErr.Value())
		if msg == "" || msg == "undefined" || msg == "[object Object]" {
			msg = "RangeError: Maximum call stack size exceeded"
		} else if !strings.Contains(msg, "RangeError") {
			msg = "RangeError: " + msg
		}
		ev := &EvalError{
			Kind:     ErrKindRuntime,
			Message:  msg,
			Filename: defaultFile,
			Stack:    frames,
			Cause:    stackErr,
		}
		for _, f := range frames {
			if f.Line > 0 {
				ev.Filename = f.Filename
				ev.Line = f.Line
				ev.Column = f.Column
				break
			}
		}
		return ev
	}

	var ex *goja.Exception
	if errors.As(err, &ex) {
		return r.exceptionToEvalError(defaultFile, ex)
	}

	return &EvalError{
		Kind:     ErrKindRuntime,
		Message:  err.Error(),
		Filename: defaultFile,
		Cause:    err,
	}
}

func (r *Runtime) exceptionToEvalError(defaultFile string, ex *goja.Exception) *EvalError {
	frames := r.mapStackFrames(ex.Stack())
	ev := &EvalError{
		Kind:     ErrKindRuntime,
		Message:  safeValueString(ex.Value()),
		Filename: defaultFile,
		Stack:    frames,
		Cause:    ex,
	}
	for _, f := range frames {
		if f.Line > 0 {
			ev.Filename = f.Filename
			ev.Line = f.Line
			ev.Column = f.Column
			break
		}
	}
	return ev
}

func (r *Runtime) mapRejectedReason(defaultFile string, reason goja.Value) *EvalError {
	ev := &EvalError{
		Kind:     ErrKindRuntime,
		Message:  safeValueString(reason),
		Filename: defaultFile,
	}

	if obj, ok := reason.(*goja.Object); ok {
		if exported, ok := safeExport(obj); ok {
			if ex, ok := exported.(*goja.Exception); ok {
				return r.exceptionToEvalError(defaultFile, ex)
			}
			if goErr, ok := exported.(error); ok {
				ev.Cause = goErr
			}
		}
		if ev.Cause == nil {
			if valProp, ok := safeGetProp(obj, "value"); ok && valProp != nil && !goja.IsUndefined(valProp) && !goja.IsNull(valProp) {
				if goErr, ok := valProp.Export().(error); ok {
					ev.Cause = goErr
				}
			}
		}
		if stackVal, ok := safeGetProp(obj, "stack"); ok && stackVal != nil && !goja.IsUndefined(stackVal) && !goja.IsNull(stackVal) {
			frames := r.parseJSStackString(safeValueString(stackVal))
			ev.Stack = frames
			for _, f := range frames {
				if f.Line > 0 {
					ev.Filename = f.Filename
					ev.Line = f.Line
					ev.Column = f.Column
					break
				}
			}
		}
	}
	return ev
}

func (r *Runtime) mapStackFrames(raw []goja.StackFrame) []StackFrame {
	out := make([]StackFrame, 0, len(raw))
	for _, f := range raw {
		pos := f.Position()
		line := pos.Line
		col := pos.Column
		if lineCountAny, ok := r.turnLines.Load(pos.Filename); ok {
			line = mapWrapperLine(line, lineCountAny.(int))
		}
		out = append(out, StackFrame{
			FuncName: f.FuncName(),
			Filename: pos.Filename,
			Line:     line,
			Column:   col,
		})
	}
	return out
}

// parseJSStackString parses goja Error.stack lines like:
//
//	at boom (turn-1.js:3:9(4))
//	at turn-1.js:4:5(8)
func (r *Runtime) parseJSStackString(stackStr string) []StackFrame {
	var frames []StackFrame
	for _, rawLine := range strings.Split(stackStr, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "at ") {
			continue
		}
		rest := strings.TrimPrefix(line, "at ")
		funcName := ""
		loc := rest
		if idx := strings.LastIndex(rest, "("); idx != -1 && strings.HasSuffix(rest, ")") {
			before := strings.TrimSpace(rest[:idx])
			inside := rest[idx+1 : len(rest)-1]
			if strings.Contains(inside, ":") {
				funcName = before
				loc = inside
			} else if pIdx := strings.Index(rest, " ("); pIdx != -1 {
				funcName = strings.TrimSpace(rest[:pIdx])
				loc = rest[pIdx+2 : len(rest)-1]
			}
		}
		if pcIdx := strings.Index(loc, "("); pcIdx != -1 {
			loc = loc[:pcIdx]
		}
		parts := strings.Split(loc, ":")
		if len(parts) < 3 {
			continue
		}
		var ln, col int
		if _, err := fmt.Sscanf(parts[len(parts)-2], "%d", &ln); err != nil {
			continue
		}
		if _, err := fmt.Sscanf(parts[len(parts)-1], "%d", &col); err != nil {
			continue
		}
		fname := strings.Join(parts[:len(parts)-2], ":")
		if lineCountAny, ok := r.turnLines.Load(fname); ok {
			ln = mapWrapperLine(ln, lineCountAny.(int))
		}
		frames = append(frames, StackFrame{
			FuncName: funcName,
			Filename: fname,
			Line:     ln,
			Column:   col,
		})
	}
	return frames
}

// Close terminates the Runtime's EventLoop and releases all timers and goroutines.
// It waits up to a bounded grace window so non-preemptible calls cannot hang shutdown.
// It is safe to call repeatedly.
func (r *Runtime) Close() {
	r.CloseTimeout(defaultTerminateGrace)
}

// CloseTimeout closes the Runtime and waits up to wait for the EventLoop goroutine
// to exit cleanly. It returns true if the loop exited within wait, or false if detached.
func (r *Runtime) CloseTimeout(wait time.Duration) bool {
	r.closed.Store(true)
	if r.baseCancel != nil {
		r.baseCancel()
	}
	if r.loop != nil {
		return r.loop.TerminateTimeout(wait)
	}
	return true
}
