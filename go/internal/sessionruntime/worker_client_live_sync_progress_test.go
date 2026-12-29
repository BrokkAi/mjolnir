package sessionruntime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestLiveSyncSilentWorker(t *testing.T) {
	for _, test := range []struct {
		request core.RelayRequest
		want    time.Duration
	}{
		{core.RelayRequestPrepareSync{}, reviewCaptureTimeout},
		{core.RelayRequestReadSyncRange{}, relayObservationTimeout},
		{core.RelayRequestReleaseSync{}, relayObservationTimeout},
	} {
		t.Run(core.RelayRequestMethodName(test.request), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				controller, peer := net.Pipe()
				client := duplexRelayClient(controller, SessionID)
				defer client.Close()
				defer peer.Close()
				go func() {
					if _, err := readRequestFrame(bufio.NewReader(peer)); err != nil {
						t.Errorf("read request: %v", err)
					}
				}()
				ctx, cancel := context.WithTimeout(t.Context(), 2*reviewCaptureTimeout)
				defer cancel()
				start := time.Now()
				_, err := client.Call(ctx, test.request)
				if err == nil || !strings.Contains(err.Error(), "no progress") || time.Since(start) != test.want || client.abandoned == nil {
					t.Fatalf("silent worker waited %v, want idle expiry at %v and abandoned connection, got %v", time.Since(start), test.want, err)
				}
			})
		})
	}
}

// A single opaque step can take most of the capture window. A new worker
// reports between steps. A legacy worker sends only the terminal response.
func TestLiveSyncProgressAcrossWindows(t *testing.T) {
	for _, version := range []uint32{core.RelayLiveSyncProgressProtocol, core.RelayMergeAutostashProtocol} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				controller, peer := net.Pipe()
				client := duplexRelayClientAt(controller, SessionID, version)
				defer client.Close()
				defer peer.Close()
				data := strings.Repeat("YWFh", 64<<10)
				done := make(chan error, 1)
				go func() {
					reader := bufio.NewReader(peer)
					done <- func() error {
						req, err := readRequestFrame(reader)
						if err != nil {
							return err
						}
						reply := func(payload core.RelayResponsePayload) core.RelayResponseEnvelope {
							return core.RelayResponseEnvelope{RequestID: req.RequestID, ProtocolVersion: req.ProtocolVersion, Body: core.RelayResponseBodyOk{Payload: payload}}
						}
						gap := syncIdleWindow(req.Request, version) * 3 / 4
						if version >= core.RelayLiveSyncProgressProtocol {
							for i := range 3 {
								time.Sleep(gap)
								if err := writeResponseFrame(peer, reply(core.RelayResponsePayloadLiveSyncProgress{Sequence: uint64(i + 1)})); err != nil {
									return err
								}
							}
						}
						time.Sleep(gap)
						if err := writeResponseFrame(peer, reply(core.RelayResponsePayloadSyncPrepared{PrepareID: "capture"})); err != nil {
							return err
						}
						req, err = readRequestFrame(reader)
						if err != nil {
							return err
						}
						frame, err := core.SerdeJSON(reply(core.RelayResponsePayloadSyncRange{Data: data}))
						if err != nil {
							return err
						}
						frame = append(frame, '\n')
						for len(frame) > 0 {
							time.Sleep(syncIdleWindow(req.Request, version) * 3 / 4)
							size := min(len(frame), 64<<10)
							if _, err := peer.Write(frame[:size]); err != nil {
								return err
							}
							frame = frame[size:]
						}
						return nil
					}()
				}()
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				if _, err := client.Call(ctx, core.RelayRequestPrepareSync{}); err != nil {
					t.Fatal(err)
				}
				payload, err := client.Call(ctx, core.RelayRequestReadSyncRange{PrepareID: "capture"})
				if err != nil {
					t.Fatal(err)
				}
				if got, ok := payload.(core.RelayResponsePayloadSyncRange); !ok || got.Data != data {
					t.Fatal("range data did not survive chunked transfer")
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestLiveSyncProgressEndsWithDisconnect(t *testing.T) {
	for _, reason := range []string{"idle", "cancel", "wrong ID", "legacy progress", "duplicate"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				controller, peer := net.Pipe()
				client := duplexRelayClient(controller, SessionID)
				if reason == "legacy progress" {
					client.protocolVersion = core.RelayMergeAutostashProtocol
				}
				request := core.RelayRequestPrepareSync{}
				window := syncIdleWindow(request, client.protocolVersion)
				defer client.Close()
				defer peer.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					reader := bufio.NewReader(peer)
					req, err := readRequestFrame(reader)
					if err == nil {
						time.Sleep(window / 2)
						if reason == "wrong ID" {
							req.RequestID = "crossed"
						}
						progress := core.RelayResponseEnvelope{RequestID: req.RequestID, ProtocolVersion: req.ProtocolVersion, Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadLiveSyncProgress{Sequence: 1}}}
						err = writeResponseFrame(peer, progress)
						if err == nil && reason == "duplicate" {
							err = writeResponseFrame(peer, progress)
						}
					}
					if reason == "cancel" {
						cancel()
					}
					if err == nil {
						_, err = reader.ReadByte()
					}
					done <- err
				}()
				start := time.Now()
				_, err := client.Call(ctx, request)
				if err == nil || client.abandoned == nil {
					t.Fatalf("expected abandonment, got %v", err)
				}
				switch reason {
				case "idle":
					if !strings.Contains(err.Error(), "no progress") || time.Since(start) != 3*window/2 {
						t.Fatal(err, time.Since(start))
					}
				case "cancel":
					if !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				case "wrong ID":
					if !strings.Contains(err.Error(), "ID mismatch") {
						t.Fatal(err)
					}
				case "duplicate":
					if !strings.Contains(err.Error(), "non-advancing") {
						t.Fatal(err)
					}
				case "legacy progress":
					if !strings.Contains(err.Error(), "unexpected live sync progress") {
						t.Fatal(err)
					}
				}
				if err := <-done; !errors.Is(err, io.EOF) {
					t.Fatalf("worker did not receive EOF: %v", err)
				}
			})
		})
	}
}

func TestLiveSyncInventoryWritesAndStalledPartialReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, peer := net.Pipe()
		client := duplexRelayClient(controller, SessionID)
		defer client.Close()
		defer peer.Close()
		dirs := []string{strings.Repeat("d", 128<<10)}
		request := core.RelayRequestPrepareSync{ReportDirectories: &dirs}
		window := syncIdleWindow(request, client.protocolVersion)
		done := make(chan error, 1)
		go func() {
			// Let more than one idle window elapse as the inventory drains.
			buf := make([]byte, 32<<10)
			for {
				time.Sleep(window / 2)
				n, err := peer.Read(buf)
				if err != nil {
					done <- err
					return
				}
				if buf[n-1] == '\n' {
					break
				}
			}
			time.Sleep(window / 2)
			_, err := io.WriteString(peer, `{"request_id":`)
			done <- err
		}()
		start := time.Now()
		_, err := client.Call(t.Context(), request)
		if err == nil || !strings.Contains(err.Error(), "no progress") || time.Since(start) != 4*window {
			t.Fatalf("expected expiry one window after the partial reply, got %v after %s", err, time.Since(start))
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, err := client.Call(t.Context(), core.RelayRequestReleaseSync{}); err == nil || !strings.Contains(err.Error(), "abandoned") {
			t.Fatalf("reused stalled connection: %v", err)
		}
	})
}

func TestLiveSyncLegacyObservation(t *testing.T) {
	for _, version := range []uint32{104, 133, core.RelayWorkerLogReportsProtocol} {
		for _, mode := range []string{"healthy", "failed", "timeout", "cancel", "partial", "after hello", "status failure", "upload", "missing"} {
			t.Run(fmt.Sprintf("%d/%s", version, mode), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					controller, peer := net.Pipe()
					client := duplexRelayClientAt(controller, SessionID, version)
					defer client.Close()
					defer peer.Close()
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					outer := time.AfterFunc(relayHistoryTimeout, cancel)
					defer outer.Stop()
					ctx = core.WithLiveSyncProgress(ctx, func() { outer.Reset(relayHistoryTimeout) })
					const window = reviewCaptureTimeout
					dials, statuses := 0, 0
					if mode != "missing" {
						client.dialObservation = func(ctx context.Context) (*RelayClient, error) {
							dials++
							switch mode {
							case "failed":
								return nil, errors.New("control unavailable")
							case "cancel":
								time.AfterFunc(time.Second, cancel)
								fallthrough
							case "partial":
								<-ctx.Done()
								return nil, ctx.Err()
							}
							conn, control := net.Pipe()
							go func() {
								defer control.Close()
								reader := bufio.NewReader(control)
								for {
									req, err := readRequestFrame(reader)
									if err != nil {
										return
									}
									if _, ok := req.Request.(core.RelayRequestStatus); !ok {
										t.Errorf("unexpected %T", req.Request)
										return
									}
									statuses++
									if mode == "status failure" {
										return
									}
									if mode == "timeout" {
										// Leave the Status request unanswered until the probe closes.
										continue
									}
									snapshot := core.NewRelaySnapshot(SessionID)
									if err := writeResponseFrame(control, core.RelayResponseEnvelope{RequestID: req.RequestID, ProtocolVersion: version, Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: snapshot.OperationalState()}}}); err != nil {
										t.Error(err)
										return
									}
								}
							}()
							return duplexRelayClientAt(conn, SessionID, version), nil
						}
					}
					if mode != "upload" {
						go func() {
							req, err := readRequestFrame(bufio.NewReader(peer))
							if err != nil {
								t.Error(err)
								return
							}
							switch mode {
							case "healthy":
								select {
								case <-time.After(3*window + time.Second):
								case <-ctx.Done():
									return
								}
								err = writeResponseFrame(peer, core.RelayResponseEnvelope{RequestID: req.RequestID, ProtocolVersion: version, Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSyncPrepared{PrepareID: "capture"}}})
							case "partial", "after hello":
								select {
								case <-time.After(window + time.Second):
								case <-ctx.Done():
									return
								}
								_, err = io.WriteString(peer, "{")
							}
							if err != nil && mode == "healthy" {
								t.Error(err)
							}
						}()
					}
					start := time.Now()
					_, err := client.Call(ctx, core.RelayRequestPrepareSync{})
					synctest.Wait()
					if mode == "healthy" {
						if err != nil || dials != 1 || statuses != 2 {
							t.Fatalf("dials=%d statuses=%d err=%v", dials, statuses, err)
						}
						return
					}
					want, wantDials := window, 1
					switch mode {
					case "missing", "upload":
						wantDials = 0
					case "partial", "after hello":
						want += window + time.Second
					case "timeout":
						want += window + relayObservationTimeout
					case "status failure":
						want += window
					case "cancel":
						want += time.Second
						if !errors.Is(err, context.Canceled) {
							t.Fatal(err)
						}
					}
					if err == nil || client.abandoned == nil || time.Since(start) != want || dials != wantDials {
						t.Fatalf("elapsed=%v want=%v dials=%d err=%v", time.Since(start), want, dials, err)
					}
				})
			})
		}
	}
}
