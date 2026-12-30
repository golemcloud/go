// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package tasktest

import (
	"runtime"
	"testing"
	"time"
	"unsafe"
)

//go:linkname taskNew runtime.wasiTaskNew
func taskNew(unsafe.Pointer, func(unsafe.Pointer)) unsafe.Pointer

//go:linkname taskSet runtime.wasiTaskSet
func taskSet(unsafe.Pointer)

//go:linkname taskEnter runtime.wasiTaskEnter
func taskEnter(unsafe.Pointer)

//go:linkname taskClose runtime.wasiTaskClose
func taskClose(unsafe.Pointer)

//go:linkname onIdle runtime.wasiOnIdle
func onIdle(func() bool)

//go:linkname idleWait runtime.wasiIdleWait
func idleWait(int) (unsafe.Pointer, unsafe.Pointer, int64, bool)

//go:linkname advanceTime runtime.wasiAdvanceTime
func advanceTime(unsafe.Pointer, int64)

//go:linkname ownsDomain runtime.wasiTaskOwnsDomain
func ownsDomain(unsafe.Pointer, unsafe.Pointer) bool

//go:linkname domainEnter runtime.wasiDomainEnter
func domainEnter(unsafe.Pointer) unsafe.Pointer

//go:linkname domainExit runtime.wasiDomainExit
func domainExit(unsafe.Pointer)

type task struct {
	owner unsafe.Pointer
	wakes int
}

func newTask(t *testing.T) *task {
	s := new(task)
	s.owner = taskNew(unsafe.Pointer(s), func(p unsafe.Pointer) { (*task)(p).wakes++ })
	t.Cleanup(func() { taskClose(s.owner) })
	return s
}

func (s *task) start(f func()) {
	taskEnter(s.owner)
	taskSet(s.owner)
	go f()
	taskSet(nil)
	s.pump()
}

func (s *task) pump() {
	taskEnter(s.owner)
	idle := make(chan struct{})
	onIdle(func() bool { idle <- struct{}{}; return true })
	<-idle
	onIdle(func() bool { return false })
	taskEnter(nil)
}

func (s *task) deadline() (unsafe.Pointer, int64) {
	for i := 0; ; i++ {
		dom, _, due, ok := idleWait(i)
		if !ok {
			return nil, 0
		}
		if ownsDomain(s.owner, dom) && due != 0 {
			return dom, due
		}
	}
}

func TestFirstTimerChannelWaitWakesOwner(t *testing.T) {
	a, b := newTask(t), newTask(t)
	var timer <-chan time.Time
	park := make(chan struct{})
	a.start(func() { timer = time.After(time.Hour); <-park })
	if _, due := a.deadline(); due != 0 {
		t.Fatal("an unread timer channel must not arm a host wait")
	}
	completed := false
	b.start(func() { <-timer; completed = true })
	if a.wakes == 0 {
		t.Fatal("the first blocking receive did not notify the timer's owner")
	}
	a.pump()
	dom, due := a.deadline()
	if due == 0 || completed {
		t.Fatal("the owner must arm a deadline before the receiver completes")
	}
	advanceTime(dom, due)
	a.pump()
	if b.wakes == 0 {
		t.Fatal("timer delivery did not wake the receiver's owner")
	}
	b.pump()
	if !completed {
		t.Fatal("the blocking receive did not complete at the deadline")
	}
	close(park)
	a.pump()
}

func TestEarlierTimerResetWakesOwner(t *testing.T) {
	a, b := newTask(t), newTask(t)
	var timer *time.Timer
	park := make(chan struct{})
	called, correctOwner := false, false
	a.start(func() {
		timer = time.AfterFunc(time.Hour, func() {
			dom := domainEnter(nil)
			correctOwner = ownsDomain(a.owner, dom)
			domainExit(dom)
			called = true
		})
		<-park
	})
	_, originalDue := a.deadline()
	if originalDue == 0 {
		t.Fatal("the callback timer must have an initial deadline")
	}
	b.start(func() { timer.Reset(0) })
	if a.wakes == 0 {
		t.Fatal("an earlier reset did not notify the timer's owner")
	}
	if called {
		t.Fatal("the callback ran before its owner reentered")
	}
	a.pump()
	if !called {
		dom, due := a.deadline()
		if due == 0 || due >= originalDue {
			t.Fatal("the owner did not refresh the earlier deadline")
		}
		advanceTime(dom, due)
		a.pump()
	}
	if !called || !correctOwner {
		t.Fatal("the callback did not run with its original owner")
	}
	close(park)
	a.pump()
}

func TestEarlierTimerResetAfterDeadlinePostponementWakesOwner(t *testing.T) {
	a, b := newTask(t), newTask(t)
	var timer *time.Timer
	park := make(chan struct{})
	called := false
	a.start(func() {
		timer = time.AfterFunc(4*time.Hour, func() { called = true })
		timer.Reset(time.Hour)
		timer.Reset(3 * time.Hour)
		<-park
	})
	_, originalDue := a.deadline()
	b.start(func() { timer.Reset(2 * time.Hour) })
	if a.wakes == 0 {
		t.Fatal("an earlier reset after postponement did not notify the owner")
	}
	if called {
		t.Fatal("the callback ran before its owner reentered")
	}
	a.pump()
	dom, due := a.deadline()
	if due == 0 || due >= originalDue {
		t.Fatal("the owner did not refresh its postponed deadline")
	}
	advanceTime(dom, due)
	a.pump()
	if !called {
		t.Fatal("the reset callback did not run at the refreshed deadline")
	}
	close(park)
	a.pump()
}

func TestFirstTimerChannelWaitAfterDeadlinePostponementWakesOwner(t *testing.T) {
	a, b := newTask(t), newTask(t)
	var timer <-chan time.Time
	var later *time.Timer
	park := make(chan struct{})
	called := false
	a.start(func() {
		later = time.AfterFunc(4*time.Hour, func() { called = true })
		later.Reset(time.Hour)
		later.Reset(3 * time.Hour)
		timer = time.After(2 * time.Hour)
		<-park
	})
	_, originalDue := a.deadline()
	completed := false
	b.start(func() { <-timer; completed = true })
	if a.wakes == 0 {
		t.Fatal("a first channel wait before the postponed deadline did not notify the owner")
	}
	a.pump()
	dom, due := a.deadline()
	if due == 0 || due >= originalDue || completed {
		t.Fatal("the owner did not arm the channel's earlier deadline")
	}
	advanceTime(dom, due)
	a.pump()
	if b.wakes == 0 {
		t.Fatal("timer delivery did not wake the receiver's owner")
	}
	b.pump()
	if !completed || called {
		t.Fatal("the channel must complete before the postponed callback")
	}
	later.Stop()
	close(park)
	a.pump()
}

func TestRevivedTimerChannelWaitWakesOwner(t *testing.T) {
	a, b := newTask(t), newTask(t)
	var timer <-chan time.Time
	var later []*time.Timer
	park := make(chan struct{})
	a.start(func() {
		for range 3 {
			later = append(later, time.AfterFunc(3*time.Hour, func() {}))
		}
		timer = time.After(time.Hour)
		other := make(chan struct{})
		go func() { close(other) }()
		select {
		case <-timer:
			t.Error("the other channel must win before the timer is due")
		case <-other:
		}
		<-park
	})
	_, originalDue := a.deadline()
	a.wakes = 0
	completed := false
	b.start(func() { <-timer; completed = true })
	if a.wakes == 0 {
		t.Fatal("a revived timer channel did not notify its owner")
	}
	a.pump()
	dom, due := a.deadline()
	if due == 0 || due >= originalDue || completed {
		t.Fatal("the owner did not arm the revived channel's earlier deadline")
	}
	advanceTime(dom, due)
	a.pump()
	b.pump()
	if !completed {
		t.Fatal("the revived timer channel did not deliver at its deadline")
	}
	for _, timer := range later {
		timer.Stop()
	}
	close(park)
	a.pump()
}

func TestDueTimerChannelPollBelongsToReceiver(t *testing.T) {
	a, b := newTask(t), newTask(t)
	var timer <-chan time.Time
	park := make(chan struct{})
	a.start(func() { timer = time.After(0); <-park })
	received := false
	b.start(func() {
		select {
		case <-timer:
			received = true
		default:
		}
	})
	if !received || a.wakes != 0 {
		t.Fatal("an already-due channel must be received without entering its creator")
	}
	close(park)
	a.pump()
}

func TestRootTimerJoinsReceivingTask(t *testing.T) {
	// No component task exists when a package initializer creates a timer.
	timer := time.NewTimer(time.Hour)
	a := newTask(t)
	completed := false
	a.start(func() { <-timer.C; completed = true })
	if _, due := a.deadline(); due == 0 {
		t.Fatal("a root timer has no task to service its deadline")
	}
	timer.Reset(time.Millisecond)
	until := time.Now().Add(time.Second)
	for !completed && time.Now().Before(until) {
		a.pump()
	}
	if !completed {
		t.Fatal("a root timer did not deliver to its receiving task")
	}
}

func TestRootTimerCallbackJoinsPumpingTask(t *testing.T) {
	called, correctOwner := false, false
	var a *task
	timer := time.AfterFunc(time.Hour, func() {
		dom := domainEnter(nil)
		correctOwner = ownsDomain(a.owner, dom)
		domainExit(dom)
		called = true
	})
	a = newTask(t)
	a.start(func() {})
	if _, due := a.deadline(); due == 0 {
		t.Fatal("a root callback has no task to service its deadline")
	}
	timer.Reset(time.Millisecond)
	until := time.Now().Add(time.Second)
	for !called && time.Now().Before(until) {
		a.pump()
	}
	if !called || !correctOwner {
		t.Fatal("a root callback did not run on its pumping task")
	}
}

func TestRootTimerUsesOnlyItsOwnersUnscopedClock(t *testing.T) {
	called := false
	time.AfterFunc(time.Millisecond, func() { called = true })
	a := newTask(t)
	a.start(func() {
		dom := domainEnter(nil)
		until := time.Now().Add(10 * time.Millisecond)
		for time.Now().Before(until) {
			runtime.Gosched()
		}
		if called {
			t.Error("a custom domain advanced the package timer")
		}
		domainExit(dom)
		until = time.Now().Add(10 * time.Millisecond)
		for !called && time.Now().Before(until) {
			runtime.Gosched()
		}
	})
	if !called {
		t.Fatal("unscoped clock reads and yields did not service the package timer")
	}
}

func TestStoppingRootTimerWakesItsInactiveOwner(t *testing.T) {
	timer := time.AfterFunc(time.Hour, func() { t.Error("stopped timer fired") })
	a, b := newTask(t), newTask(t)
	a.start(func() {})
	if _, due := a.deadline(); due == 0 {
		t.Fatal("the root timer did not join its pumping task")
	}
	a.wakes = 0
	b.start(func() {
		if !timer.Stop() {
			t.Error("timer was not pending")
		}
	})
	if a.wakes == 0 {
		t.Fatal("stopping the last timer did not wake its inactive owner")
	}
	a.pump()
	if _, due := a.deadline(); due != 0 {
		t.Fatal("the stopped root timer still has a deadline")
	}
}

func TestLastTimerReceiverLeavingWakesOwner(t *testing.T) {
	a, b := newTask(t), newTask(t)
	var timer <-chan time.Time
	a.start(func() { timer = time.After(time.Hour) })
	gate := make(chan struct{})
	left := false
	b.start(func() {
		select {
		case <-timer:
			t.Error("the timer fired before its deadline")
		case <-gate:
			left = true
		}
	})
	a.pump()
	if _, due := a.deadline(); due == 0 {
		t.Fatal("the receiver did not establish a deadline")
	}
	a.wakes = 0
	close(gate)
	b.pump()
	if !left || a.wakes == 0 {
		t.Fatal("the last receiver leaving did not wake the timer owner")
	}
	a.pump()
	if _, due := a.deadline(); due != 0 {
		t.Fatal("the abandoned timer still has a deadline")
	}
}

func TestRootCallbackServicesItsOwnersTimers(t *testing.T) {
	localFired, finished := false, false
	observed := false
	root := time.AfterFunc(time.Hour, func() {
		until := time.Now().Add(100 * time.Millisecond)
		for !localFired && time.Now().Before(until) {
			runtime.Gosched()
		}
		observed = localFired
		finished = true
	})
	a := newTask(t)
	a.start(func() {
		time.AfterFunc(5*time.Millisecond, func() { localFired = true })
		root.Reset(0)
	})
	until := time.Now().Add(time.Second)
	for !finished && time.Now().Before(until) {
		a.pump()
	}
	if !finished || !observed {
		t.Fatal("the package callback did not service its owner's local timer")
	}
}
