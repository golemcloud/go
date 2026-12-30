// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package runtime

import "unsafe"

// A wasiTask is a component-model task. Only its goroutines may run while
// the embedding async scheduler has entered that task. Goroutines made ready
// by another task wait here until their owner reenters the component.
type wasiTask struct {
	ctx      unsafe.Pointer
	wake     func(unsafe.Pointer)
	runnable gQueue
	live     int
	domain   *wasiDomain
	closed   bool
}

var wasiActiveTask *wasiTask

// wasiTaskNew creates a task with its own root runtime domain. The wake hook
// runs on the system stack and must not allocate, block or grow the stack.
//
//go:linkname wasiTaskNew
func wasiTaskNew(ctx unsafe.Pointer, wake func(unsafe.Pointer)) unsafe.Pointer {
	t := &wasiTask{ctx: ctx, wake: wake}
	t.domain = (*wasiDomain)(wasiDomainEnter(nil))
	t.domain.task = t
	getg().m.curg.wasiDom = t.domain.parent
	return unsafe.Pointer(t)
}

// wasiTaskSet assigns the calling goroutine to a task. Async export
// controllers stay unassigned; they temporarily assign themselves while
// starting an export's first goroutine.
//
//go:linkname wasiTaskSet
func wasiTaskSet(task unsafe.Pointer) {
	gp := getg().m.curg
	if gp.wasiTask != nil {
		gp.wasiTask.live--
	}
	t := (*wasiTask)(task)
	gp.wasiTask = t
	gp.wasiDom = nil
	if t != nil {
		t.live++
		gp.wasiDom = t.domain
	}
}

// wasiTaskEnter enables a task's goroutines, including work that another
// task made ready. Passing nil leaves application scheduling disabled.
//
//go:linkname wasiTaskEnter
func wasiTaskEnter(task unsafe.Pointer) {
	t := (*wasiTask)(task)
	wasiActiveTask = t
	if t != nil {
		systemstack(func() {
			pp := getg().m.p.ptr()
			for !t.runnable.empty() {
				runqput(pp, t.runnable.pop(), false)
			}
		})
	}
}

//go:linkname wasiTaskLive
func wasiTaskLive(task unsafe.Pointer) int {
	return (*wasiTask)(task).live
}

//go:linkname wasiTaskRunnable
func wasiTaskRunnable(task unsafe.Pointer) bool {
	return !(*wasiTask)(task).runnable.empty()
}

//go:linkname wasiTaskOwnsDomain
func wasiTaskOwnsDomain(task, dom unsafe.Pointer) bool {
	return (*wasiDomain)(dom).task == (*wasiTask)(task)
}

// wasiTaskClose releases a task's domains after its last goroutine exits, or
// when an unfinished export fails to produce a result. Code left behind by a
// failed export cannot resume under a different task.
//
//go:linkname wasiTaskClose
func wasiTaskClose(task unsafe.Pointer) {
	t := (*wasiTask)(task)
	if !t.runnable.empty() {
		throw("closing a runnable WASI task")
	}
	t.closed = true
	gp := getg().m.curg
	dom := gp.wasiDom
	for i := len(wasiDomains) - 1; i >= 0; i-- {
		if d := wasiDomains[i]; d.task == t {
			if d == &wasiRootDomain {
				// The root outlives tasks. A dormant package timer can be
				// activated and adopted by a later receiver.
				d.task = nil
			} else {
				wasiDomainExit(unsafe.Pointer(d))
			}
		}
	}
	gp.wasiDom = dom
}

func wasiTaskForChild(parent *g, fn *funcval) *wasiTask {
	if wasiRuntimeGoroutine(fn) {
		return nil
	}
	t := parent.wasiTask
	if parent != parent.m.curg {
		t = nil
		if wasiFiring {
			if d := wasiDomainOf(wasiFiringDom); d != nil {
				t = d.task
			}
		}
	}
	if t != nil {
		t.live++
	}
	return t
}

// wasiWakeTimerOwner refreshes the host wait when another task changes an
// inactive owner's heap. Netpoll's lower bounds may precede the host wait's
// actual deadline, so they cannot decide whether to notify the owner. No
// goroutine need be runnable yet; the embedding scheduler coalesces these
// notifications. The hook has the same system-stack contract as task wakeups.
func wasiWakeTimerOwner(timer *timer) {
	if d := wasiDomainOf(timer.wasiDom); d != nil {
		if t := d.task; t != nil && !t.closed && t != wasiActiveTask {
			systemstack(func() { t.wake(t.ctx) })
		}
	}
}

// wasiTaskDefer runs with a P held. The G stays runnable, as with disabled
// user scheduling, but belongs only to its owner's queue until task entry.
func wasiTaskDefer(gp *g) bool {
	t := gp.wasiTask
	if t == nil {
		return false
	}
	if t.closed {
		throw("goroutine resumed after its WASI task closed")
	}
	if t == wasiActiveTask {
		return false
	}
	first := t.runnable.empty()
	t.runnable.pushBack(gp)
	if first {
		t.wake(t.ctx)
	}
	return true
}
