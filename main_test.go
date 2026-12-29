package main

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"cutover/agent"
)

func TestParallelStepsCannotPassTheBudget(t *testing.T) {
	b := &book{path: filepath.Join(t.TempDir(), "spend")}
	b.free = sync.NewCond(&b.mu)
	m := &meter{book: b, budget: 2.5 * agent.WorstCall}
	for range 2 {
		if ok, err := m.reserve(); !ok || err != nil {
			t.Fatal("the budget covers two steps", err)
		}
	}
	third := make(chan bool)
	go func() { ok, _ := m.reserve(); third <- ok }()
	select {
	case <-third:
		t.Fatal("a third step started without money for it")
	case <-time.After(50 * time.Millisecond):
	}
	m.record(func(agent.Call) {})(agent.Call{USD: agent.WorstCall})
	m.release()
	m.record(func(agent.Call) {})(agent.Call{USD: agent.WorstCall})
	m.release()
	if <-third {
		t.Fatal("the money was already spent")
	}
}
