package sessionruntime

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestLiveSyncProgressWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		req     core.RelayRequest
		reply   core.RelayResponsePayload
		trickle bool
	}{
		{"prepare", core.RelayRequestPrepareSync{}, core.RelayResponsePayloadSyncPrepared{PrepareID: strings.Repeat("p", 100)}, true},
		{"range", core.RelayRequestReadSyncRange{Len: 75}, core.RelayResponsePayloadSyncRange{Data: strings.Repeat("a", 100)}, true},
		{"prepare-at-once", core.RelayRequestPrepareSync{}, core.RelayResponsePayloadSyncPrepared{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clientEnd, worker := net.Pipe()
				client := duplexRelayClient(clientEnd, "test")
				client.requestTimeout = time.Second
				done := make(chan error, 1)
				go func() {
					defer worker.Close()
					req, err := readRequestFrame(bufio.NewReader(worker))
					if err != nil {
						done <- err
						return
					}
					response := core.RelayResponseEnvelope{RequestID: req.RequestID, ProtocolVersion: req.ProtocolVersion}
					for step := uint64(1); step <= 5; step++ {
						time.Sleep(750 * time.Millisecond)
						response.Body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadLiveSyncProgress{Step: step, Phase: "read"}}
						if err = writeResponseFrame(worker, response); err != nil {
							done <- err
							return
						}
					}
					response.Body = core.RelayResponseBodyOk{Payload: tc.reply}
					if tc.trickle {
						frame, e := core.SerdeJSON(response)
						if e != nil {
							done <- e
							return
						}
						frame = append(frame, '\n')
						// The last progress frame announces the reply's size,
						// which makes its bytes progress while they trickle.
						announcement := core.RelayResponseEnvelope{RequestID: req.RequestID, ProtocolVersion: req.ProtocolVersion,
							Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadLiveSyncProgress{Step: 6, Phase: "reply", ReplyBytes: uint64(len(frame))}}}
						if e = writeResponseFrame(worker, announcement); e != nil {
							done <- e
							return
						}
						for len(frame) > 0 {
							n := 20
							if n > len(frame) {
								n = len(frame)
							}
							time.Sleep(750 * time.Millisecond)
							if _, e = worker.Write(frame[:n]); e != nil {
								done <- e
								return
							}
							frame = frame[n:]
						}
						done <- nil
						return
					}
					done <- writeResponseFrame(worker, response)
				}()
				start := time.Now()
				_, err := client.Call(context.Background(), tc.req)
				if err != nil {
					t.Fatal(err)
				}
				if time.Since(start) <= 3*time.Second {
					t.Fatal("call did not exceed three windows")
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				client.Close()
				synctest.Wait()
			})
		})
	}
}

func TestLiveSyncProgressStallAndLegacy(t *testing.T) {
	for _, version := range []uint32{116, core.RelayLiveSyncProgressProtocol} {
		t.Run(fmtVersion(version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clientEnd, worker := net.Pipe()
				client := duplexRelayClientAt(clientEnd, "test", version)
				client.requestTimeout = 15 * time.Second
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer worker.Close()
					_, err := readRequestFrame(bufio.NewReader(worker))
					if err != nil {
						return
					}
					for {
						time.Sleep(5 * time.Second)
						if _, err = worker.Write([]byte(" ")); err != nil {
							return
						}
					}
				}()
				start := time.Now()
				_, err := client.Call(context.Background(), core.RelayRequestPrepareSync{})
				if version == 116 {
					if err == nil || !strings.Contains(err.Error(), "timed out after 15") || time.Since(start) != 15*time.Second {
						t.Fatalf("legacy deadline: %v at %s", err, time.Since(start))
					}
				} else if err == nil || !strings.Contains(err.Error(), "made no progress for 15") || time.Since(start) != 15*time.Second {
					// Dripped bytes are not progress for a PrepareSync.
					t.Fatalf("inactivity window: %v at %s", err, time.Since(start))
				}
				client.Close()
				<-done
				synctest.Wait()
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		c := duplexRelayClient(a, "test")
		c.requestTimeout = time.Second
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer b.Close()
			_, _ = readRequestFrame(bufio.NewReader(b))
			var p [1]byte
			_, _ = b.Read(p[:])
		}()
		_, err := c.Call(context.Background(), core.RelayRequestReleaseSync{})
		if err == nil || !strings.Contains(err.Error(), "made no progress") {
			t.Fatalf("stall: %v", err)
		}
		// The worker sees EOF from the stall itself, before the owner closes
		// the client: that is what lets it release its sync permit.
		<-done
		_, next := c.Call(context.Background(), core.RelayRequestReleaseSync{})
		if next == nil || !strings.Contains(next.Error(), err.Error()) {
			t.Fatalf("abandoned: %v", next)
		}
		c.Close()
		synctest.Wait()
	})
	// A cancelled live-sync call frees the worker the same way.
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		c := duplexRelayClient(a, "test")
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer b.Close()
			_, _ = readRequestFrame(bufio.NewReader(b))
			var p [1]byte
			_, _ = b.Read(p[:])
		}()
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(3*time.Second, cancel)
		if _, err := c.Call(ctx, core.RelayRequestPrepareSync{}); err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("cancel: %v", err)
		}
		<-done
		c.Close()
		synctest.Wait()
	})
}
func fmtVersion(v uint32) string {
	if v == 116 {
		return "legacy"
	}
	return "current"
}

func TestLiveSyncProgressProtocolErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		version   uint32
		req       core.RelayRequest
		duplicate bool
	}{{"legacy", 116, core.RelayRequestPrepareSync{}, false}, {"other", core.RelayLiveSyncProgressProtocol, core.RelayRequestReleaseSync{}, false}, {"duplicate", core.RelayLiveSyncProgressProtocol, core.RelayRequestPrepareSync{}, true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				c := duplexRelayClientAt(a, "test", tc.version)
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer b.Close()
					req, e := readRequestFrame(bufio.NewReader(b))
					if e != nil {
						return
					}
					r := core.RelayResponseEnvelope{RequestID: req.RequestID, ProtocolVersion: req.ProtocolVersion, Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadLiveSyncProgress{Step: 1, Phase: "x"}}}
					if writeResponseFrame(b, r) == nil && tc.duplicate {
						_ = writeResponseFrame(b, r)
					}
				}()
				_, err := c.Call(context.Background(), tc.req)
				if err == nil || !strings.Contains(err.Error(), "live_sync_progress") {
					t.Fatalf("error: %v", err)
				}
				_, err = c.Call(context.Background(), tc.req)
				if err == nil || !strings.Contains(err.Error(), "abandoned") {
					t.Fatalf("next: %v", err)
				}
				c.Close()
				<-done
				synctest.Wait()
			})
		})
	}
}

func TestLiveSyncLegacyNormalReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		c := duplexRelayClientAt(a, "test", 116)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer b.Close()
			req, e := readRequestFrame(bufio.NewReader(b))
			if e == nil {
				_ = writeResponseFrame(b, core.RelayResponseEnvelope{RequestID: req.RequestID, ProtocolVersion: req.ProtocolVersion, Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSyncReleased{}}})
			}
		}()
		_, err := c.Call(context.Background(), core.RelayRequestReleaseSync{})
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
		<-done
		synctest.Wait()
	})
}

// Bytes are progress only as the reply a range read asked for: a peer that
// drips bytes past that size, or drips them during a PrepareSync, still hits
// the inactivity bound.
func TestLiveSyncProgressDrippedBytesBeyondTheReplyStall(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  core.RelayRequest
	}{
		{"range", core.RelayRequestReadSyncRange{Len: 3}},
		{"prepare", core.RelayRequestPrepareSync{}},
	} {
		for _, announced := range []bool{false, true} {
			name := tc.name
			if announced {
				name += "-announced"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					clientEnd, worker := net.Pipe()
					client := duplexRelayClient(clientEnd, "test")
					client.requestTimeout = time.Second
					done := make(chan struct{})
					go func() {
						defer close(done)
						defer worker.Close()
						req, err := readRequestFrame(bufio.NewReader(worker))
						if err != nil {
							return
						}
						if announced {
							// A 40-byte reply is announced; the drip runs past it.
							announcement := core.RelayResponseEnvelope{RequestID: req.RequestID, ProtocolVersion: req.ProtocolVersion,
								Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadLiveSyncProgress{Step: 1, Phase: "reply", ReplyBytes: 40}}}
							if writeResponseFrame(worker, announcement) != nil {
								return
							}
						}
						// Whitespace, one byte per half window, never a frame.
						for {
							time.Sleep(500 * time.Millisecond)
							if _, err := worker.Write([]byte{' '}); err != nil {
								return
							}
						}
					}()
					start := time.Now()
					_, err := client.Call(context.Background(), tc.req)
					if err == nil || !strings.Contains(err.Error(), "made no progress") {
						t.Fatalf("dripped bytes: %v", err)
					}
					// Unannounced bytes never count; announced ones count up to 40.
					if elapsed := time.Since(start); elapsed > time.Minute {
						t.Fatalf("the drip held the call for %s", elapsed)
					}
					client.Close()
					<-done
					synctest.Wait()
				})
			})
		}
	}
}

// Uploading a large PrepareSync request over a slow link is progress: the
// worker cannot answer before it has the whole request (#1870).
func TestLiveSyncProgressSlowRequestUploadIsProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clientEnd, worker := net.Pipe()
		client := duplexRelayClient(clientEnd, "test")
		client.requestTimeout = time.Second
		known := make([]core.KnownFile, 0, 4096)
		for n := range 4096 {
			path := fmt.Sprintf("native/%04d/%s", n, strings.Repeat("k", 200))
			known = append(known, core.KnownFile{Path: path, SyncType: core.SyncTypeWholeFile, State: core.KnownFileStateWhole{Sha256: strings.Repeat("0", 64)}})
		}
		done := make(chan error, 1)
		go func() {
			defer worker.Close()
			// Take the request 32 KiB per 400 ms, one 64 KiB write per 0.8 s, about 15 windows in all.
			reader := bufio.NewReaderSize(slowReader{worker, 32 * 1024, 400 * time.Millisecond}, 64*1024)
			req, err := readRequestFrame(reader)
			if err != nil {
				done <- err
				return
			}
			done <- writeResponseFrame(worker, core.RelayResponseEnvelope{RequestID: req.RequestID, ProtocolVersion: req.ProtocolVersion,
				Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSyncPrepared{PrepareID: "p"}}})
		}()
		start := time.Now()
		if _, err := client.Call(context.Background(), core.RelayRequestPrepareSync{Known: known, Repositories: []core.SyncRepository{}}); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) <= 3*time.Second {
			t.Fatalf("the upload took %s, not several windows", time.Since(start))
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		client.Close()
		synctest.Wait()
	})
}

// slowReader reads at most size bytes per call, after waiting pause.
type slowReader struct {
	reader io.Reader
	size   int
	pause  time.Duration
}

func (r slowReader) Read(p []byte) (int, error) {
	time.Sleep(r.pause)
	return r.reader.Read(p[:min(len(p), r.size)])
}
