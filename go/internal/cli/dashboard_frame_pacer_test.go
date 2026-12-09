package cli

import (
	"reflect"
	"testing"
	"testing/synctest"
	"time"
)

type pacerFrame struct {
	applied int
	typed   string
}
type pacerModel struct {
	pacer   framePacer
	feed    chan int
	keys    chan rune
	applied []int
	typed   string
	frames  []pacerFrame
	wakeups int
}

func newPacerModel() *pacerModel {
	return &pacerModel{pacer: newFramePacer(frameInterval), feed: make(chan int, 200), keys: make(chan rune, 1)}
}
func (m *pacerModel) frame() {
	now := time.Now()
	if m.pacer.shouldDraw(now) {
		m.frames = append(m.frames, pacerFrame{len(m.applied), m.typed})
		m.pacer.drew(now, now)
	}
}
func (m *pacerModel) key(k rune) {
	m.wakeups++
	m.typed += string(k)
	m.pacer.markUrgent()
	m.dispatch(true, len(m.applied))
}
func (m *pacerModel) dispatch(input bool, before int) {
	if dispatchDashboardFeeds(input, func() {}, func() bool {
		for {
			select {
			case value, ok := <-m.feed:
				if !ok {
					return len(m.applied) > before
				}
				m.applied = append(m.applied, value)
			default:
				return len(m.applied) > before
			}
		}
	}) {
		m.pacer.mark()
	}
}
func (m *pacerModel) wake() bool {
	now := time.Now()
	gate := m.pacer.feedGate(now)
	deferred := m.pacer.deferredFrame(now)
	before := len(m.applied)
	// The Rust select is biased toward keys.
	select {
	case k := <-m.keys:
		m.key(k)
		return true
	default:
	}
	var feed <-chan int
	if gate == nil {
		feed = m.feed
	}
	var gateTimer, deferredTimer <-chan time.Time
	if gate != nil {
		gateTimer = time.After(time.Until(*gate))
	}
	if deferred != nil {
		deferredTimer = time.After(time.Until(*deferred))
	}
	for {
		select {
		case k := <-m.keys:
			m.key(k)
			return true
		case <-gateTimer:
			feed = m.feed
			gateTimer = nil
		case <-deferredTimer:
			goto drain
		case value, ok := <-feed:
			if !ok {
				return false
			}
			m.applied = append(m.applied, value)
			goto drain
		}
	}
drain:
	m.wakeups++
	m.dispatch(false, before)
	return true
}
func TestABurstOfFeedUpdatesSharesPacedFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newPacerModel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer close(m.feed)
			for i := 0; i < 200; i++ {
				m.feed <- i
				time.Sleep(time.Millisecond)
			}
		}()
		for {
			m.frame()
			if !m.wake() {
				break
			}
		}
		m.frame()
		<-done
		want := make([]int, 200)
		for i := range want {
			want[i] = i
		}
		if !reflect.DeepEqual(m.applied, want) {
			t.Fatalf("applied = %v, want %v", m.applied, want)
		}
		bound := 200/int(frameInterval/time.Millisecond) + 2
		if len(m.frames) > bound {
			t.Errorf("%d frames for 200 updates", len(m.frames))
		}
		if m.wakeups > bound {
			t.Errorf("%d wakeups", m.wakeups)
		}
		if len(m.frames) == 0 || m.frames[len(m.frames)-1].applied != 200 {
			t.Errorf("last update did not reach screen: %v", m.frames)
		}
	})
}
func TestAKeyIsDrawnBeforeTheQueuedFeedBacklogIsApplied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newPacerModel()
		m.feed <- 0
		if !m.wake() {
			t.Fatal("feed closed")
		}
		m.frame()
		if !reflect.DeepEqual(m.frames, []pacerFrame{{1, ""}}) {
			t.Fatalf("frames: %v", m.frames)
		}
		for i := 1; i < 100; i++ {
			m.feed <- i
		}
		m.keys <- 'k'
		if !m.wake() {
			t.Fatal("feed closed")
		}
		m.frame()
		if got := m.frames[len(m.frames)-1]; got != (pacerFrame{1, "k"}) {
			t.Fatalf("key frame: %v", got)
		}
		if !m.wake() {
			t.Fatal("feed closed")
		}
		m.frame()
		if got := m.frames[len(m.frames)-1]; got != (pacerFrame{100, "k"}) {
			t.Fatalf("backlog frame: %v", got)
		}
	})
}
func TestAnExpensiveFrameLeavesTheLoopFreeForAsLongAsItTook(t *testing.T) {
	p := newFramePacer(frameInterval)
	start := time.Now()
	ms := func(n int) time.Time { return start.Add(time.Duration(n) * time.Millisecond) }
	p.mark()
	p.drew(start, ms(30))
	p.mark()
	if d := p.deferredFrame(ms(30)); d == nil || !d.Equal(ms(60)) {
		t.Errorf("deferred = %v", d)
	}
	if d := p.feedGate(ms(30)); d == nil || !d.Equal(ms(60)) {
		t.Errorf("gate = %v", d)
	}
	if p.shouldDraw(ms(59)) || !p.shouldDraw(ms(60)) {
		t.Error("incorrect frame deadline")
	}
	p.markUrgent()
	if !p.shouldDraw(ms(31)) {
		t.Error("input waited")
	}
}
func TestInputFramesDoNotHoldBackBackgroundFrames(t *testing.T) {
	p := newFramePacer(frameInterval)
	start := time.Now()
	frames := 0
	for step := 0; step < 40; step++ {
		now := start.Add(time.Duration(5*step) * time.Millisecond)
		p.markUrgent()
		if !p.shouldDraw(now) {
			t.Fatal("key was not drawn at once")
		}
		p.drew(now, now)
		p.mark()
		if p.shouldDraw(now) {
			p.drew(now, now)
			frames++
		}
	}
	if frames < 200/20 {
		t.Errorf("%d background frames", frames)
	}
}
