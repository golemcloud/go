// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package tasktest

import (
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
