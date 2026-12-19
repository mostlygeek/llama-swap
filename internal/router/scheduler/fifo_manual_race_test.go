package scheduler

import (
	"sync"
	"testing"
)

type fifoEventLoop struct {
	events chan func()
	done   chan struct{}
}

func startFIFOEventLoop(s *FIFO) *fifoEventLoop {
	loop := &fifoEventLoop{events: make(chan func()), done: make(chan struct{})}
	go func() {
		defer close(loop.done)
		for fn := range loop.events {
			fn()
		}
	}()
	return loop
}
func (l *fifoEventLoop) do(fn func()) {
	done := make(chan struct{})
	l.events <- func() { defer close(done); fn() }
	<-done
}
func (l *fifoEventLoop) close() { close(l.events); <-l.done }

func manualRaceFixture(t *testing.T) (*FIFO, *fakePlacementEffects, *fifoEventLoop, HandlerReq, HandlerReq) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	m := s.placement.cfg.Models["m"]
	m.MaxReplicas = 1
	s.placement.cfg.Models["m"] = m
	loop := startFIFOEventLoop(s)
	first := reqCh("m")
	first.RequestID = "race-active"
	first.Revision = 1
	second := reqCh("m")
	second.RequestID = "race-queued"
	second.Revision = 1
	loop.do(func() { s.OnRequest(first); completeReplicaLoad(t, s, f, "m"); s.OnRequest(second) })
	if len(s.queued) != 1 {
		t.Fatalf("setup queue=%d", len(s.queued))
	}
	t.Cleanup(loop.close)
	return s, f, loop, first, second
}

func TestFIFO_Manual_ReassignRacesDispatch(t *testing.T) {
	s, _, loop, first, second := manualRaceFixture(t)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		loop.do(func() { _, _ = s.ReassignPlacementRequest(second.RequestID, 1, "m", "", nil) })
	}()
	go func() {
		defer wg.Done()
		loop.do(func() { s.OnServeDone(ServeDoneEvent{ModelID: "m", RequestID: first.RequestID}) })
	}()
	wg.Wait()
	queueLen := 0
	loop.do(func() { queueLen = len(s.queued) })
	if queueLen > 1 {
		t.Fatalf("request duplicated during dispatch race: %d", queueLen)
	}
}

func TestFIFO_Manual_ReassignRacesCancel(t *testing.T) {
	s, _, loop, _, second := manualRaceFixture(t)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		loop.do(func() { _, _ = s.ReassignPlacementRequest(second.RequestID, 1, "other", "", nil) })
	}()
	go func() { defer wg.Done(); loop.do(func() { s.OnCancel(second) }) }()
	wg.Wait()
	reserved := map[string]int{}
	loop.do(func() {
		s.OnServeDone(ServeDoneEvent{ModelID: "m", RequestID: "race-active"})
		reserved["m"], reserved["other"] = s.reserved["m"], s.reserved["other"]
	})
	if reserved["m"] != 0 || reserved["other"] != 0 {
		t.Fatalf("cancel/reassign leaked reservations: %v", reserved)
	}
}
