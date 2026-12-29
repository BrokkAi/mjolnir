package core

import (
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"
)

// spawnGateWait bounds each wait for a step that must not block, so a gate
// that blocks it fails the test instead of hanging the package.
const spawnGateWait = 20 * time.Second

func receiveSpawnGateStep[T any](t *testing.T, step <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-step:
		return value
	case <-time.After(spawnGateWait):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// startWaitingSpawn admits a start that waits until release is called, as a
// start whose working directory is on a share that does not answer does.
func startWaitingSpawn(t *testing.T, gate *spawnGate) (release func(), result <-chan error) {
	t.Helper()
	entered, released := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(released) })
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() {
		done <- gate.start(func() error {
			close(entered)
			<-released
			return nil
		})
	}()
	receiveSpawnGateStep(t, entered, "the waiting start to be admitted")
	return release, done
}

// A start that waits holds up neither other starts nor the refusal of starts
// once sealing begins (#2618). Sealing still returns only after the admitted
// start has, so no process can appear after it.
func TestSpawnGateStartThatWaitsHoldsUpOnlySealing(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var gate spawnGate
	release, waiting := startWaitingSpawn(t, &gate)

	other := exec.Command(exe, "-test.run=^$")
	started := make(chan error, 1)
	go func() { started <- gate.start(other.Start) }()
	if err := receiveSpawnGateStep(t, started, "a start while another start waits"); err != nil {
		t.Fatal(err)
	}
	if err := other.Wait(); err != nil {
		t.Fatal(err)
	}

	sealed := make(chan struct{})
	go func() {
		gate.seal()
		close(sealed)
	}()
	deadline := time.Now().Add(spawnGateWait)
	for !spawnGateIsSealed(&gate) {
		if time.Now().After(deadline) {
			t.Fatal("sealing did not close admission while a start waits")
		}
		time.Sleep(time.Millisecond)
	}
	refused := make(chan error, 1)
	go func() {
		refused <- gate.start(func() error {
			t.Error("a start ran after sealing began")
			return nil
		})
	}()
	if err := receiveSpawnGateStep(t, refused, "the refusal of a start while sealing waits"); err == nil {
		t.Fatal("a start was admitted after sealing began")
	}
	select {
	case <-sealed:
		t.Fatal("sealing returned before the admitted start did")
	default:
	}

	release()
	if err := receiveSpawnGateStep(t, waiting, "the admitted start"); err != nil {
		t.Fatal(err)
	}
	receiveSpawnGateStep(t, sealed, "sealing after the admitted start returned")
}

// Pausing returns only after the starts admitted before it have returned and
// holds later starts until resume, so the checkpoint drain's snapshot is
// stable. The gate then admits and seals again.
func TestSpawnGatePauseWaitsForAdmittedStartsAndHoldsLaterOnes(t *testing.T) {
	var gate spawnGate
	release, waiting := startWaitingSpawn(t, &gate)

	paused := make(chan func(), 1)
	go func() { paused <- gate.pause() }()
	// The waiting start holds no lock, so a held lock is the pause's.
	deadline := time.Now().Add(spawnGateWait)
	for gate.mu.TryLock() {
		gate.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("pause did not hold admission")
		}
		time.Sleep(time.Millisecond)
	}
	ran := make(chan struct{})
	later := make(chan error, 1)
	go func() {
		later <- gate.start(func() error {
			close(ran)
			return nil
		})
	}()
	select {
	case <-paused:
		t.Fatal("pause returned while an admitted start had not")
	default:
	}

	release()
	if err := receiveSpawnGateStep(t, waiting, "the admitted start"); err != nil {
		t.Fatal(err)
	}
	resume := receiveSpawnGateStep(t, paused, "pause after the admitted start returned")
	select {
	case <-ran:
		t.Fatal("a start ran while paused")
	default:
	}
	resume()
	receiveSpawnGateStep(t, ran, "the held start after resume")
	if err := receiveSpawnGateStep(t, later, "the held start's result"); err != nil {
		t.Fatal(err)
	}

	sealed := make(chan struct{})
	go func() {
		gate.seal()
		close(sealed)
	}()
	receiveSpawnGateStep(t, sealed, "sealing with no admitted start")
}

func spawnGateIsSealed(gate *spawnGate) bool {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.sealed
}
